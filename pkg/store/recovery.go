package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Recovery is the singleton recovery row: the lifecycle state of rebuilding
// the sessions a restart lost, beside fleet's versioned JSON payload. The
// store never reads the payload.
type Recovery struct {
	State      string // pending | resuming | resumed | skipped
	CreatedAt  int64  // unix ms the loss was detected
	UpdatedAt  int64  // unix ms of the last write
	ResolvedAt int64  // unix ms the lifecycle settled, 0 while pending
	Payload    string
}

// LoadRecovery reads the recovery row, ok is false when none was written.
func (s *Store) LoadRecovery(ctx context.Context) (Recovery, bool, error) {
	var rec Recovery
	err := s.db.QueryRowContext(ctx, `SELECT state, created_at, updated_at, resolved_at, payload
        FROM recovery WHERE id = 1`).
		Scan(&rec.State, &rec.CreatedAt, &rec.UpdatedAt, &rec.ResolvedAt, &rec.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return Recovery{}, false, nil
	}
	if err != nil {
		return Recovery{}, false, fmt.Errorf("read recovery: %w", err)
	}
	return rec, true, nil
}

// SaveRecovery upserts the recovery row.
func (s *Store) SaveRecovery(ctx context.Context, rec Recovery) error {
	const q = `INSERT INTO recovery (id, state, created_at, updated_at, resolved_at, payload)
        VALUES (1, ?, ?, ?, ?, ?)
        ON CONFLICT(id) DO UPDATE SET
            state = excluded.state,
            created_at = excluded.created_at,
            updated_at = excluded.updated_at,
            resolved_at = excluded.resolved_at,
            payload = excluded.payload`
	if _, err := s.db.ExecContext(ctx, q,
		rec.State, rec.CreatedAt, rec.UpdatedAt, rec.ResolvedAt, rec.Payload); err != nil {
		return fmt.Errorf("save recovery: %w", err)
	}
	return nil
}

// RebindSession moves every session-keyed reference from oldID onto newID in
// one transaction, so a session recreated under a new id keeps its chains,
// group, parks, title and acknowledgments. Resume-mode jobs follow by id and
// by transcript path, so their next fire reaches the recreated session; jobs
// targeting a name stay put, a named session recreates under that name. The
// rebind itself is recorded, so run history links follow the successor. Child
// and run rows keep the old id as history. Rows already keyed by newID give
// way.
func (s *Store) RebindSession(ctx context.Context, oldID, newID string) error {
	if oldID == "" || newID == "" || oldID == newID {
		return errors.New("rebind session: ids must differ and be non-empty")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("rebind session: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, step := range []struct {
		what string
		q    string
		args []any // nil runs the step with newID then oldID
	}{
		{what: "chains parent", q: `UPDATE chains SET parent_id = ? WHERE parent_id = ?`},
		{what: "chains child", q: `UPDATE chains SET child_id = ? WHERE child_id = ?`},
		{what: "group members", q: `UPDATE OR REPLACE session_group_members SET session_id = ?
            WHERE session_id = ?`},
		{what: "parks", q: `UPDATE parked SET session_id = ? WHERE session_id = ?`},
		{what: "dialog acks", q: `UPDATE OR REPLACE attention_dialog_acks SET session_id = ?
            WHERE session_id = ?`},
		{what: "turn acks", q: `UPDATE OR REPLACE attention_turn_acks SET session_id = ?
            WHERE session_id = ?`},
		// a resume target is the session id or ajent's transcript path ending
		// in it; a session-mode target names a session and never moves
		{what: "jobs resume target", q: `UPDATE jobs SET session_target = ?
            WHERE spawn_mode = 'resume' AND (session_target = ?
                OR session_target LIKE '%/' || ? || '.jsonl')`,
			args: []any{newID, oldID, oldID}},
		{what: "successor", q: `INSERT OR REPLACE INTO session_rebinds (old_id, new_id, at)
            VALUES (?, ?, ?)`, args: []any{oldID, newID, time.Now().UnixMilli()}},
	} {
		args := step.args
		if args == nil {
			args = []any{newID, oldID}
		}
		if _, err = tx.ExecContext(ctx, step.q, args...); err != nil {
			return fmt.Errorf("rebind %s: %w", step.what, err)
		}
	}
	// the title copies only when the old session carries a row, so a fresh
	// auto label on the new one survives an untitled predecessor
	if _, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO session_titles
        (session_id, title, updated_at)
        SELECT ?, title, updated_at FROM session_titles WHERE session_id = ?`, newID, oldID); err != nil {
		return fmt.Errorf("rebind title: %w", err)
	}
	if _, err = tx.ExecContext(ctx,
		`DELETE FROM session_titles WHERE session_id = ?`, oldID); err != nil {
		return fmt.Errorf("rebind title: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("rebind session: %w", err)
	}
	return nil
}

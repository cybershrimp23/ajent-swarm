package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// maxTitleRunes bounds one stored display title, labels render in tight rows,
// so a giant one would only be clipped everywhere.
const maxTitleRunes = 120

// SetSessionTitle writes one display title for a session, upserting by id. An
// empty or whitespace-only title records a deliberate clear, so the auto-namer
// never labels over it.
func (s *Store) SetSessionTitle(ctx context.Context, sessionID, title string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("session id must not be empty")
	}
	title = strings.TrimSpace(clipRunes(title, maxTitleRunes))

	const q = `INSERT INTO session_titles (session_id, title, updated_at) VALUES (?, ?, ?)
        ON CONFLICT(session_id) DO UPDATE SET title = excluded.title, updated_at = excluded.updated_at`
	if _, err := s.db.ExecContext(ctx, q, sessionID, title, time.Now().Unix()); err != nil {
		return fmt.Errorf("upsert session title: %w", err)
	}
	return nil
}

// SessionTitles returns every stored display title keyed by session id. A
// missing row means no title state, an empty value a deliberate clear.
func (s *Store) SessionTitles(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT session_id, title FROM session_titles`)
	if err != nil {
		return nil, fmt.Errorf("read session titles: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]string)
	for rows.Next() {
		var id, title string
		if err = rows.Scan(&id, &title); err != nil {
			return nil, fmt.Errorf("scan session title: %w", err)
		}
		out[id] = title
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("read session titles: %w", err)
	}
	return out, nil
}

// SessionTitle returns one stored display title. ok is false when the session
// has no row, and true for a title and for an empty one, which records a clear
// the auto-namer must respect.
func (s *Store) SessionTitle(ctx context.Context, sessionID string) (title string, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT title FROM session_titles WHERE session_id = ?`, sessionID).Scan(&title)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read session title: %w", err)
	}
	return title, true, nil
}

// clipRunes bounds s to at most n runes.
func clipRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

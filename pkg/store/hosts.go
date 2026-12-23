package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Host is one enrolled remote connector. TokenHash is never returned by APIs.
type Host struct {
	ID        string
	Name      string
	TokenHash string
	CreatedAt time.Time
	LastUsed  time.Time
}

// RemoteSession is the persisted roster entry for one remote instance.
type RemoteSession struct {
	HostID        string
	NativeID      string
	InstanceToken string
	SessionID     string
	SessionName   string
	Workspace     string
	Model         string
	PID           int
	StartedAt     int64
	LastSeenAt    int64
	State         string
	Detail        string
	Oneshot       bool
	ExitedAt      int64
}

// CreateHost inserts one enrolled connector.
func (s *Store) CreateHost(ctx context.Context, host Host) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO remote_hosts
		(id, name, token_hash, created_at) VALUES (?, ?, ?, ?)`,
		host.ID, host.Name, host.TokenHash, unixSec(host.CreatedAt))
	if isUniqueViolation(err) {
		return fmt.Errorf("insert host: %w", ErrConflict)
	}
	if err != nil {
		return fmt.Errorf("insert host: %w", err)
	}
	return nil
}

// Hosts lists enrolled connectors in creation order.
func (s *Store) Hosts(ctx context.Context) ([]Host, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, token_hash, created_at, last_used_at
		FROM remote_hosts ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list hosts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Host
	for rows.Next() {
		var host Host
		var created, used int64
		if err := rows.Scan(&host.ID, &host.Name, &host.TokenHash, &created, &used); err != nil {
			return nil, fmt.Errorf("scan host: %w", err)
		}
		host.CreatedAt, host.LastUsed = fromUnixSec(created), fromUnixSec(used)
		out = append(out, host)
	}
	return out, rows.Err()
}

// HostByHash authenticates one connector credential.
func (s *Store) HostByHash(ctx context.Context, hash string) (Host, error) {
	var host Host
	var created, used int64
	err := s.db.QueryRowContext(ctx, `SELECT id, name, token_hash, created_at, last_used_at
		FROM remote_hosts WHERE token_hash = ?`, hash).Scan(
		&host.ID, &host.Name, &host.TokenHash, &created, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return Host{}, ErrNotFound
	}
	if err != nil {
		return Host{}, fmt.Errorf("read host: %w", err)
	}
	host.CreatedAt, host.LastUsed = fromUnixSec(created), fromUnixSec(used)
	return host, nil
}

// HostByID returns one enrolled connector.
func (s *Store) HostByID(ctx context.Context, id string) (Host, error) {
	var host Host
	var created, used int64
	err := s.db.QueryRowContext(ctx, `SELECT id, name, token_hash, created_at, last_used_at
		FROM remote_hosts WHERE id = ?`, id).Scan(
		&host.ID, &host.Name, &host.TokenHash, &created, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return Host{}, ErrNotFound
	}
	if err != nil {
		return Host{}, fmt.Errorf("read host: %w", err)
	}
	host.CreatedAt, host.LastUsed = fromUnixSec(created), fromUnixSec(used)
	return host, nil
}

// TouchHost records connector activity without writing on every frame.
func (s *Store) TouchHost(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE remote_hosts SET last_used_at = ? WHERE id = ?`,
		unixSec(at), id)
	return err
}

// DeleteHost revokes a connector and its persisted remote roster.
func (s *Store) DeleteHost(ctx context.Context, id string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `DELETE FROM remote_sessions WHERE host_id = ?`, id); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM remote_hosts WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

// UpsertRemoteSession inserts or refreshes one remote roster entry.
func (s *Store) UpsertRemoteSession(ctx context.Context, row RemoteSession) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO remote_sessions
		(host_id, native_id, instance_token, session_id, session_name, workspace, model, pid,
		 started_at, last_seen_at, state, detail, oneshot, exited_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(host_id, native_id, instance_token) DO UPDATE SET
		 session_id=excluded.session_id, session_name=excluded.session_name,
		 workspace=excluded.workspace, model=excluded.model, pid=excluded.pid,
		 last_seen_at=excluded.last_seen_at, state=excluded.state, detail=excluded.detail,
		 oneshot=excluded.oneshot, exited_at=excluded.exited_at`,
		row.HostID, row.NativeID, row.InstanceToken, row.SessionID, row.SessionName,
		row.Workspace, row.Model, row.PID, row.StartedAt, row.LastSeenAt, row.State,
		row.Detail, boolInt(row.Oneshot), row.ExitedAt)
	if isUniqueViolation(err) {
		return fmt.Errorf("upsert remote session: %w", ErrConflict)
	}
	return err
}

// RemoteSessions lists a host's persisted remote roster.
func (s *Store) RemoteSessions(ctx context.Context, hostID string) ([]RemoteSession, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT host_id, native_id, instance_token, session_id,
		session_name, workspace, model, pid, started_at, last_seen_at, state, detail, oneshot, exited_at
		FROM remote_sessions WHERE host_id = ? ORDER BY session_id`, hostID)
	if err != nil {
		return nil, fmt.Errorf("list remote sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []RemoteSession
	for rows.Next() {
		var row RemoteSession
		var oneshot int
		if err := rows.Scan(&row.HostID, &row.NativeID, &row.InstanceToken, &row.SessionID,
			&row.SessionName, &row.Workspace, &row.Model, &row.PID, &row.StartedAt,
			&row.LastSeenAt, &row.State, &row.Detail, &oneshot, &row.ExitedAt); err != nil {
			return nil, fmt.Errorf("scan remote session: %w", err)
		}
		row.Oneshot = oneshot != 0
		out = append(out, row)
	}
	return out, rows.Err()
}

// DeleteRemoteSession removes one explicitly ended remote registration.
func (s *Store) DeleteRemoteSession(ctx context.Context, hostID, nativeID, token string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM remote_sessions
		WHERE host_id = ? AND native_id = ? AND instance_token = ?`, hostID, nativeID, token)
	return err
}

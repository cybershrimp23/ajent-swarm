package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// RegistrationToken is a one-time host enrollment grant. Only TokenHash is stored.
type RegistrationToken struct {
	TokenHash string
	Name      string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// CreateRegistrationToken inserts a one-time enrollment grant.
func (s *Store) CreateRegistrationToken(ctx context.Context, token RegistrationToken) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM registration_tokens
		WHERE name = ? AND expires_at <= ?`, token.Name, unixSec(token.CreatedAt)); err != nil {
		return fmt.Errorf("expire old registration: %w", err)
	}
	var existing int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM remote_hosts WHERE name = ?`, token.Name).Scan(&existing)
	if err == nil {
		return ErrConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check host name: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO registration_tokens
		(token_hash, name, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		token.TokenHash, token.Name, unixSec(token.CreatedAt), unixSec(token.ExpiresAt)); err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("insert registration token: %w", ErrConflict)
		}
		return fmt.Errorf("insert registration token: %w", err)
	}
	return tx.Commit()
}

// RegistrationTokenByHash reads a grant for host-name validation before redemption.
func (s *Store) RegistrationTokenByHash(ctx context.Context, hash string) (RegistrationToken, error) {
	var token RegistrationToken
	var created, expires int64
	err := s.db.QueryRowContext(ctx, `SELECT token_hash, name, created_at, expires_at
		FROM registration_tokens WHERE token_hash = ?`, hash).Scan(
		&token.TokenHash, &token.Name, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return RegistrationToken{}, ErrNotFound
	}
	if err != nil {
		return RegistrationToken{}, fmt.Errorf("read registration token: %w", err)
	}
	token.CreatedAt, token.ExpiresAt = fromUnixSec(created), fromUnixSec(expires)
	return token, nil
}

// RedeemRegistrationToken consumes a grant and creates its host atomically.
// Expired, unknown, and already redeemed grants all return ErrNotFound.
func (s *Store) RedeemRegistrationToken(ctx context.Context, tokenHash string, now time.Time, host Host) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin registration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var name string
	var expires int64
	err = tx.QueryRowContext(ctx, `SELECT name, expires_at FROM registration_tokens
		WHERE token_hash = ?`, tokenHash).Scan(&name, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("read registration token: %w", err)
	}
	if !now.Before(fromUnixSec(expires)) {
		return ErrNotFound
	}
	if name != host.Name {
		return fmt.Errorf("registration host name mismatch: %w", ErrConflict)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO remote_hosts
		(id, name, token_hash, created_at) VALUES (?, ?, ?, ?)`,
		host.ID, host.Name, host.TokenHash, unixSec(host.CreatedAt)); err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("create enrolled host: %w", ErrConflict)
		}
		return fmt.Errorf("create enrolled host: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM registration_tokens
		WHERE token_hash = ? AND expires_at > ?`, tokenHash, unixSec(now))
	if err != nil {
		return fmt.Errorf("consume registration token: %w", err)
	}
	consumed, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if consumed != 1 {
		return ErrNotFound
	}
	return tx.Commit()
}

// DeleteExpiredRegistrationTokens removes grants past their enrollment window.
func (s *Store) DeleteExpiredRegistrationTokens(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM registration_tokens WHERE expires_at <= ?`, unixSec(now))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Package store persists ajent-swarm state in SQLite under the state
// directory: users, auth sessions, API tokens, jobs and run history.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// FileName is the database file created inside the state directory.
const FileName = "swarm.db"

// ErrNotFound reports a query that matched no rows.
var ErrNotFound = errors.New("not found")

// ErrConflict reports an insert that violates a uniqueness constraint.
var ErrConflict = errors.New("conflict")

// Store is the SQLite-backed state store. All access serializes through one
// connection handle: the service is single-user scale, so throughput is a
// non-issue and one handle rules out self-inflicted SQLITE_BUSY entirely.
type Store struct {
	db *sql.DB
}

// pragmas ride the DSN so fresh connections inherit them, WAL persists in
// the file and busy_timeout covers external readers of it. Order is kept:
// busy_timeout applies before journal_mode opens a write window.
var pragmas = []string{
	"busy_timeout(5000)",
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
}

// Open opens or creates the database at path and applies pending migrations.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err = db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	s := &Store{db: db}
	if err = s.migrate(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return s, nil
}

// dsn builds the SQLite file URI that opens path with the connection
// pragmas. Filesystem-special characters (?, #, %) escape into the URI so
// any ajent home directory resolves back to the same file.
func dsn(path string) string {
	path = filepath.ToSlash(path)
	q := url.Values{}
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	u := url.URL{
		Scheme: "file",
		Path:   path,
		// keeps a relative path's first segment out of the authority slot
		OmitHost: !filepath.IsAbs(path),
		RawQuery: q.Encode(),
	}
	return u.String()
}

// Close releases the database handle.
func (s *Store) Close() error {
	return s.db.Close()
}

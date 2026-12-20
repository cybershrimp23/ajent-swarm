package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// migration is one versioned step of the schema.
type migration struct {
	version int
	name    string
	sql     string
}

// readMigrations loads the embedded SQL files, ordered by version.
func readMigrations() []migration {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		panic("store: embedded migrations missing: " + err.Error())
	}
	out := make([]migration, 0, len(entries))
	for _, e := range entries {
		m, err := parseMigration(e.Name())
		if err != nil {
			panic("store: " + err.Error())
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b migration) int { return a.version - b.version })
	return out
}

// parseMigration reads one numbered SQL file, e.g. 0001_init.sql.
func parseMigration(name string) (migration, error) {
	versionStr, rest, ok := strings.Cut(strings.TrimSuffix(name, ".sql"), "_")
	if !ok {
		return migration{}, fmt.Errorf("migration %s: missing version prefix", name)
	}
	version, err := strconv.Atoi(versionStr)
	if err != nil {
		return migration{}, fmt.Errorf("migration %s: bad version %q", name, versionStr)
	}
	body, err := migrationsFS.ReadFile("migrations/" + name)
	if err != nil {
		return migration{}, fmt.Errorf("migration %s: %w", name, err)
	}
	return migration{version: version, name: rest, sql: string(body)}, nil
}

// migrate creates the bookkeeping table and applies every pending migration,
// each in its own transaction.
func (s *Store) migrate() error {
	ctx := context.Background()
	const createBookkeeping = `CREATE TABLE IF NOT EXISTS schema_migrations (
    version INTEGER PRIMARY KEY,
    applied_at INTEGER NOT NULL)`
	if _, err := s.db.ExecContext(ctx, createBookkeeping); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("read applied migrations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	applied := make(map[int]struct{})
	for rows.Next() {
		var version int
		if err = rows.Scan(&version); err != nil {
			return fmt.Errorf("scan schema_migrations: %w", err)
		}
		applied[version] = struct{}{}
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("read applied migrations: %w", err)
	}

	for _, m := range readMigrations() {
		if _, ok := applied[m.version]; ok {
			continue
		}
		if err = s.applyMigration(ctx, m); err != nil {
			return err
		}
	}
	// the chains columns and the launch tables joined already-applied migrations
	// during pre-release, so the numbered files cannot add them to those databases
	if err := s.repairChains(ctx); err != nil {
		return err
	}
	return s.repairLaunch(ctx)
}

// launchColumns are the children table's structured launch options, written
// by migration 0008 and repaired by repairLaunch.
var launchColumns = []struct{ name, decl string }{
	{"launch_mode", textColumn},
	{"launch_target", textColumn},
	{"model", textColumn},
	{"command_prefix", textColumn},
}

// textColumn is the shared declaration of a repaired text column.
const textColumn = `TEXT NOT NULL DEFAULT ''`

// recoveryTable restates migration 0008's recovery body so repairLaunch can
// create the table alone; the file also carries ALTER statements that cannot
// replay on a database already carrying their columns.
const recoveryTable = `CREATE TABLE IF NOT EXISTS recovery (
    id          INTEGER PRIMARY KEY CHECK (id = 1),
    state       TEXT NOT NULL,
    created_at  INTEGER NOT NULL,            -- unix ms the loss was detected
    updated_at  INTEGER NOT NULL,            -- unix ms of the last write
    resolved_at INTEGER NOT NULL DEFAULT 0,  -- unix ms the lifecycle settled
    payload     TEXT NOT NULL DEFAULT '{}'
)`

// repairLaunch adds the children launch columns and the recovery table when a
// pre-release database recorded their migrations before the schema carried
// them. Idempotent: a fresh database already has every one and nothing changes.
func (s *Store) repairLaunch(ctx context.Context) error {
	cols, err := s.tableColumns(ctx, "children")
	if err != nil {
		return err
	}
	if len(cols) > 0 { // no children table, migrations own its creation
		for _, col := range launchColumns {
			if _, ok := cols[col.name]; ok {
				continue
			}
			if _, err := s.db.ExecContext(ctx,
				`ALTER TABLE children ADD COLUMN `+col.name+` `+col.decl); err != nil {
				return fmt.Errorf("repair children %s: %w", col.name, err)
			}
		}
	}
	if _, err := s.db.ExecContext(ctx, recoveryTable); err != nil {
		return fmt.Errorf("repair recovery: %w", err)
	}
	return nil
}

// repairChains adds the chains table's evolved columns and the session
// rebinds table when a pre-release database recorded their migrations before
// the schema carried them. Idempotent: a fresh database already carries every
// one and nothing changes.
func (s *Store) repairChains(ctx context.Context) error {
	cols, err := s.tableColumns(ctx, "chains")
	if err != nil {
		return err
	}
	if len(cols) == 0 {
		return nil // no chains table, migrations own its creation
	}
	for _, col := range []struct{ name, decl string }{
		{"command", textColumn},
		{"stop_parent", `INTEGER NOT NULL DEFAULT 0`},
		{"mark", textColumn},
		{"final_at", `INTEGER NOT NULL DEFAULT 0`},
		{"composed", textColumn},
		{"final_attempt", `INTEGER NOT NULL DEFAULT 0`},
	} {
		if _, ok := cols[col.name]; ok {
			continue
		}
		if _, err := s.db.ExecContext(ctx,
			`ALTER TABLE chains ADD COLUMN `+col.name+` `+col.decl); err != nil {
			return fmt.Errorf("repair chains %s: %w", col.name, err)
		}
	}
	// restated from migration 0008, replay-safe
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS session_rebinds (
    old_id TEXT PRIMARY KEY,
    new_id TEXT NOT NULL,
    at     INTEGER NOT NULL             -- unix ms the rebind landed
    )`); err != nil {
		return fmt.Errorf("repair session_rebinds: %w", err)
	}
	return nil
}

// tableColumns names one table's columns, empty when the table is absent.
func (s *Store) tableColumns(ctx context.Context, table string) (map[string]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, fmt.Errorf("read %s columns: %w", table, err)
	}
	defer func() { _ = rows.Close() }()

	cols := make(map[string]struct{})
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err = rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("scan %s columns: %w", table, err)
		}
		cols[name] = struct{}{}
	}
	return cols, rows.Err()
}

// applyMigration runs one migration and records its version atomically.
func (s *Store) applyMigration(ctx context.Context, m migration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("migration %04d_%s: %w", m.version, m.name, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err = tx.ExecContext(ctx, m.sql); err != nil {
		return fmt.Errorf("migration %04d_%s: %w", m.version, m.name, err)
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		m.version, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("migration %04d_%s: record version: %w", m.version, m.name, err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("migration %04d_%s: commit: %w", m.version, m.name, err)
	}
	return nil
}

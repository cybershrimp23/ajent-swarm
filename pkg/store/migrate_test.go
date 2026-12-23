package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrate(t *testing.T) {
	t.Parallel()

	t.Run("fresh_database", func(t *testing.T) {
		st := newTestStore(t)

		tables, err := tableNames(t, st)
		require.NoError(t, err)
		for _, want := range []string{
			"users", "auth_sessions", "api_tokens",
			"children", "jobs", "runs", "chains", "parked",
			"session_titles", "app_settings", "recall_lines",
			"attention_dialog_acks", "attention_turn_acks",
		} {
			assert.Contains(t, tables, want)
		}
	})

	t.Run("pre_release_upgrade", func(t *testing.T) {
		// a database migrated by a pre-collapse build records the old version
		// range; Open sees the baseline as already applied, skips every file and
		// leaves working state untouched
		path := filepath.Join(t.TempDir(), FileName)
		db, err := sql.Open("sqlite", "file:"+path)
		require.NoError(t, err)
		ctx := t.Context()
		_, err = db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		    version INTEGER PRIMARY KEY,
		    applied_at INTEGER NOT NULL)`)
		require.NoError(t, err)
		for version := 1; version <= 11; version++ {
			_, err = db.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, applied_at) VALUES (?, 0)`, version)
			require.NoError(t, err)
		}
		_, err = db.ExecContext(ctx, `CREATE TABLE users (
		    username TEXT PRIMARY KEY, password_hash TEXT NOT NULL DEFAULT '')`)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx,
			`INSERT INTO users (username, password_hash) VALUES ('jent', '$2a$12$hash')`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		st, err := Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = st.Close() })

		rows, err := st.db.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
		require.NoError(t, err)
		var versions []int
		for rows.Next() {
			var version int
			require.NoError(t, rows.Scan(&version))
			versions = append(versions, version)
		}
		require.NoError(t, rows.Err())
		assert.Equal(t, []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13}, versions)
		tables, err := tableNames(t, st)
		require.NoError(t, err)
		assert.Contains(t, tables, "remote_hosts")
		assert.Contains(t, tables, "registration_tokens")

		u, err := st.User(ctx, "jent")
		require.NoError(t, err)
		assert.Equal(t, "$2a$12$hash", u.PasswordHash) // rows survive the skipped baseline
	})

	t.Run("chains_recovery_columns_repaired", func(t *testing.T) {
		// a pre-release database recorded the chain migrations before their
		// columns existed, so its chains table cannot serve the current record
		path := filepath.Join(t.TempDir(), FileName)
		db, err := sql.Open("sqlite", "file:"+path)
		require.NoError(t, err)
		ctx := t.Context()
		_, err = db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		    version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`)
		require.NoError(t, err)
		for version := 1; version <= 7; version++ {
			_, err = db.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, applied_at) VALUES (?, 0)`, version)
			require.NoError(t, err)
		}
		_, err = db.ExecContext(ctx, `CREATE TABLE chains (
		    id TEXT PRIMARY KEY, parent_id TEXT NOT NULL, child_id TEXT NOT NULL,
		    final_prompt TEXT NOT NULL DEFAULT '', child_prompt TEXT NOT NULL,
		    pending_id TEXT NOT NULL, state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '',
		    created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)`)
		require.NoError(t, err)
		// the later launch migrations run for real against this fixture, so it
		// carries the children table the first one alters
		_, err = db.ExecContext(ctx, `CREATE TABLE children (id INTEGER PRIMARY KEY)`)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `INSERT INTO chains
		    (id, parent_id, child_id, child_prompt, pending_id, state, created_at, updated_at)
		    VALUES ('chn_old', '01P', '01C', 'continue', 'pd1', 'waiting', 10, 20)`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		st, err := Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = st.Close() })

		rows, err := st.LoadChains(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 1) // the old row survives the repair
		assert.Equal(t, "chn_old", rows[0].ID)
		assert.Equal(t, "waiting", rows[0].State)
		assert.Empty(t, rows[0].Command) // the added columns start at their defaults
		assert.False(t, rows[0].StopParent)
		assert.Empty(t, rows[0].Mark)
		assert.Zero(t, rows[0].FinalAt)

		require.NoError(t, st.SaveChain(ctx, Chain{
			ID: "chn_new", ParentID: "01P", ChildID: "01C", ChildPrompt: "continue",
			Command: "echo hi", StopParent: true,
			State: "final", Mark: "01B1", FinalAt: 30, CreatedAt: 30, UpdatedAt: 31,
		}))
		rows, err = st.LoadChains(ctx)
		require.NoError(t, err)
		require.Len(t, rows, 2)
		assert.Equal(t, "echo hi", rows[1].Command)
		assert.True(t, rows[1].StopParent)
		assert.Equal(t, "01B1", rows[1].Mark)
		assert.Equal(t, int64(30), rows[1].FinalAt)
	})

	t.Run("recorded_schema_repaired", func(t *testing.T) {
		// a pre-release database recorded every migration as applied before the
		// schema carried them, so Open repairs the launch columns, the recovery
		// table and the chain references
		path := filepath.Join(t.TempDir(), FileName)
		db, err := sql.Open("sqlite", "file:"+path)
		require.NoError(t, err)
		ctx := t.Context()
		_, err = db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		    version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`)
		require.NoError(t, err)
		for _, m := range readMigrations() {
			_, err = db.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, applied_at) VALUES (?, 0)`, m.version)
			require.NoError(t, err)
		}
		_, err = db.ExecContext(ctx, `CREATE TABLE children (
		    id INTEGER PRIMARY KEY, pid INTEGER NOT NULL, session_id TEXT NOT NULL DEFAULT '',
		    session_name TEXT NOT NULL DEFAULT '', workspace TEXT NOT NULL DEFAULT '',
		    argv TEXT, log_path TEXT, started_at INTEGER NOT NULL,
		    exited_at INTEGER NOT NULL DEFAULT 0, exit_code INTEGER,
		    exit_note TEXT NOT NULL DEFAULT '', log_tail TEXT NOT NULL DEFAULT '',
		    origin TEXT NOT NULL DEFAULT 'swarm', oneshot INTEGER NOT NULL DEFAULT 0)`)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `CREATE TABLE chains (
		    id TEXT PRIMARY KEY, parent_id TEXT NOT NULL, child_id TEXT NOT NULL,
		    final_prompt TEXT NOT NULL DEFAULT '', child_prompt TEXT NOT NULL,
		    pending_id TEXT NOT NULL, state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '',
		    created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		st, err := Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = st.Close() })

		cols, err := st.tableColumns(ctx, "children")
		require.NoError(t, err)
		for _, col := range launchColumns {
			assert.Contains(t, cols, col.name)
		}
		chainCols, err := st.tableColumns(ctx, "chains")
		require.NoError(t, err)
		assert.Contains(t, chainCols, "composed")
		assert.Contains(t, chainCols, "final_attempt")
		tables, err := tableNames(t, st)
		require.NoError(t, err)
		assert.Contains(t, tables, "recovery")
		assert.Contains(t, tables, "session_rebinds")
		_, err = st.Children(ctx)
		require.NoError(t, err)
	})
}

// tableNames lists every table in the store's database.
func tableNames(t *testing.T, s *Store) ([]string, error) {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(),
		`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

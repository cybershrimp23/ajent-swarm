package store

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestStore opens a throwaway database in an isolated temp directory.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), FileName))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestDSN(t *testing.T) {
	t.Parallel()

	t.Run("escapes_special_characters", func(t *testing.T) {
		for _, path := range []string{
			filepath.Join("/home/jent", FileName),
			"/home/jent/50% & odds?+#1/" + FileName,
			"//tmp/double-slash-root/" + FileName,
		} {
			u, err := url.Parse(dsn(path))
			require.NoError(t, err)
			assert.Empty(t, u.Host)
			assert.Equal(t, path, u.Path)
		}
	})

	t.Run("relative_path_avoids_authority", func(t *testing.T) {
		u, err := url.Parse(dsn(filepath.Join("rel dir?x", FileName)))
		require.NoError(t, err)
		assert.Empty(t, u.Host)
		assert.Equal(t, "rel%20dir%3Fx/"+FileName, u.Opaque)
	})

	t.Run("pragmas_apply_in_order", func(t *testing.T) {
		u, err := url.Parse(dsn(filepath.Join("/tmp", FileName)))
		require.NoError(t, err)
		assert.Equal(t, pragmas, u.Query()["_pragma"])
	})
}

func TestOpen(t *testing.T) {
	t.Parallel()

	t.Run("migrations_apply_twice", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), FileName)
		first, err := Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = first.Close() })

		reopened, err := Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close() })

		var count int
		require.NoError(t, reopened.db.QueryRowContext(
			t.Context(), `SELECT COUNT(*) FROM schema_migrations`).Scan(&count))
		assert.Equal(t, len(readMigrations()), count)

		_, err = reopened.db.ExecContext(t.Context(), `SELECT 1 FROM users`)
		assert.NoError(t, err)
	})

	t.Run("writes_survive_reopen", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), FileName)
		first, err := Open(path)
		require.NoError(t, err)
		ctx := t.Context()
		require.NoError(t, first.UpsertUserPassword(ctx, "jent", "$2a$12$hash"))
		require.NoError(t, first.Close())

		reopened, err := Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close() })

		u, err := reopened.User(ctx, "jent")
		require.NoError(t, err)
		assert.Equal(t, "$2a$12$hash", u.PasswordHash)
	})

	t.Run("special_character_path", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "50% & odds?+#1", FileName)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))

		first, err := Open(path)
		require.NoError(t, err)
		ctx := t.Context()
		require.NoError(t, first.UpsertUserPassword(ctx, "jent", "$2a$12$hash"))
		require.NoError(t, first.Close())

		reopened, err := Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = reopened.Close() })

		u, err := reopened.User(ctx, "jent")
		require.NoError(t, err)
		assert.Equal(t, "$2a$12$hash", u.PasswordHash)

		var mode string
		require.NoError(t, reopened.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode))
		assert.Equal(t, "wal", strings.ToLower(mode))
	})
}

package logrotate

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriter(t *testing.T) {
	t.Parallel()

	t.Run("writer_rotates_at_cap", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "swarm.log")
		w, err := NewWriter(path, 40, 2)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })

		line := strings.Repeat("a", 16)
		for i := 0; i < 10; i++ {
			_, err = w.Write([]byte(line + "\n"))
			require.NoError(t, err)
		}

		// the live file keeps whole lines only and the archives hold the rest,
		// oldest content furthest from the live name
		live, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.LessOrEqual(t, len(live), 34)
		assert.NotEmpty(t, live)

		one, err := os.ReadFile(path + ".1")
		require.NoError(t, err)
		assert.NotEmpty(t, one)
		assert.Empty(t, strings.Trim(string(one), "a\n"))

		// the cap bounds the archive count
		assert.NoFileExists(t, path+".3")
	})

	t.Run("writer_zero_cap_disables_rotation", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "swarm.log")
		w, err := NewWriter(path, 0, 2)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })

		_, err = w.Write([]byte(strings.Repeat("x", 200)))
		require.NoError(t, err)
		assert.NoFileExists(t, path+".1")
	})

	t.Run("write_after_close", func(t *testing.T) {
		w, err := NewWriter(filepath.Join(t.TempDir(), "swarm.log"), 10, 1)
		require.NoError(t, err)
		require.NoError(t, w.Close())

		_, err = w.Write([]byte("late"))
		require.ErrorIs(t, err, ErrClosed)
		assert.NoError(t, w.Close())
	})

	t.Run("writer_recovers_after_failed_shift", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "swarm.log")
		// a directory parked at path.2 blocks moving the existing archive up
		require.NoError(t, os.Mkdir(path+".2", 0o700))

		w, err := NewWriter(path, 40, 2)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })

		line := strings.Repeat("a", 16) + "\n"
		// the first rotation fills path.1, the second hits the blocker and
		// degrades to writing through the still-open live file
		for i := 0; i < 5; i++ {
			_, err = w.Write([]byte(line))
			require.NoError(t, err)
		}

		live, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(live), "logrotate:")
		assert.True(t, strings.HasSuffix(string(live), line))
		one, err := os.ReadFile(path + ".1")
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat(line, 2), string(one))
		blocked, err := os.Stat(path + ".2")
		require.NoError(t, err)
		assert.True(t, blocked.IsDir())

		// clearing the blocker lets a later write rotate normally again
		require.NoError(t, os.Remove(path+".2"))
		_, err = w.Write([]byte(line))
		require.NoError(t, err)

		live, err = os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, line, string(live)) // fresh live file holds the new write only
		one, err = os.ReadFile(path + ".1")
		require.NoError(t, err)
		assert.Contains(t, string(one), "logrotate:") // degraded content was archived
		two, err := os.ReadFile(path + ".2")
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat(line, 2), string(two))
	})

	t.Run("writer_recovers_after_failed_rename", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "swarm.log")
		// a directory parked at path.1 blocks renaming the live file onto it,
		// with no archive slots to shift first
		require.NoError(t, os.Mkdir(path+".1", 0o700))

		w, err := NewWriter(path, 10, 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })

		line := strings.Repeat("b", 16) + "\n"
		for i := 0; i < 2; i++ {
			_, err = w.Write([]byte(line))
			require.NoError(t, err)
		}

		// every write landed despite the failed rotation and one report
		live, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(live), "logrotate:")
		assert.True(t, strings.HasSuffix(string(live), strings.Repeat(line, 2)))
		blocked, err := os.Stat(path + ".1")
		require.NoError(t, err)
		assert.True(t, blocked.IsDir())

		require.NoError(t, os.Remove(path+".1"))
		_, err = w.Write([]byte(line))
		require.NoError(t, err)

		live, err = os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, line, string(live))
		one, err := os.ReadFile(path + ".1")
		require.NoError(t, err)
		assert.Contains(t, string(one), "logrotate:")
		assert.True(t, strings.HasSuffix(string(one), strings.Repeat(line, 2)))
	})

	t.Run("writer_recovers_when_reopen_fails", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "swarm.log")
		w, err := NewWriter(path, 10, 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })

		var reports bytes.Buffer
		w.errOut = &reports

		// a path whose parent is gone skips the rename as not-exist and fails
		// the reopen, leaving the writer with no open file at all
		line := strings.Repeat("c", 16) + "\n"
		w.path = filepath.Join(dir, "missing", "swarm.log")
		_, err = w.Write([]byte(line))
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrClosed)

		// the failure reaches stderr with its cause, reported once per condition
		assert.Contains(t, reports.String(), "logrotate:")
		assert.Contains(t, reports.String(), "open log "+w.path)
		reported := reports.Len()
		_, err = w.Write([]byte(line))
		require.Error(t, err)
		assert.Equal(t, reported, reports.Len())

		// restoring the path recovers on the next write without losing the file
		w.path = path
		_, err = w.Write([]byte("dddd"))
		require.NoError(t, err)
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "dddd", string(got))
	})

	t.Run("close_while_unhealthy", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "swarm.log")
		w, err := NewWriter(path, 10, 0)
		require.NoError(t, err)

		var reports bytes.Buffer
		w.errOut = &reports
		line := strings.Repeat("d", 16) + "\n"
		w.path = filepath.Join(dir, "missing", "swarm.log")
		_, err = w.Write([]byte(line))
		require.Error(t, err)

		assert.NoError(t, w.Close())
		assert.NoError(t, w.Close())

		// a closed writer stays closed even though the file is openable again
		w.path = path
		_, err = w.Write([]byte(line))
		require.ErrorIs(t, err, ErrClosed)
	})

	t.Run("failure_reported_once_per_condition", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "swarm.log")
		w, err := NewWriter(path, 10, 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })

		line := strings.Repeat("e", 16) + "\n"
		require.NoError(t, os.Mkdir(path+".1", 0o700))
		for i := 0; i < 2; i++ {
			_, err = w.Write([]byte(line))
			require.NoError(t, err)
		}
		live, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(live), "logrotate:"))

		// a successful rotation re-arms reporting for the next failure
		require.NoError(t, os.Remove(path+".1"))
		_, err = w.Write([]byte(line))
		require.NoError(t, err)
		require.NoError(t, os.Remove(path+".1"))
		require.NoError(t, os.Mkdir(path+".1", 0o700))
		_, err = w.Write([]byte(line))
		require.NoError(t, err)

		live, err = os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(live), "logrotate:"))
	})
}

func TestTruncateRotate(t *testing.T) {
	t.Parallel()

	t.Run("truncate_rotate_over_cap", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "child.log")
		old := strings.Repeat("o", 50)
		require.NoError(t, os.WriteFile(path, []byte(old), 0o600))

		require.NoError(t, TruncateRotate(path, 32, 2))

		live, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Empty(t, live)
		got, err := os.ReadFile(path + ".1")
		require.NoError(t, err)
		assert.Equal(t, old, string(got))
	})

	t.Run("truncate_under_cap_and_missing", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "child.log")
		require.NoError(t, os.WriteFile(path, []byte("small"), 0o600))

		require.NoError(t, TruncateRotate(path, 100, 1))
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "small", string(got))
		assert.NoFileExists(t, path+".1")

		assert.NoError(t, TruncateRotate(filepath.Join(dir, "absent.log"), 1, 1))
	})

	t.Run("truncate_shifts_archives", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "child.log")
		require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("n", 40)), 0o600))
		require.NoError(t, os.WriteFile(path+".1", []byte("first"), 0o600))
		require.NoError(t, os.WriteFile(path+".2", []byte("second"), 0o600))

		require.NoError(t, TruncateRotate(path, 16, 2))

		// second rotates off the end, first moves up, live content becomes .1
		got, err := os.ReadFile(path + ".1")
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat("n", 40), string(got))
		got, err = os.ReadFile(path + ".2")
		require.NoError(t, err)
		assert.Equal(t, "first", string(got))
		assert.NoFileExists(t, path+".3")
		live, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Empty(t, live)
	})

	t.Run("truncate_zero_cap", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "child.log")
		require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("n", 40)), 0o600))

		require.NoError(t, TruncateRotate(path, 0, 1))
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Len(t, got, 40)
	})

	t.Run("truncate_zero_backups", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "child.log")
		require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("n", 40)), 0o600))
		require.NoError(t, os.WriteFile(path+".1", []byte("stale"), 0o600))

		require.NoError(t, TruncateRotate(path, 16, 0))
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Empty(t, got)
		stale, err := os.ReadFile(path + ".1")
		require.NoError(t, err)
		assert.Equal(t, "stale", string(stale))
	})
}

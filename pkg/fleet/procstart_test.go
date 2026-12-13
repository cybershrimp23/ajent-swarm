//go:build unix

package fleet

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// skipWithoutProcStart skips a test that needs process start times.
func skipWithoutProcStart(t *testing.T) {
	t.Helper()
	if !procStartSupported() {
		t.Skip("process start times are unavailable")
	}
}

// liveStart returns a live process's start time the way a persisted row
// carries it, so adopt trusts the stand-in. The store keeps whole seconds,
// and platforms without process start times keep an hour-ago stamp, where
// adopt judges liveness alone.
func liveStart(t *testing.T, pid int) time.Time {
	t.Helper()
	if start, ok := procStart(pid); ok {
		return start.Truncate(time.Second)
	}
	return time.Now().Add(-time.Hour)
}

func TestProcStart(t *testing.T) {
	skipWithoutProcStart(t)
	t.Parallel()

	t.Run("live_process", func(t *testing.T) {
		start, ok := procStart(os.Getpid())
		require.True(t, ok)
		assert.False(t, start.IsZero())
		assert.False(t, start.After(time.Now()))
	})

	t.Run("dead_pid", func(t *testing.T) {
		_, ok := procStart(deadPID(t))
		assert.False(t, ok)
	})

	t.Run("zero_pid", func(t *testing.T) {
		_, ok := procStart(0)
		assert.False(t, ok)
	})
}

func TestStillOurs(t *testing.T) {
	skipWithoutProcStart(t)
	t.Parallel()

	start, ok := procStart(os.Getpid())
	require.True(t, ok)

	tests := []struct {
		name string
		pid  int
		at   time.Time
		want bool
	}{
		{"live_process_matches", os.Getpid(), start.Truncate(time.Second), true},
		{"store_truncation_matches", os.Getpid(), start.Add(-time.Second), true},
		{"dead_pid", deadPID(t), start, false},
		{"reused_pid", os.Getpid(), start.Add(-time.Hour), false},
		{"outside_slack", os.Getpid(), start.Add(-procStartSlack - time.Second), false},
		{"zero_pid", 0, start, false},
		{"unstamped", os.Getpid(), time.Time{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, stillOurs(tt.pid, tt.at))
		})
	}
}

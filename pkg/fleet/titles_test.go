package fleet

import (
	"context"
	"errors"
	"maps"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fleettest "github.com/jentfoo/ajent-swarm/pkg/fleet/fleettest"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
)

// titleMemStore is an in-memory TitleStore for manager-level tests. The
// manager touches it from handler goroutines and the async namer, so every
// access locks.
type titleMemStore struct {
	mu     sync.Mutex
	titles map[string]string
}

func newTitleMemStore() *titleMemStore {
	return &titleMemStore{titles: make(map[string]string)}
}

func (s *titleMemStore) SetSessionTitle(_ context.Context, sessionID, title string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// an empty title records a clear, mirroring the store's unset marker
	s.titles[sessionID] = title
	return nil
}

func (s *titleMemStore) SessionTitles(context.Context) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.titles))
	for id, t := range s.titles {
		out[id] = t
	}
	return out, nil
}

func (s *titleMemStore) SessionTitle(_ context.Context, sessionID string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	title, ok := s.titles[sessionID]
	return title, ok, nil
}

// flakyTitleStore fails reads while armed, simulating the failed start seed
// that leaves a manager cache cold over rows its store still holds.
type flakyTitleStore struct {
	TitleStore
	fail atomic.Bool
}

func (s *flakyTitleStore) SessionTitles(ctx context.Context) (map[string]string, error) {
	if s.fail.Load() {
		return nil, errors.New("read forced to fail")
	}
	return s.TitleStore.SessionTitles(ctx)
}

func (s *flakyTitleStore) SessionTitle(ctx context.Context, sessionID string) (string, bool, error) {
	if s.fail.Load() {
		return "", false, errors.New("read forced to fail")
	}
	return s.TitleStore.SessionTitle(ctx, sessionID)
}

// snapshot copies the store for direct assertions in tests.
func (s *titleMemStore) snapshot() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.titles)
}

func TestTitles(t *testing.T) {
	t.Run("manager_titles", func(t *testing.T) {
		store := newTitleMemStore()
		m, home := newTestFleetWithTitles(t, store)

		f := fleettest.New(t, home, fleettest.Options{SessionID: "01TITLED0000000000"})
		f.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, f.SessionID(), ChildOnline)

		// a rename writes through and shows up on the listing
		require.NoError(t, m.SetTitle(t.Context(), f.SessionID(), "fix login flow"))
		rows := m.Sessions()
		require.Len(t, rows, 1)
		assert.Equal(t, "fix login flow", rows[0].Title)
		assert.Empty(t, rows[0].Name)

		// clearing falls back to name-less labels
		require.NoError(t, m.SetTitle(t.Context(), f.SessionID(), ""))
		rows = m.Sessions()
		require.Len(t, rows, 1)
		assert.Empty(t, rows[0].Title)
	})

	t.Run("titles_survive_restart", func(t *testing.T) {
		store := newTitleMemStore()
		m := New(Options{Log: testLogger(), TitleStore: store})
		ctx, cancel := context.WithCancel(t.Context())
		m.Start(ctx)
		require.NoError(t, m.SetTitle(ctx, "01TITLED0000000000", "couch session"))
		m.Stop()
		cancel()

		// a fresh manager over the same store loads its titles at Start
		m2 := New(Options{Log: testLogger(), TitleStore: store})
		ctx2 := t.Context()
		m2.Start(ctx2)
		t.Cleanup(m2.Stop)
		assert.Equal(t, "couch session", m2.titleFor("01TITLED0000000000"))
	})

	t.Run("titles_require_store", func(t *testing.T) {
		m := New(Options{Log: testLogger()})
		err := m.SetTitle(t.Context(), "01A", "x")
		require.ErrorIs(t, err, ErrNoTitleStore)
	})

	t.Run("set_title_validation", func(t *testing.T) {
		store := newTitleMemStore()
		m := New(Options{Log: testLogger(), TitleStore: store})
		ctx := t.Context()

		err := m.SetTitle(ctx, "  ", "x")
		require.ErrorIs(t, err, ErrUnknownSession)

		// oversized titles clip instead of poisoning rows
		require.NoError(t, m.SetTitle(ctx, "01A", string(make([]rune, maxTitleRunes+10))))
		assert.Len(t, store.snapshot()["01A"], maxTitleRunes)
	})
}

func TestSetTitleIfUnset(t *testing.T) {
	t.Parallel()

	t.Run("writes_when_unset", func(t *testing.T) {
		store := newTitleMemStore()
		m := New(Options{Log: testLogger(), TitleStore: store})

		wrote, err := m.setTitleIfUnset(t.Context(), "01A", "auto label")
		require.NoError(t, err)
		assert.True(t, wrote)
		assert.Equal(t, "auto label", store.snapshot()["01A"])
	})

	t.Run("skips_renamed_session", func(t *testing.T) {
		store := newTitleMemStore()
		m := New(Options{Log: testLogger(), TitleStore: store})
		require.NoError(t, m.SetTitle(t.Context(), "01A", "human rename"))

		wrote, err := m.setTitleIfUnset(t.Context(), "01A", "auto label")
		require.NoError(t, err)
		assert.False(t, wrote)
		assert.Equal(t, "human rename", store.snapshot()["01A"])
	})

	t.Run("skips_stored_title_cold_cache", func(t *testing.T) {
		store := newTitleMemStore()
		m := New(Options{Log: testLogger(), TitleStore: store})
		// the row exists without ever reaching the manager cache, as after a
		// failed start seed
		require.NoError(t, store.SetSessionTitle(t.Context(), "01A", "human rename"))

		wrote, err := m.setTitleIfUnset(t.Context(), "01A", "auto label")
		require.NoError(t, err)
		assert.False(t, wrote)
		assert.Equal(t, "human rename", store.snapshot()["01A"])
	})

	t.Run("skips_cleared_session", func(t *testing.T) {
		store := newTitleMemStore()
		m := New(Options{Log: testLogger(), TitleStore: store})
		require.NoError(t, m.SetTitle(t.Context(), "01A", "human rename"))
		require.NoError(t, m.SetTitle(t.Context(), "01A", ""))

		// a deliberate clear stays clear, the labeler never fills it back in
		wrote, err := m.setTitleIfUnset(t.Context(), "01A", "auto label")
		require.NoError(t, err)
		assert.False(t, wrote)
		titles := store.snapshot()
		assert.Contains(t, titles, "01A") // the clear's marker row
		assert.Empty(t, titles["01A"])
	})

	t.Run("read_error_skips_write", func(t *testing.T) {
		store := newTitleMemStore()
		flaky := &flakyTitleStore{TitleStore: store}
		flaky.fail.Store(true)
		m := New(Options{Log: testLogger(), TitleStore: flaky})

		wrote, err := m.setTitleIfUnset(t.Context(), "01A", "auto label")
		require.Error(t, err)
		assert.False(t, wrote)
		assert.Empty(t, store.snapshot()) // unverifiable state must not write
	})
}

func newTestFleetWithTitles(t *testing.T, store TitleStore) (*Manager, string) {
	t.Helper()
	home := testutil.IsolateHome(t)
	m := New(Options{
		Discover:      discoverAt(home),
		SavedSessions: savedAt(home),
		Log:           testLogger(),
		PollInterval:  testPoll,
		BackoffBase:   testBackoff,
		BackoffMax:    testBackoffHi,
		TitleStore:    store,
	})
	ctx, cancel := context.WithCancel(t.Context())
	m.Start(ctx)
	t.Cleanup(func() {
		cancel()
		m.Stop()
	})
	return m, home
}

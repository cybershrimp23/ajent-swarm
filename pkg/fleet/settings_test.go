package fleet

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fleettest "github.com/jentfoo/ajent-swarm/pkg/fleet/fleettest"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/llm"
	"github.com/jentfoo/ajent/pkg/session"
)

// settingsMemStore is an in-memory SettingsStore for manager-level tests,
// recording whether each write-through arrived with a deadline.
type settingsMemStore struct {
	mu       sync.Mutex
	settings map[string]string
	bounded  map[string]bool // key -> its newest write carried a deadline
}

func newSettingsMemStore() *settingsMemStore {
	return &settingsMemStore{
		settings: make(map[string]string),
		bounded:  make(map[string]bool),
	}
}

func (s *settingsMemStore) SetSetting(ctx context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, s.bounded[key] = ctx.Deadline()
	if value == "" {
		delete(s.settings, key)
		return nil
	}
	s.settings[key] = value
	return nil
}

// wroteBounded reports whether the key's newest write arrived with a deadline.
func (s *settingsMemStore) wroteBounded(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bounded[key]
}

func (s *settingsMemStore) Setting(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings[key], nil
}

func (s *settingsMemStore) snapshot() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.settings))
	for k, v := range s.settings {
		out[k] = v
	}
	return out
}

// storeDoor is one SetSetting parked before its row lands, released by the test.
type storeDoor struct {
	value string
	pass  chan struct{}
}

// gatedSettingsStore parks every SetSetting at a door until the test releases
// it, so tests pace write-throughs deterministically and watch their order.
type gatedSettingsStore struct {
	settingsMemStore
	started atomic.Int64 // writes that reached a door
	doors   chan *storeDoor
}

func newGatedSettingsStore() *gatedSettingsStore {
	return &gatedSettingsStore{
		settingsMemStore: *newSettingsMemStore(),
		doors:            make(chan *storeDoor, 16),
	}
}

func (s *gatedSettingsStore) SetSetting(ctx context.Context, key, value string) error {
	door := &storeDoor{value: value, pass: make(chan struct{})}
	s.started.Add(1)
	s.doors <- door
	<-door.pass
	return s.settingsMemStore.SetSetting(ctx, key, value)
}

// nextDoor waits for the next write to reach its door.
func (s *gatedSettingsStore) nextDoor(t *testing.T) *storeDoor {
	t.Helper()
	select {
	case d := <-s.doors:
		return d
	case <-time.After(2 * time.Second):
		require.FailNow(t, "no settings write reached the store")
		return nil
	}
}

func TestSettings(t *testing.T) {
	t.Run("title_writes_serialize", func(t *testing.T) {
		store := newGatedSettingsStore()
		bin, _ := fakeNamerBin(t)
		m, _ := newTestFleetWithSettings(t, store, bin)
		ctx := t.Context()

		doneA := make(chan error, 1)
		go func() { doneA <- m.SetTitleModel(ctx, "alpha") }()
		doorA := store.nextDoor(t)
		require.Equal(t, "alpha", doorA.value)
		assert.Empty(t, store.snapshot()) // parked before the row landed

		doneB := make(chan error, 1)
		go func() { doneB <- m.SetTitleModel(ctx, "beta") }()

		// beta cannot reach the store while alpha's write-through is mid-flight,
		// so its cache update can never land after a newer one
		require.Never(t, func() bool { return store.started.Load() > 1 },
			100*time.Millisecond, testPoll)

		doorA.pass <- struct{}{}
		require.Eventually(t, func() bool { return m.TitleModel() == "alpha" }, time.Second, testPoll)
		assert.Equal(t, "alpha", store.snapshot()[SettingKeyTitleModel])

		doorB := store.nextDoor(t) // beta enters only after alpha fully landed
		require.Equal(t, "beta", doorB.value)
		doorB.pass <- struct{}{}
		require.Eventually(t, func() bool { return m.TitleModel() == "beta" }, time.Second, testPoll)
		assert.Equal(t, "beta", store.snapshot()[SettingKeyTitleModel])

		require.NoError(t, <-doneA)
		require.NoError(t, <-doneB)
	})

	t.Run("group_writes_serialize", func(t *testing.T) {
		store := newGatedSettingsStore()
		bin, _ := fakeNamerBin(t)
		m, _ := newTestFleetWithSettings(t, store, bin)
		ctx := t.Context()

		doneA := make(chan error, 1)
		go func() { doneA <- m.SetAutoGroupLaunches(ctx, false) }()
		doorOff := store.nextDoor(t)
		require.Equal(t, "0", doorOff.value)

		doneB := make(chan error, 1)
		go func() { doneB <- m.SetAutoGroupLaunches(ctx, true) }()

		// the second write-through waits out the first, cache update included
		require.Never(t, func() bool { return store.started.Load() > 1 },
			100*time.Millisecond, testPoll)

		doorOff.pass <- struct{}{}
		require.Eventually(t, func() bool { return !m.AutoGroupLaunches() }, time.Second, testPoll)
		assert.Equal(t, "0", store.snapshot()[SettingKeyAutoGroup])

		doorOn := store.nextDoor(t)
		require.Equal(t, "1", doorOn.value)
		doorOn.pass <- struct{}{}

		// enabling persists the cleared pause set inside its locked section, so
		// neither the switch nor that row is readable until the write lands
		doorPaused := store.nextDoor(t)
		require.Equal(t, "[]", doorPaused.value)
		doorPaused.pass <- struct{}{}

		require.Eventually(t, func() bool { return m.AutoGroupLaunches() }, time.Second, testPoll)
		assert.Equal(t, map[string]string{
			SettingKeyAutoGroup:       "1",
			SettingKeyAutoGroupPaused: "[]",
		}, store.snapshot())

		require.NoError(t, <-doneA)
		require.NoError(t, <-doneB)
	})

	t.Run("paused_persist_bounded", func(t *testing.T) {
		store := newSettingsMemStore()
		bin, _ := fakeNamerBin(t)
		m, _ := newTestFleetWithSettings(t, store, bin)

		require.NoError(t, m.SetTitleModel(t.Context(), "namer-model"))
		assert.True(t, store.wroteBounded(SettingKeyTitleModel))

		// enabling persists the cleared pause set from under mu
		require.NoError(t, m.SetAutoGroupLaunches(t.Context(), true))
		assert.True(t, store.wroteBounded(SettingKeyAutoGroupPaused))

		// a seeded resume persists through the same bounded write
		dirA, dirB := t.TempDir(), t.TempDir()
		m.mu.Lock()
		m.autoGroupPaused[filepath.Clean(dirA)] = struct{}{}
		m.autoGroupPaused[filepath.Clean(dirB)] = struct{}{}
		m.mu.Unlock()
		assert.Nil(t, m.ResumeAutoGroup("", dirA))
		assert.Equal(t, `["`+filepath.Clean(dirB)+`"]`, store.snapshot()[SettingKeyAutoGroupPaused])
		assert.True(t, store.wroteBounded(SettingKeyAutoGroupPaused))
	})

	t.Run("title_model_roundtrip", func(t *testing.T) {
		store := newSettingsMemStore()
		bin, _ := fakeNamerBin(t)
		m, _ := newTestFleetWithSettings(t, store, bin)

		assert.Empty(t, m.TitleModel()) // the store starts empty

		require.NoError(t, m.SetTitleModel(t.Context(), " namer-model "))
		assert.Equal(t, "namer-model", m.TitleModel())
		assert.Equal(t, map[string]string{SettingKeyTitleModel: "namer-model"}, store.snapshot())

		require.NoError(t, m.SetTitleModel(t.Context(), ""))
		assert.Empty(t, m.TitleModel())
		assert.Empty(t, store.snapshot()) // clearing removes the row
	})

	t.Run("title_model_needs_store", func(t *testing.T) {
		testutil.IsolateHome(t)
		m := New(Options{Log: testLogger(), PollInterval: testPoll,
			BackoffBase: testBackoff, BackoffMax: testBackoffHi})
		ctx, cancel := context.WithCancel(t.Context())
		m.Start(ctx)
		t.Cleanup(func() {
			cancel()
			m.Stop()
		})

		assert.ErrorIs(t, m.SetTitleModel(t.Context(), "m"), ErrNoSettingStore)
	})

	t.Run("auto_group_roundtrip", func(t *testing.T) {
		store := newSettingsMemStore()
		bin, _ := fakeNamerBin(t)
		m, _ := newTestFleetWithSettings(t, store, bin)

		assert.True(t, m.AutoGroupLaunches()) // the store starts empty, on by default

		require.NoError(t, m.SetAutoGroupLaunches(t.Context(), false))
		assert.False(t, m.AutoGroupLaunches())
		assert.Equal(t, map[string]string{SettingKeyAutoGroup: "0"}, store.snapshot())

		require.NoError(t, m.SetAutoGroupLaunches(t.Context(), true))
		assert.True(t, m.AutoGroupLaunches())
		// turning on also clears the per-directory pauses, an empty set rides as []
		assert.Equal(t, map[string]string{
			SettingKeyAutoGroup:       "1",
			SettingKeyAutoGroupPaused: "[]",
		}, store.snapshot())
	})

	t.Run("auto_group_off_survives_restart", func(t *testing.T) {
		store := newSettingsMemStore()
		bin, _ := fakeNamerBin(t)
		m, _ := newTestFleetWithSettings(t, store, bin)
		require.NoError(t, m.SetAutoGroupLaunches(t.Context(), false))

		// a fresh manager over the same store loads the switch at Start
		reborn, _ := newTestFleetWithSettings(t, store, bin)
		assert.False(t, reborn.AutoGroupLaunches())
	})

	t.Run("auto_group_needs_store", func(t *testing.T) {
		testutil.IsolateHome(t)
		m := New(Options{Log: testLogger(), PollInterval: testPoll,
			BackoffBase: testBackoff, BackoffMax: testBackoffHi})

		assert.ErrorIs(t, m.SetAutoGroupLaunches(t.Context(), false), ErrNoSettingStore)
	})

	t.Run("namer_runs_configured_model", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "namer-args.log")
		store := newSettingsMemStore()
		m, home := newTestFleetWithSettings(t, store, argsNamerBin(t, logPath, false))
		require.NoError(t, m.SetTitleModel(t.Context(), "namer-model"))

		nameOneSession(t, m, home, "01NAMERMODEL000000001")

		run, err := os.ReadFile(logPath)
		require.NoError(t, err)
		assert.Contains(t, string(run), "--model namer-model")
		assert.Equal(t, map[string]string{SettingKeyTitleModel: "namer-model"}, store.snapshot())
	})

	t.Run("namer_falls_back_to_default", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "namer-args.log")
		store := newSettingsMemStore()
		m, home := newTestFleetWithSettings(t, store, argsNamerBin(t, logPath, true))
		require.NoError(t, m.SetTitleModel(t.Context(), "missing-model"))

		// the configured run fails, the setting drops to the default and the same
		// naming attempt still lands a label through the plain run
		nameOneSession(t, m, home, "01NAMERFALLBK00000001")

		assert.Empty(t, store.snapshot())
		assert.Empty(t, m.TitleModel())
		run, err := os.ReadFile(logPath)
		require.NoError(t, err)
		assert.NotContains(t, string(run), "--model")
	})
}

func argsNamerBin(t *testing.T, logPath string, failWithModel bool) string {
	t.Helper()
	script := "#!/bin/sh\n"
	if failWithModel {
		script += `for arg in "$@"; do [ "$arg" = "--model" ] && exit 9; done` + "\n"
	}
	script += `printf '%s\n' "$*" >> ` + logPath + "\necho 'Fix login flow'\n"
	path := filepath.Join(t.TempDir(), "ajent-fake")
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	return path
}

func newTestFleetWithSettings(t *testing.T, store SettingsStore, bin string) (*Manager, string) {
	t.Helper()
	home := testutil.IsolateHome(t)
	m := New(Options{
		Discover:      discoverAt(home),
		SavedSessions: savedAt(home),
		Log:           testLogger(),
		PollInterval:  testPoll,
		BackoffBase:   testBackoff,
		BackoffMax:    testBackoffHi,
		AjentBin:      bin,
		TitleStore:    newTitleMemStore(),
		SettingStore:  store,
	})
	ctx, cancel := context.WithCancel(t.Context())
	m.Start(ctx)
	t.Cleanup(func() {
		cancel()
		m.Stop()
	})
	return m, home
}

func nameOneSession(t *testing.T, m *Manager, home, sessionID string) {
	t.Helper()
	f := fleettest.New(t, home, fleettest.Options{SessionID: sessionID})
	f.WriteRegistry(t, os.Getpid(), time.Now())
	waitForState(t, m, f.SessionID(), ChildOnline)
	f.Broadcast(ctl.EventEntryAppend, ctl.EntryData{Entry: wireEntry(session.Entry{
		ID:   "01SETTINGPROMPT000001",
		Type: session.TypeMessage,
		Data: mustJSON(session.MessageData{
			Message: llm.Text(llm.RoleUser, "fix the login flow"),
		}),
	})})
	require.Eventually(t, func() bool {
		rows := m.Sessions()
		return len(rows) == 1 && rows[0].Title == "Fix login flow"
	}, 2*time.Second, testPoll)
}

package fleet

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleettest "github.com/jentfoo/ajent-swarm/pkg/fleet/fleettest"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/llm"
	"github.com/jentfoo/ajent/pkg/session"
)

func TestSanitizeSessionTitle(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain_one_line", "Fix the login flow", "Fix the login flow"},
		{"padded_spaces_collapse", "  padded   spaces  collapse ", "padded spaces collapse"},
		{"first_line_wins", "first line only\nsecond line dropped", "first line only"},
		{"blank_output", "\n", ""},
		{"empty_output", "", ""},
		{"tool_call_then_title",
			"<tool_call>\n{\"name\": \"agent_start\"}\n</tool_call>\nFix the login flow", "Fix the login flow"},
		{"interleaved_tags_skip_to_last",
			"first try\n<arg_key>\nsecond try\n</tool_call>\nreal title", "real title"},
		{"markup_only", "<tool_call>\n{\"name\": \"read\"}\n</tool_call>\n", ""},
		{"blank_lines_after_tag_skipped", "</tool_call>\n\n   \nFix the login flow", "Fix the login flow"},
		{"indented_closing_tag", "\t </tool_call>  \nFix the login flow", "Fix the login flow"},
		{"brackets_with_spaces_are_content", "<invoke some tool>", "<invoke some tool>"},
		{"markup_inside_prose_kept", "Fix <div> layout now", "Fix <div> layout now"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, sanitizeSessionTitle(tc.in))
		})
	}
}

func TestNamer(t *testing.T) {
	t.Run("titles_from_first_prompt", func(t *testing.T) {
		store := newTitleMemStore()
		owned := func(inst ctl.Instance) bool { return inst.SessionID == "01AUTOTITLE0000000" }
		bin, _ := fakeNamerBin(t)
		m, home := newTestFleetWithTitlesAndBin(t, store, bin, owned)

		f := fleettest.New(t, home, fleettest.Options{SessionID: "01AUTOTITLE0000000"})
		first := session.Entry{
			ID:   "01PROMPTENTRY00000000",
			Type: session.TypeMessage,
			Data: mustJSON(session.MessageData{
				Message: llm.Text(llm.RoleUser, "fix the login flow"),
			}),
		}
		f.WriteTranscript(t, first)
		f.WriteRegistry(t, os.Getpid(), time.Now())

		waitForState(t, m, f.SessionID(), ChildOnline)

		// the labeler runs once over the first typed prompt recovered from the
		// transcript at attach and writes through swarm's own title store
		require.Eventually(t, func() bool {
			return store.snapshot()[f.SessionID()] == "Fix login flow"
		}, 2*time.Second, testPoll)

		// every surface sees the title, ajent's own session name stays clean
		rows := m.Sessions()
		require.Len(t, rows, 1)
		assert.Equal(t, "Fix login flow", rows[0].Title)
		assert.Empty(t, rows[0].Name)

		for _, req := range f.Received() {
			if req.Method == ctl.MethodSubmit {
				t.Fatalf("namer submitted %q upstream; titles must never touch ajent names",
					string(req.Params))
			}
		}
	})

	t.Run("oneshot_skips_titling", func(t *testing.T) {
		store := newTitleMemStore()
		bin, runs := fakeNamerBin(t)
		m, home := newTestFleetWithTitlesAndBin(t, store, bin, nil)

		f := fleettest.New(t, home, fleettest.Options{SessionID: "01CLIONESHOT000000", Oneshot: true})
		f.WriteTranscript(t, adoptedTranscript(true)...)
		f.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, f.SessionID(), ChildOnline)

		// no labeler spend, no title
		require.Never(t, func() bool { return runs() > 0 }, 200*time.Millisecond, testPoll)
		assert.Empty(t, store.snapshot()[f.SessionID()])
	})

	t.Run("queued_first_prompt_names", func(t *testing.T) {
		store := newTitleMemStore()
		bin, runs := fakeNamerBin(t)
		home := testutil.IsolateHome(t)
		m := New(Options{
			Discover:       discoverAt(home),
			SavedSessions:  savedAt(home),
			Log:            testLogger(),
			PollInterval:   testPoll,
			BackoffBase:    testBackoff,
			BackoffMax:     testBackoffHi,
			AjentBin:       bin,
			TitleStore:     store,
			ParkIdleWindow: time.Hour, // hold the flush: naming must not wait for the run
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)

		f := fleettest.New(t, home, fleettest.Options{SessionID: "01QUEUENAME00000000"})
		f.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, f.SessionID(), ChildOnline)

		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(),
			ctl.SubmitParams{Line: "fix the login flow", PendingID: "p1"}))

		// the labeler runs once over the queued prompt before its run starts
		require.Eventually(t, func() bool {
			return store.snapshot()[f.SessionID()] == "Fix login flow"
		}, 2*time.Second, testPoll)
		assert.Equal(t, 1, runs())

		for _, req := range f.Received() {
			if req.Method == ctl.MethodSubmit {
				t.Fatalf("namer submitted %q upstream; titles must never touch ajent names",
					string(req.Params))
			}
		}
	})

	t.Run("queued_shell_line_never_names", func(t *testing.T) {
		store := newTitleMemStore()
		bin, runs := fakeNamerBin(t)
		m, home := newTestFleetWithTitlesAndBin(t, store, bin, nil)

		f := fleettest.New(t, home, fleettest.Options{SessionID: "01QUEUESHELL0000000"})
		f.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, f.SessionID(), ChildOnline)

		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(),
			ctl.SubmitParams{Line: "!ls -la", PendingID: "p1"}))

		// only prompts are start prompts: a queued shell run names nothing
		require.Never(t, func() bool { return runs() > 0 }, 120*time.Millisecond, testPoll)
	})

	t.Run("adopted_session_auto_titles", func(t *testing.T) {
		t.Run("names_from_backfill", func(t *testing.T) {
			store := newTitleMemStore()
			bin, runs := fakeNamerBin(t)
			m, home := newTestFleetWithTitlesAndBin(t, store, bin, nil)

			f := fleettest.New(t, home, fleettest.Options{SessionID: "01ADOPTNAME000000001"})
			f.WriteTranscript(t, adoptedTranscript(true)...)
			f.WriteRegistry(t, os.Getpid(), time.Now())

			waitForState(t, m, f.SessionID(), ChildOnline)
			require.Eventually(t, func() bool {
				return store.snapshot()[f.SessionID()] == "Fix login flow"
			}, 2*time.Second, testPoll)

			rows := m.Sessions()
			require.Len(t, rows, 1)
			assert.Equal(t, "Fix login flow", rows[0].Title)
			assert.Equal(t, 1, runs())

			// a reconnect re-prepares through the same backfill without renaming
			dials := f.DialCount()
			f.DropConns()
			require.Eventually(t, func() bool { return f.DialCount() > dials }, 2*time.Second, testPoll)
			waitForState(t, m, f.SessionID(), ChildOnline)
			assert.Equal(t, 1, runs())

			for _, req := range f.Received() {
				if req.Method == ctl.MethodSubmit {
					t.Fatalf("namer submitted %q upstream; titles must never touch ajent names",
						string(req.Params))
				}
			}
		})

		t.Run("stored_title_skips_run", func(t *testing.T) {
			store := newTitleMemStore()
			bin, runs := fakeNamerBin(t)
			m, home := newTestFleetWithTitlesAndBin(t, store, bin, nil)

			f := fleettest.New(t, home, fleettest.Options{SessionID: "01ADOPTNAMED000000001"})
			f.WriteTranscript(t, adoptedTranscript(true)...)
			require.NoError(t, m.SetTitle(t.Context(), f.SessionID(), "human rename"))
			f.WriteRegistry(t, os.Getpid(), time.Now())

			waitForState(t, m, f.SessionID(), ChildOnline)

			rows := m.Sessions()
			require.Len(t, rows, 1)
			assert.Equal(t, "human rename", rows[0].Title) // the stored title wins
			require.Never(t, func() bool { return runs() > 0 }, 60*time.Millisecond, testPoll)
		})

		t.Run("no_prompt_waits_for_append", func(t *testing.T) {
			store := newTitleMemStore()
			bin, runs := fakeNamerBin(t)
			m, home := newTestFleetWithTitlesAndBin(t, store, bin, nil)

			f := fleettest.New(t, home, fleettest.Options{SessionID: "01ADOPTQUIET000000001"})
			entries := adoptedTranscript(false)
			f.WriteTranscript(t, entries...)
			f.WriteRegistry(t, os.Getpid(), time.Now())

			waitForState(t, m, f.SessionID(), ChildOnline)
			require.Never(t, func() bool { return runs() > 0 }, 60*time.Millisecond, testPoll)

			// the first typed prompt still names it through the live event path
			f.Broadcast(ctl.EventEntryAppend, ctl.EntryData{Entry: wireEntry(fleettest.Entry{
				ID:       "01ADOPTMSG0000000002",
				ParentID: entries[0].ID,
				Type:     session.TypeMessage,
				Data: mustJSON(session.MessageData{
					Message: llm.Text(llm.RoleUser, "fix the login flow"),
				}),
			})})

			require.Eventually(t, func() bool {
				return store.snapshot()[f.SessionID()] == "Fix login flow"
			}, 2*time.Second, testPoll)
			assert.Equal(t, 1, runs())
		})
	})

	t.Run("rename_during_run_wins", func(t *testing.T) {
		store := newTitleMemStore()
		bin, started, done, release := gatedNamerBin(t)
		m, home := newTestFleetWithTitlesAndBin(t, store, bin, nil)

		f := fleettest.New(t, home, fleettest.Options{SessionID: "01RENAMERACE0000001"})
		f.WriteTranscript(t, adoptedTranscript(true)...)
		f.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, f.SessionID(), ChildOnline)

		// the user renames while the labeler sits mid-run: the multi-minute
		// schedule-to-write window must not swallow it
		require.Eventually(t, func() bool { return started() == 1 }, 2*time.Second, testPoll)
		require.NoError(t, m.SetTitle(t.Context(), f.SessionID(), "human rename"))
		release()

		require.Eventually(t, func() bool { return done() == 1 }, 2*time.Second, testPoll)
		require.Never(t, func() bool {
			return store.snapshot()[f.SessionID()] == "Fix login flow"
		}, 300*time.Millisecond, testPoll)
		assert.Equal(t, "human rename", m.titleFor(f.SessionID()))

		rows := m.Sessions()
		require.Len(t, rows, 1)
		assert.Equal(t, "human rename", rows[0].Title)
	})

	t.Run("clear_during_run_wins", func(t *testing.T) {
		store := newTitleMemStore()
		bin, started, done, release := gatedNamerBin(t)
		m, home := newTestFleetWithTitlesAndBin(t, store, bin, nil)

		f := fleettest.New(t, home, fleettest.Options{SessionID: "01CLEARRACE0000001"})
		f.WriteTranscript(t, adoptedTranscript(true)...)
		f.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, f.SessionID(), ChildOnline)

		// the user renames then clears while the labeler sits mid-run: the
		// empty row is the clear's marker, the label must not refill it
		require.Eventually(t, func() bool { return started() == 1 }, 2*time.Second, testPoll)
		require.NoError(t, m.SetTitle(t.Context(), f.SessionID(), "human rename"))
		require.NoError(t, m.SetTitle(t.Context(), f.SessionID(), ""))
		release()

		require.Eventually(t, func() bool { return done() == 1 }, 2*time.Second, testPoll)
		require.Never(t, func() bool {
			return store.snapshot()[f.SessionID()] == "Fix login flow"
		}, 300*time.Millisecond, testPoll)
		titles := store.snapshot()
		assert.Contains(t, titles, f.SessionID()) // the clear's marker row
		assert.Empty(t, titles[f.SessionID()])
		assert.Empty(t, m.titleFor(f.SessionID()))
	})

	t.Run("store_checked_at_write", func(t *testing.T) {
		id := "01STORECHECK00000001"
		store := newTitleMemStore()
		require.NoError(t, store.SetSessionTitle(t.Context(), id, "human rename"))
		// the failed seed leaves the manager cache cold over a stored rename,
		// so naming schedules and only the write-time store read can save it
		flaky := &flakyTitleStore{TitleStore: store}
		flaky.fail.Store(true)
		bin, started, done, release := gatedNamerBin(t)
		m, home := newTestFleetWithTitlesAndBin(t, flaky, bin, nil)

		f := fleettest.New(t, home, fleettest.Options{SessionID: id})
		f.WriteTranscript(t, adoptedTranscript(true)...)
		f.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, f.SessionID(), ChildOnline)

		require.Eventually(t, func() bool { return started() == 1 }, 2*time.Second, testPoll)
		flaky.fail.Store(false) // the write-time read must now see the row
		release()

		require.Eventually(t, func() bool { return done() == 1 }, 2*time.Second, testPoll)
		require.Never(t, func() bool {
			return store.snapshot()[id] == "Fix login flow"
		}, 300*time.Millisecond, testPoll)
		assert.Equal(t, "human rename", store.snapshot()[id])
		assert.Empty(t, m.titleFor(id)) // the skip must not cache the dropped label
	})

	t.Run("scratch_transcript_removed", func(t *testing.T) {
		testutil.IsolateHome(t)
		scratch := t.TempDir()

		store, err := session.NewStore()
		require.NoError(t, err)
		saved, err := store.Dir(scratch)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(
			filepath.Join(saved, "run.jsonl"), []byte("{}\n"), 0o600))

		removeScratchTranscript(scratch)

		_, statErr := os.Stat(saved)
		assert.True(t, os.IsNotExist(statErr))
	})

	t.Run("skipped_without_bin", func(t *testing.T) {
		store := newTitleMemStore()
		m, home := newTestFleetWithTitles(t, store)

		f := fleettest.New(t, home, fleettest.Options{SessionID: "01NOBINNAME000000"})
		f.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, f.SessionID(), ChildOnline)

		assert.Empty(t, store.snapshot()) // no configured binary, nothing to run
	})

	t.Run("namer_runs_reasoning_off", func(t *testing.T) {
		store := newTitleMemStore()
		bin, env := envRecordingNamerBin(t)
		m, home := newTestFleetWithTitlesAndBin(t, store, bin, nil)
		// an operator's control.oneshot must never reach a labeler run
		t.Setenv("AJENT_CONTROL_ONESHOT", "true")

		f := fleettest.New(t, home, fleettest.Options{SessionID: "01NOREASON00000000"})
		f.WriteTranscript(t, adoptedTranscript(true)...)
		f.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, f.SessionID(), ChildOnline)

		require.Eventually(t, func() bool {
			return store.snapshot()[f.SessionID()] == "Fix login flow"
		}, 2*time.Second, testPoll)
		// a label never earns its reasoning spend, nor a registry record of its own
		assert.Equal(t, "off", env()["AJENT_REASONING_LEVEL"])
		assert.Equal(t, "false", env()["AJENT_CONTROL_ONESHOT"])
	})

	t.Run("fallback_gets_fresh_budget", func(t *testing.T) {
		store := newTitleMemStore()
		settings := newSettingsMemStore()
		require.NoError(t, settings.SetSetting(t.Context(), SettingKeyTitleModel, "slow-model"))
		bin, slow, fast := slowModelNamerBin(t)
		home := testutil.IsolateHome(t)

		prev := namerWait // the first attempt must burn its own budget alone
		namerWait = 250 * time.Millisecond
		t.Cleanup(func() { namerWait = prev })

		m := New(Options{
			Discover:       discoverAt(home),
			SavedSessions:  savedAt(home),
			Log:            testLogger(),
			PollInterval:   testPoll,
			BackoffBase:    testBackoff,
			BackoffMax:     testBackoffHi,
			AjentBin:       bin,
			TitleStore:     store,
			SettingStore:   settings,
			ParkIdleWindow: time.Hour,
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)

		f := fleettest.New(t, home, fleettest.Options{SessionID: "01FRESHBUDGET0000001"})
		f.WriteTranscript(t, adoptedTranscript(true)...)
		f.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, f.SessionID(), ChildOnline)

		require.Eventually(t, func() bool {
			return store.snapshot()[f.SessionID()] == "Fix login flow"
		}, 3*time.Second, testPoll)
		assert.Equal(t, 1, slow())
		assert.Equal(t, 1, fast())
		assert.Empty(t, settings.snapshot()[SettingKeyTitleModel]) // unusable model dropped
	})
}

func fakeNamerBin(t *testing.T) (string, func() int) {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "namer-runs")
	path := filepath.Join(dir, "ajent-fake")
	script := "#!/bin/sh\necho 'Fix login flow'\necho run >> " + marker + "\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	return path, func() int { return markerCount(marker) }
}

// fakeNamerBinOnly is fakeNamerBin without the run counter, for tests that
// never reach a labeler run.
func fakeNamerBinOnly(t *testing.T) string {
	t.Helper()
	bin, _ := fakeNamerBin(t)
	return bin
}

// gatedNamerBin answers like fakeNamerBin but holds each run until released,
// so a test can land facts mid-run. started counts launches and done counts
// the ones that ran to their answer.
func gatedNamerBin(t *testing.T) (bin string, started, done func() int, release func()) {
	t.Helper()
	dir := t.TempDir()
	startedMarker := filepath.Join(dir, "namer-started")
	doneMarker := filepath.Join(dir, "namer-done")
	gate := filepath.Join(dir, "namer-gate")
	path := filepath.Join(dir, "ajent-fake")
	script := "#!/bin/sh\n" +
		"echo run >> " + startedMarker + "\n" +
		"until [ -f " + gate + " ]; do sleep 0.01; done\n" +
		"echo 'Fix login flow'\n" +
		"echo run >> " + doneMarker + "\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	return path,
		func() int { return markerCount(startedMarker) },
		func() int { return markerCount(doneMarker) },
		func() {
			require.NoError(t, os.WriteFile(gate, []byte("go\n"), 0o600))
		}
}

// envRecordingNamerBin answers like fakeNamerBin and records the environment
// its child ran with, one KEY=value per line.
func envRecordingNamerBin(t *testing.T) (string, func() map[string]string) {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "env")
	path := filepath.Join(dir, "ajent-fake")
	script := "#!/bin/sh\nenv > " + out + "\necho 'Fix login flow'\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	return path, func() map[string]string {
		b, err := os.ReadFile(out)
		if err != nil { // never ran
			return map[string]string{}
		}
		env := make(map[string]string)
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if ok {
				env[k] = v
			}
		}
		return env
	}
}

// slowModelNamerBin times out past any shrunk budget when the args name
// slow-model (exec keeps the killed attempt from leaving pipe holders
// behind), answers at once otherwise. Each path counts its own runs.
func slowModelNamerBin(t *testing.T) (string, func() int, func() int) {
	t.Helper()
	dir := t.TempDir()
	slowMarker := filepath.Join(dir, "slow-runs")
	fastMarker := filepath.Join(dir, "fast-runs")
	path := filepath.Join(dir, "ajent-fake")
	script := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = \"slow-model\" ]; then\n" +
		"    echo run >> " + slowMarker + "\n    exec sleep 5\n  fi\n" +
		"done\n" +
		"echo 'Fix login flow'\n" +
		"echo run >> " + fastMarker + "\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	return path,
		func() int { return markerCount(slowMarker) },
		func() int { return markerCount(fastMarker) }
}

// markerCount counts the lines appended to a namer run marker file, zero
// before it exists.
func markerCount(path string) int {
	b, err := os.ReadFile(path)
	if err != nil { // never ran
		return 0
	}
	return bytes.Count(b, []byte{'\n'})
}

func adoptedTranscript(prompt bool) []fleettest.Entry {
	root := fleettest.Entry{
		ID:   "01ADOPTROOT0000000001",
		Type: session.TypeSession,
		Data: mustJSON(session.SessionData{Version: 1}),
	}
	out := []fleettest.Entry{root}
	if prompt {
		out = append(out, fleettest.Entry{
			ID:       "01ADOPTMSG0000000001",
			ParentID: root.ID,
			Type:     session.TypeMessage,
			Data: mustJSON(session.MessageData{
				Message: llm.Text(llm.RoleUser, "fix the login flow"),
			}),
		})
	}
	return out
}

func newTestFleetWithTitlesAndBin(t *testing.T, store TitleStore, bin string, owned func(ctl.Instance) bool) (*Manager, string) {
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
		Owned:         owned,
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

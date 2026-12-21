package fleet

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-analyze/bulk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fleettest "github.com/jentfoo/ajent-swarm/pkg/fleet/fleettest"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/llm"
	"github.com/jentfoo/ajent/pkg/session"
)

// newParkFleet starts a manager whose park window is tuned for tests.
func newParkFleet(t *testing.T, window time.Duration) (*Manager, *fleettest.Stub) {
	t.Helper()
	home := testutil.IsolateDir(t)
	m := New(Options{
		Log:            testLogger(),
		Discover:       discoverAt(home),
		SavedSessions:  savedAt(home),
		PollInterval:   testPoll,
		BackoffBase:    testBackoff,
		BackoffMax:     testBackoffHi,
		ParkIdleWindow: window,
	})
	m.Start(t.Context())
	t.Cleanup(m.Stop)
	f := fleettest.New(t, home, fleettest.Options{SessionID: "01PARKSESSION000000"})
	f.SetSnapshot(ctl.State{Session: ctl.Session{ID: f.SessionID()}})
	f.WriteRegistry(t, os.Getpid(), time.Now())
	waitForState(t, m, f.SessionID(), ChildOnline)
	return m, f
}

// submittedLines reads every submit the stub served.
func submittedLines(f *fleettest.Stub) []string {
	var lines []string
	for _, req := range f.Received() {
		if req.Method != ctl.MethodSubmit {
			continue
		}
		var p ctl.SubmitParams
		if json.Unmarshal(req.Params, &p) == nil {
			lines = append(lines, p.Line)
		}
	}
	return lines
}

// waitForRunning blocks until the listing row reports the session's busy flag.
func waitForRunning(t *testing.T, m *Manager, f *fleettest.Stub, running bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, s := range m.Sessions() {
			if s.SessionID == f.SessionID() {
				return s.Running == running
			}
		}
		return false
	}, 2*time.Second, testPoll)
}

// newProviderFleet pins AJENT_HOME, starts a manager and binds one serving
// stub reporting the given model key, ready for provider-scoped gate tests.
func newProviderFleet(t *testing.T, window time.Duration,
	sessionID, token, model string) (*Manager, string, *fleettest.Stub) {
	t.Helper()
	home := testutil.IsolateDir(t)
	m := New(Options{
		Log:            testLogger(),
		Discover:       discoverAt(home),
		SavedSessions:  savedAt(home),
		PollInterval:   testPoll,
		BackoffBase:    testBackoff,
		BackoffMax:     testBackoffHi,
		ParkIdleWindow: window,
	})
	m.Start(t.Context())
	t.Cleanup(m.Stop)

	f := fleettest.New(t, home, fleettest.Options{SessionID: sessionID, Token: token})
	f.SetSnapshot(ctl.State{
		Session: ctl.Session{ID: f.SessionID()},
		Model:   ctl.ModelState{Key: model},
	})
	f.WriteRegistry(t, os.Getpid(), time.Now())
	waitForState(t, m, f.SessionID(), ChildOnline)
	return m, home, f
}

// bindProviderStub adds a second serving stub to an existing fleet's home.
func bindProviderStub(t *testing.T, m *Manager, home, sessionID, token, model string) *fleettest.Stub {
	t.Helper()
	f := fleettest.New(t, home, fleettest.Options{SessionID: sessionID, Token: token})
	f.SetSnapshot(ctl.State{
		Session: ctl.Session{ID: f.SessionID()},
		Model:   ctl.ModelState{Key: model},
	})
	f.WriteRegistry(t, os.Getpid(), time.Now())
	waitForState(t, m, f.SessionID(), ChildOnline)
	return f
}

// memParkStore is an in-memory ParkStore, the persistence seam restart
// tests drive.
type memParkStore struct {
	mu   sync.Mutex
	rows []ParkedPrompt
	next int64
}

func newMemParkStore() *memParkStore { return &memParkStore{next: 1} }

func (s *memParkStore) SavePark(_ context.Context, p ParkedPrompt) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.ID = s.next
	s.next++
	s.rows = append(s.rows, p)
	return p.ID, nil
}

func (s *memParkStore) DeletePark(_ context.Context, id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = bulk.SliceFilterInPlace(func(p ParkedPrompt) bool { return p.ID != id }, s.rows)
	return nil
}

func (s *memParkStore) ClearParks(_ context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = bulk.SliceFilterInPlace(func(p ParkedPrompt) bool { return p.SessionID != sessionID }, s.rows)
	return nil
}

func (s *memParkStore) LoadParks(_ context.Context) ([]ParkedPrompt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.rows), nil
}

// all snapshots the store for assertions.
func (s *memParkStore) all() []ParkedPrompt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.rows)
}

// startParkFleetAt starts a manager over an existing isolated home with the
// persistence seam bound, so restart tests share one store across managers.
func startParkFleetAt(t *testing.T, store ParkStore, window time.Duration, home string) *Manager {
	t.Helper()
	m := New(Options{
		Log:            testLogger(),
		Discover:       discoverAt(home),
		SavedSessions:  savedAt(home),
		PollInterval:   testPoll,
		BackoffBase:    testBackoff,
		BackoffMax:     testBackoffHi,
		ParkIdleWindow: window,
		ParkStore:      store,
	})
	m.Start(t.Context())
	t.Cleanup(m.Stop)
	return m
}

// newChainParkFleet binds two serving stubs on separate providers over one
// fast manager, so a busy parent never masks the child's own provider gate
// while chain holds and park flushes interact.
func newChainParkFleet(t *testing.T) (*Manager, *fleettest.Stub, *fleettest.Stub) {
	t.Helper()
	home := testutil.IsolateDir(t)
	m := New(Options{
		Log:            testLogger(),
		Discover:       discoverAt(home),
		SavedSessions:  savedAt(home),
		PollInterval:   testPoll,
		BackoffBase:    testBackoff,
		BackoffMax:     testBackoffHi,
		ParkIdleWindow: chainWindow,
		ChainPoll:      chainTickEvery,
	})
	m.Start(t.Context())
	t.Cleanup(m.Stop)
	parent := fleettest.New(t, home, fleettest.Options{
		SessionID: "01CHAINPARKPARENT000", Token: "tok-parent",
	})
	parent.SetSnapshot(ctl.State{
		Session: ctl.Session{ID: parent.SessionID()},
		Model:   ctl.ModelState{Key: "anthropic/claude-test"},
	})
	parent.WriteRegistry(t, os.Getpid(), time.Now())
	waitForState(t, m, parent.SessionID(), ChildOnline)
	child := bindProviderStub(t, m, home, "01CHAINPARKCHILD0000", "tok-child", "openai/gpt-test")
	return m, parent, child
}

func TestParkPersistence(t *testing.T) {
	t.Parallel()
	t.Run("parked_lines_survive_restart", func(t *testing.T) {
		t.Parallel()
		home := testutil.IsolateDir(t)
		store := newMemParkStore()
		f := chainPersistStub(t, home, "01PARKSESSION000000", "park.jsonl")

		m1 := startParkFleetAt(t, store, time.Hour, home) // hold the flush past the stop
		waitForState(t, m1, f.SessionID(), ChildOnline)
		require.NoError(t, m1.QueueSubmit(t.Context(), f.SessionID(),
			ctl.SubmitParams{Line: "later", PendingID: "p1"}))
		require.Eventually(t, func() bool { return len(store.all()) == 1 }, time.Second, testPoll)

		m1.Stop()

		// the restart re-adopts the session and its queue; a short window lets it flush
		m2 := startParkFleetAt(t, store, 50*time.Millisecond, home)
		waitForState(t, m2, f.SessionID(), ChildOnline)
		require.Eventually(t, func() bool { return len(submittedLines(f)) == 1 },
			2*time.Second, testPoll)

		lines := submittedLines(f)
		assert.Equal(t, "later", lines[0])
		// the delivered row is gone, so a second restart never resubmits it
		assert.Empty(t, store.all())
	})

	t.Run("restart_recall_pops_the_stored_row", func(t *testing.T) {
		t.Parallel()
		home := testutil.IsolateDir(t)
		store := newMemParkStore()
		f := chainPersistStub(t, home, "01PARKSESSION000000", "park.jsonl")

		m1 := startParkFleetAt(t, store, time.Hour, home) // hold the flush past the stop
		waitForState(t, m1, f.SessionID(), ChildOnline)
		require.NoError(t, m1.QueueSubmit(t.Context(), f.SessionID(),
			ctl.SubmitParams{Line: "held", PendingID: "p1"}))
		require.Eventually(t, func() bool { return len(store.all()) == 1 }, time.Second, testPoll)
		m1.Stop()

		m2 := startParkFleetAt(t, store, time.Hour, home) // keep holding, read it back
		waitForState(t, m2, f.SessionID(), ChildOnline)
		params, ok, err := m2.QueueRecall(t.Context(), f.SessionID())
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "held", params.Line)
		// the recalled row is gone, nothing resubmits it after another restart
		require.Eventually(t, func() bool { return len(store.all()) == 0 }, time.Second, testPoll)
	})

	t.Run("exit_after_restart_clears_stored_rows", func(t *testing.T) {
		t.Parallel()
		home := testutil.IsolateDir(t)
		store := newMemParkStore()
		f := chainPersistStub(t, home, "01PARKSESSION000000", "park.jsonl")

		m1 := startParkFleetAt(t, store, time.Hour, home) // hold the flush past the stop
		waitForState(t, m1, f.SessionID(), ChildOnline)
		require.NoError(t, m1.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "never"}))
		require.Eventually(t, func() bool { return len(store.all()) == 1 }, time.Second, testPoll)
		m1.Stop()

		m2 := startParkFleetAt(t, store, time.Hour, home) // keep holding past the exit
		waitForState(t, m2, f.SessionID(), ChildOnline)
		f.Exit("done")
		waitForState(t, m2, f.SessionID(), ChildExited)
		assert.Empty(t, store.all()) // nothing can flush past an exit, rows go with it
	})
}

func TestPark(t *testing.T) {
	t.Parallel()
	t.Run("idle_session_waits_out_one_window", func(t *testing.T) {
		t.Parallel()
		m, f := newParkFleet(t, 50*time.Millisecond)
		// no known activity, but the park itself still lives one window so the
		// queued state is observable and recallable
		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "hello"}))
		require.Never(t, func() bool { return len(submittedLines(f)) > 0 }, 25*time.Millisecond, 5*time.Millisecond)
		require.Eventually(t, func() bool {
			return len(submittedLines(f)) == 1
		}, 2*time.Second, testPoll)
	})

	t.Run("busy_session_waits_for_quiet", func(t *testing.T) {
		t.Parallel()
		m, f := newParkFleet(t, 50*time.Millisecond)
		f.Broadcast(ctl.EventTurnStart, nil)
		waitForRunning(t, m, f, true) // the park must arm against the live turn
		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "later"}))
		f.Broadcast(ctl.EventTurnEnd, ctl.TurnEndData{Stop: "end_turn"})

		// the flush only lands once the turn end has aged past the window
		require.Never(t, func() bool { return len(submittedLines(f)) > 0 }, 25*time.Millisecond, 5*time.Millisecond)
		require.Eventually(t, func() bool {
			return len(submittedLines(f)) == 1
		}, 2*time.Second, testPoll)
	})

	t.Run("parked_facts_reach_the_digest", func(t *testing.T) {
		t.Parallel()
		m, f := newParkFleet(t, time.Hour)   // hold the flush, read the digest
		f.Broadcast(ctl.EventTurnStart, nil) // busy: the row reads working
		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "queued prompt"}))

		rows := m.Sessions()
		require.Eventually(t, func() bool {
			rows = m.Sessions()
			for _, s := range rows {
				if s.SessionID == f.SessionID() {
					return s.Parked == 1
				}
			}
			return false
		}, 2*time.Second, testPoll)
		for _, s := range rows {
			if s.SessionID == f.SessionID() {
				assert.Equal(t, "queued prompt", s.ParkedPrompt)
				assert.Positive(t, s.ParkedAt)
			}
		}

		digest := m.Attention()
		require.Len(t, digest, 1)
		assert.Equal(t, AttentionWorking, digest[0].Kind)
		assert.Equal(t, "queued: queued prompt", digest[0].Reason)
	})

	t.Run("parked_rows_reach_snapshot_and_init", func(t *testing.T) {
		t.Parallel()
		m, f := newParkFleet(t, time.Hour) // hold the flush, read the payloads
		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(),
			ctl.SubmitParams{Line: "queued prompt", PendingID: "p1"}))
		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(),
			ctl.SubmitParams{Line: "secret: hunter2", PendingID: "p2"}))

		st, err := m.Snapshot(t.Context(), f.SessionID())
		require.NoError(t, err)
		assert.Equal(t, []ctl.QueueRow{
			{ID: "p1", Text: "queued prompt"},
			{ID: "p2"}, // secrets redact to their id
		}, st.ParkedRows)

		// a freshly subscribing client learns the same list through its init
		frames := make(chan []byte, 4)
		sub, err := m.Subscribe(f.SessionID(), func(b []byte) { frames <- b }, func() {})
		require.NoError(t, err)
		t.Cleanup(func() { m.Unsubscribe(sub) })
		select {
		case raw := <-frames:
			var frame InitFrame
			require.NoError(t, json.Unmarshal(raw, &frame))
			assert.Equal(t, st.ParkedRows, frame.State.ParkedRows)
		case <-time.After(2 * time.Second):
			t.Fatal("no init frame arrived")
		}
	})

	t.Run("recall_pops_the_newest", func(t *testing.T) {
		t.Parallel()
		m, f := newParkFleet(t, time.Hour)
		f.Broadcast(ctl.EventTurnStart, nil) // hold the flush behind a live turn
		waitForRunning(t, m, f, true)
		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "first"}))
		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "second"}))

		params, ok, err := m.QueueRecall(t.Context(), f.SessionID())
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, "second", params.Line)

		_, ok, err = m.QueueRecall(t.Context(), f.SessionID())
		require.NoError(t, err)
		assert.True(t, ok) // "first" is still parked

		_, ok, err = m.QueueRecall(t.Context(), f.SessionID())
		require.NoError(t, err)
		assert.False(t, ok) // drained
	})

	t.Run("cap_refuses_extra_lines", func(t *testing.T) {
		t.Parallel()
		m, f := newParkFleet(t, time.Hour)
		f.Broadcast(ctl.EventTurnStart, nil) // hold the flush behind a live turn
		waitForRunning(t, m, f, true)
		for range maxParked {
			require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "x"}))
		}
		err := m.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "one too many"})
		require.Error(t, err)
		var ce *ctl.Error
		require.ErrorAs(t, err, &ce)
		assert.Equal(t, ctl.CodeBadRequest, ce.Code)
	})

	t.Run("exit_clears_parked_lines", func(t *testing.T) {
		t.Parallel()
		m, f := newParkFleet(t, time.Hour)
		f.Broadcast(ctl.EventTurnStart, nil) // hold the flush behind a live turn
		waitForRunning(t, m, f, true)
		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "never"}))
		f.Exit("done")
		waitForState(t, m, f.SessionID(), ChildExited)

		for _, s := range m.Sessions() {
			if s.SessionID == f.SessionID() {
				assert.Zero(t, s.Parked)
			}
		}
		assert.Empty(t, submittedLines(f))
	})

	t.Run("tool_wait_holds_the_flush", func(t *testing.T) {
		t.Parallel()
		m, f := newParkFleet(t, 50*time.Millisecond)
		// a tool call awaiting its result is work, however long the wait takes:
		// with no turn and no dialog to vouch for it, the tool events are all
		// the facts the gate gets
		f.Broadcast(ctl.EventToolStart, ctl.ToolStartData{ID: "c1", Name: "bash"})
		require.Eventually(t, func() bool {
			for _, s := range m.Sessions() {
				if s.SessionID == f.SessionID() {
					return s.OpenToolCalls == 1
				}
			}
			return false
		}, 2*time.Second, testPoll)
		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "later"}))

		require.Never(t, func() bool { return len(submittedLines(f)) > 0 },
			150*time.Millisecond, testPoll)

		// the result lands, the wait ends, one fresh window flushes the line
		f.Broadcast(ctl.EventToolResult, ctl.ToolResultData{ID: "c1", Name: "bash"})
		require.Eventually(t, func() bool {
			return len(submittedLines(f)) == 1
		}, 2*time.Second, testPoll)
	})

	t.Run("other_provider_busy_does_not_hold", func(t *testing.T) {
		t.Parallel()
		m, home, f := newProviderFleet(t, 50*time.Millisecond,
			"01PARKANTHROPIC00000", "tokenA", "anthropic/claude-test")
		g := bindProviderStub(t, m, home, "01PARKOPENAI0000000", "tokenB", "openai/gpt-test")

		// openai works forever while anthropic sits quiet: the parked line may not
		// wait out another provider's turn
		g.Broadcast(ctl.EventTurnStart, nil)
		waitForRunning(t, m, g, true)
		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "unblocked"}))
		require.Eventually(t, func() bool { return len(submittedLines(f)) == 1 },
			2*time.Second, testPoll)
	})

	t.Run("same_provider_busy_still_holds", func(t *testing.T) {
		t.Parallel()
		m, home, f := newProviderFleet(t, 50*time.Millisecond,
			"01PARKANTHROPIC00000", "tokenA", "anthropic/claude-test")
		g := bindProviderStub(t, m, home, "01PARKANTHROPICB0000", "tokenC", "anthropic/claude-b")

		// a peer on the same provider holds the gate until its turn ends
		g.Broadcast(ctl.EventTurnStart, nil)
		waitForRunning(t, m, g, true)
		require.NoError(t, m.QueueSubmit(t.Context(), f.SessionID(), ctl.SubmitParams{Line: "held"}))
		require.Never(t, func() bool { return len(submittedLines(f)) > 0 },
			150*time.Millisecond, testPoll)

		g.Broadcast(ctl.EventTurnEnd, ctl.TurnEndData{Stop: "end_turn"})
		require.Eventually(t, func() bool { return len(submittedLines(f)) == 1 },
			2*time.Second, testPoll)
	})

	t.Run("unknown_session_refused", func(t *testing.T) {
		t.Parallel()
		m, _ := newParkFleet(t, time.Hour)
		require.ErrorIs(t, m.QueueSubmit(t.Context(), "01NOBODY00000000", ctl.SubmitParams{Line: "hi"}), ErrUnknownSession)
		_, _, err := m.QueueRecall(t.Context(), "01NOBODY00000000")
		require.ErrorIs(t, err, ErrUnknownSession)
	})

	t.Run("chained_child_flushes_last", func(t *testing.T) {
		t.Parallel()
		m, parent, child := newChainParkFleet(t)
		parent.Broadcast(ctl.EventTurnStart, nil) // hold the chain behind a live turn
		waitForRunning(t, m, parent, true)

		ch, err := m.CreateChain(t.Context(), parent.SessionID(), child.SessionID(),
			ChainParams{ChildPrompt: "chained line"})
		require.NoError(t, err)
		require.NoError(t, m.QueueSubmit(t.Context(), child.SessionID(),
			ctl.SubmitParams{Line: "queued prompt", PendingID: "qp1"}))
		require.Eventually(t, func() bool {
			for _, s := range m.Sessions() {
				if s.SessionID == child.SessionID() {
					return s.Parked == 1
				}
			}
			return false
		}, time.Second, testPoll)

		// the child's provider sits quiet, yet a live inbound chain holds the
		// flush past one window: the handoff line lands first
		require.Never(t, func() bool { return len(submittedLines(child)) > 0 },
			3*chainWindow, chainTickEvery)
		assert.Equal(t, ChainWaiting, chainStateOf(t, m, ch.ID))

		// the delivery does not hold on the child's parked prompt: it lands
		// while the queue still waits, and the queued line flushes behind it
		parent.Broadcast(ctl.EventTurnEnd, ctl.TurnEndData{Stop: "end_turn"})
		waitChainState(t, m, ch.ID, ChainDone)
		require.Len(t, childSubmits(child), 1)
		assert.Equal(t, "chained line", childSubmits(child)[0])

		require.Eventually(t, func() bool { return len(submittedLines(child)) == 2 },
			2*time.Second, testPoll)
		assert.Equal(t, []string{"chained line", "queued prompt"}, submittedLines(child))
	})

	t.Run("cancel_releases_a_held_queue", func(t *testing.T) {
		t.Parallel()
		m, parent, child := newChainParkFleet(t)
		// the stub answers the final prompt but withholds its turn end, so the
		// chain parks in final while the child sits quiet on another provider
		parent.OnSubmit(func(p ctl.SubmitParams) {
			parent.Broadcast(ctl.EventTurnStart, nil)
			parent.Broadcast(ctl.EventEntryAppend, ctl.EntryData{Entry: ctl.Entry{
				ID: "01PF1", Type: string(session.TypeMessage), TS: 101,
				Data: mustJSON(session.MessageData{
					Message: llm.Text(llm.RoleUser, p.Line), QueueIDs: []string{p.PendingID}}),
			}})
			parent.Broadcast(ctl.EventEntryAppend, ctl.EntryData{Entry: ctl.Entry{
				ID: "01PA1", ParentID: "01PF1", Type: string(session.TypeMessage), TS: 102,
				Data: mustJSON(session.MessageData{
					Message: llm.Text(llm.RoleAssistant, "final answer")}),
			}})
		})

		ch, err := m.CreateChain(t.Context(), parent.SessionID(), child.SessionID(),
			ChainParams{FinalPrompt: "summarize", ChildPrompt: "continue"})
		require.NoError(t, err)
		waitChainState(t, m, ch.ID, ChainFinal)

		require.NoError(t, m.QueueSubmit(t.Context(), child.SessionID(),
			ctl.SubmitParams{Line: "queued prompt"}))

		// only the live inbound chain holds this flush: the final turn runs on
		// another provider and the child itself sits idle
		require.Never(t, func() bool { return len(submittedLines(child)) > 0 },
			3*chainWindow, chainTickEvery)

		require.NoError(t, m.CancelChain(t.Context(), ch.ID))
		assert.Equal(t, ChainCanceled, chainStateOf(t, m, ch.ID))

		// a terminal link releases the queue at its next quiet point
		require.Eventually(t, func() bool { return len(submittedLines(child)) == 1 },
			2*time.Second, testPoll)
		assert.Equal(t, "queued prompt", submittedLines(child)[0])
	})
}

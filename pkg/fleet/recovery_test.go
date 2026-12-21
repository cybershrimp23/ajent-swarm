package fleet

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fleettest "github.com/jentfoo/ajent-swarm/pkg/fleet/fleettest"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/session"
)

// memRecoveryStore keeps the recovery record and the rebinds it saw.
type memRecoveryStore struct {
	mu      sync.Mutex
	rec     RecoveryRecord
	saved   bool
	rebinds [][2]string
}

func newMemRecoveryStore() *memRecoveryStore { return &memRecoveryStore{} }

func (s *memRecoveryStore) LoadRecovery(_ context.Context) (RecoveryRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec, s.saved, nil
}

func (s *memRecoveryStore) SaveRecovery(_ context.Context, rec RecoveryRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rec, s.saved = rec, true
	return nil
}

func (s *memRecoveryStore) RebindSession(_ context.Context, oldID, newID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rebinds = append(s.rebinds, [2]string{oldID, newID})
	return nil
}

func (s *memRecoveryStore) record() RecoveryRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec
}

// recoveryEnv bundles a launch-capable manager over every store recovery
// touches, started after the test seeded its dead rows.
type recoveryEnv struct {
	m      *Manager
	home   string
	ws     string
	cs     *fakeChildStore
	rs     *memRecoveryStore
	chains *memChainStore
	groups *memGroupStore
	parks  *memParkStore
}

// recoverySeed lets a test lay state down before the manager starts.
type recoverySeed struct {
	cs     *fakeChildStore
	rs     *memRecoveryStore
	chains *memChainStore
	groups *memGroupStore
	parks  *memParkStore
	home   string
	ws     string
}

// newRecoveryEnv isolates a home and starts a fast manager wired for
// launching and recovery, after seed ran.
func newRecoveryEnv(t *testing.T, seed func(t *testing.T, s *recoverySeed)) *recoveryEnv {
	t.Helper()
	skipWithoutProcStart(t)
	home := testutil.IsolateDir(t)
	s := &recoverySeed{
		cs: newFakeChildStore(), rs: newMemRecoveryStore(), chains: newMemChainStore(),
		groups: newMemGroupStore(), parks: newMemParkStore(), home: home,
	}
	s.ws = filepath.Join(home, "workspace")
	require.NoError(t, os.MkdirAll(s.ws, 0o700))
	if seed != nil {
		seed(t, s)
	}
	m := New(Options{
		Log:            testLogger(),
		Discover:       discoverAt(home),
		SavedSessions:  savedAt(home),
		PollInterval:   testPoll,
		BackoffBase:    testBackoff,
		BackoffMax:     testBackoffHi,
		ParkIdleWindow: chainWindow,
		ChainPoll:      chainTickEvery,
		ChainStore:     s.chains,
		GroupStore:     s.groups,
		ParkStore:      s.parks,
		ChildStore:     s.cs,
		RecoveryStore:  s.rs,
		AjentBin:       writeStubBin(t, home),
		ChildrenDir:    filepath.Join(home, "children"),
		LaunchWait:     5 * time.Second,
		AwaitPoll:      5 * time.Millisecond,
		ExitGrace:      40 * time.Millisecond,
		TermGrace:      40 * time.Millisecond,
	})
	m.Start(t.Context())
	t.Cleanup(m.Stop)
	return &recoveryEnv{m: m, home: home, ws: s.ws, cs: s.cs, rs: s.rs,
		chains: s.chains, groups: s.groups, parks: s.parks}
}

// lostRow writes one dead swarm child row for a session with its launch facts.
func (s *recoverySeed) lostRow(t *testing.T, sid, model, prefix string) {
	t.Helper()
	_, err := s.cs.CreateChild(t.Context(), ChildRecord{
		PID: deadPID(t), SessionID: sid, Workspace: s.ws, Argv: "--serve",
		StartedAt: time.Now().Add(-time.Hour), LaunchMode: string(LaunchNew),
		Model: model, CommandPrefix: prefix,
	})
	require.NoError(t, err)
}

// childRowOf reads one child row by session id.
func childRowOf(t *testing.T, cs *fakeChildStore, sid string) ChildRecord {
	t.Helper()
	for _, rec := range cs.rows {
		if rec.SessionID == sid {
			return rec
		}
	}
	t.Fatalf("no child row for %s", sid)
	return ChildRecord{}
}

// entryOf reads one recovery entry by session id.
func entryOf(t *testing.T, m *Manager, sid string) RecoveryEntry {
	t.Helper()
	for _, e := range m.Recovery().Entries {
		if e.SessionID == sid {
			return e
		}
	}
	t.Fatalf("no recovery entry for %s", sid)
	return RecoveryEntry{}
}

// waitStatus blocks until one entry reaches a status.
func waitStatus(t *testing.T, m *Manager, sid, status string) RecoveryEntry {
	t.Helper()
	var entry RecoveryEntry
	require.Eventually(t, func() bool {
		entry = entryOf(t, m, sid)
		return entry.Status == status
	}, 15*time.Second, testPoll)
	return entry
}

// waitState blocks until the record reaches a lifecycle state.
func waitState(t *testing.T, m *Manager, state string) {
	t.Helper()
	require.Eventually(t, func() bool { return m.Recovery().State == state }, 5*time.Second, testPoll)
}

// runHeld reports whether one registered run carries no pump.
func runHeld(t *testing.T, m *Manager, id string) bool {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	run, ok := m.chains[id]
	require.True(t, ok)
	return run.held
}

// serveLaunched binds a stub at the socket a launched stub child registered,
// so the fleet attaches to the new process, and answers the stub.
func serveLaunched(t *testing.T, env *recoveryEnv, sid, transcript string,
	entries ...session.Entry,
) *fleettest.Stub {
	t.Helper()
	require.Eventually(t, func() bool {
		_, err := os.Stat(stubRecordPath(env.home, sid))
		return err == nil
	}, 5*time.Second, testPoll)
	body, err := os.ReadFile(stubRecordPath(env.home, sid))
	require.NoError(t, err)
	var rec struct {
		PID int `json:"pid"`
	}
	require.NoError(t, json.Unmarshal(body, &rec))
	require.Positive(t, rec.PID)

	f := fleettest.New(t, env.home, fleettest.Options{
		SessionID: sid, Token: "stubtok", PID: rec.PID, Transcript: transcript,
		Entries: entries, // seeded before the listener: the attach backfill must see them
	})
	// no SetSnapshot here: it would replace the seeded head, and the defaults
	// already name this session
	waitForState(t, env.m, sid, ChildOnline)
	return f
}

// armLaunch points the stub child at a socket a test binds after the launch.
func armLaunch(t *testing.T, env *recoveryEnv, sid string) string {
	t.Helper()
	sock := filepath.Join(env.home, "control", sid, "stubtok.sock")
	stubChildEnv(t, env.home, "serve", sid, sock)
	return sock
}

func TestDetectRecovery(t *testing.T) {
	t.Parallel()
	t.Run("dead_rows_open_pending_record", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, "01LOSTRESUMABLE001", "anthropic/claude-x", "uv run")
			s.lostRow(t, "01LOSTEMPTY0000002", "", "")
			writeSavedSession(t, s.home, "01LOSTRESUMABLE001",
				prompt(t, "01U1", "", "question"), assistantEntry(t, "01A1", "01U1", "answer"))
		})

		reply := env.m.Recovery()
		assert.Equal(t, RecoveryStatePending, reply.State)
		assert.Equal(t, RecoveryStatePending, env.m.RecoveryState())
		require.Len(t, reply.Entries, 2)
		resumable := entryOf(t, env.m, "01LOSTRESUMABLE001")
		assert.Equal(t, RecoveryStatusLost, resumable.Status)
		assert.True(t, resumable.Resumable)
		assert.False(t, resumable.Blocked)
		assert.Equal(t, "anthropic/claude-x", resumable.Model)
		assert.Equal(t, "uv run", resumable.CommandPrefix)
		assert.Equal(t, env.ws, resumable.Workspace)
		assert.Equal(t, SpawnedBySwarm, resumable.Origin)
		assert.False(t, entryOf(t, env.m, "01LOSTEMPTY0000002").Resumable)

		// the exit marks persisted after the record named the loss
		rec := childRowOf(t, env.cs, "01LOSTRESUMABLE001")
		assert.Equal(t, "not running when the service started", rec.ExitNote)
		stored := env.rs.record()
		assert.Equal(t, RecoveryStatePending, stored.State)
		assert.Contains(t, stored.Payload, "01LOSTRESUMABLE001")

		// nothing lost reads empty
		assert.True(t, env.m.lostSession("01LOSTRESUMABLE001"))
		assert.False(t, env.m.lostSession("01UNKNOWN000000000"))
	})

	t.Run("excludes_one_shots_unserved_and_live", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, "01LOST0000000000001", "", "")
			// a row that never served
			_, err := s.cs.CreateChild(t.Context(), ChildRecord{
				PID: deadPID(t), Workspace: s.ws, StartedAt: time.Now().Add(-time.Hour),
			})
			require.NoError(t, err)
			// a one-shot the cli prompted, never resumed
			_, err = s.cs.CreateChild(t.Context(), ChildRecord{
				PID: deadPID(t), SessionID: "01ONESHOT00000000001", Workspace: s.ws,
				StartedAt: time.Now().Add(-time.Hour), Origin: SpawnedByExternal, Oneshot: true,
			})
			require.NoError(t, err)
			// a session someone resumed by hand while the service was down
			s.lostRow(t, "01LIVEBYHAND0000001", "", "")
			live := fleettest.New(t, s.home, fleettest.Options{SessionID: "01LIVEBYHAND0000001"})
			live.SetSnapshot(ctl.State{Session: ctl.Session{ID: live.SessionID()}})
			live.WriteRegistry(t, os.Getpid(), time.Now())
		})

		reply := env.m.Recovery()
		require.Len(t, reply.Entries, 1)
		assert.Equal(t, "01LOST0000000000001", reply.Entries[0].SessionID)
		assert.Equal(t, RecoveryStatePending, reply.State)
	})

	t.Run("newest_row_per_session", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			_, err := s.cs.CreateChild(t.Context(), ChildRecord{
				PID: deadPID(t), SessionID: "01TWICERESUMED0001", Workspace: "/old/ws",
				StartedAt: time.Now().Add(-2 * time.Hour), Model: "old/model",
			})
			require.NoError(t, err)
			s.lostRow(t, "01TWICERESUMED0001", "new/model", "")
		})

		reply := env.m.Recovery()
		require.Len(t, reply.Entries, 1)
		assert.Equal(t, "new/model", reply.Entries[0].Model)
		assert.Equal(t, env.ws, reply.Entries[0].Workspace)
	})

	t.Run("skipped_record_carries_without_new_prompt", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			payload, err := json.Marshal(recoveryPayload{Version: 1, Entries: []recoveryEntry{{
				SessionID: "01SKIPPED0000000001", ChildID: 7, Workspace: s.ws,
				Status: RecoveryStatusSkipped, Detail: "skipped",
			}}})
			require.NoError(t, err)
			require.NoError(t, s.rs.SaveRecovery(t.Context(), RecoveryRecord{
				State: RecoveryStateSkipped, CreatedAt: 10, UpdatedAt: 20, ResolvedAt: 20,
				Payload: string(payload),
			}))
		})

		reply := env.m.Recovery()
		assert.Equal(t, RecoveryStateSkipped, reply.State)
		assert.Empty(t, env.m.RecoveryState()) // the gate stays open
		require.Len(t, reply.Entries, 1)
		assert.Equal(t, RecoveryStatusSkipped, reply.Entries[0].Status)
		assert.True(t, env.m.lostSession("01SKIPPED0000000001")) // chains still wait on it
	})

	t.Run("new_loss_reopens_a_skipped_record", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			payload, err := json.Marshal(recoveryPayload{Version: 1, Entries: []recoveryEntry{{
				SessionID: "01SKIPPED0000000001", ChildID: 7, Workspace: s.ws,
				Status: RecoveryStatusSkipped, Detail: "skipped",
			}}})
			require.NoError(t, err)
			require.NoError(t, s.rs.SaveRecovery(t.Context(), RecoveryRecord{
				State: RecoveryStateSkipped, CreatedAt: 10, UpdatedAt: 20, ResolvedAt: 20,
				Payload: string(payload),
			}))
			s.lostRow(t, "01NEWLOSS00000000001", "", "")
		})

		reply := env.m.Recovery()
		assert.Equal(t, RecoveryStatePending, reply.State)
		require.Len(t, reply.Entries, 2)
		assert.Equal(t, RecoveryStatusSkipped, entryOf(t, env.m, "01SKIPPED0000000001").Status)
		assert.Equal(t, RecoveryStatusLost, entryOf(t, env.m, "01NEWLOSS00000000001").Status)
	})

	t.Run("interrupted_resume_resets_to_pending", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			payload, err := json.Marshal(recoveryPayload{Version: 1, Entries: []recoveryEntry{
				{SessionID: "01STARTING0000000001", ChildID: 7, Workspace: s.ws,
					Status: RecoveryStatusStarting},
				{SessionID: "01FAILED0000000000002", ChildID: 8, Workspace: s.ws,
					Status: RecoveryStatusFailed, Detail: "no model configured"},
			}})
			require.NoError(t, err)
			require.NoError(t, s.rs.SaveRecovery(t.Context(), RecoveryRecord{
				State: RecoveryStateResuming, CreatedAt: 10, UpdatedAt: 20, Payload: string(payload),
			}))
		})

		reply := env.m.Recovery()
		assert.Equal(t, RecoveryStatePending, reply.State)
		assert.Equal(t, RecoveryStatusLost, entryOf(t, env.m, "01STARTING0000000001").Status)
		assert.Equal(t, RecoveryStatusLost, entryOf(t, env.m, "01FAILED0000000000002").Status)
	})

	t.Run("carried_session_live_again_resolves", func(t *testing.T) {
		t.Parallel()
		const sid = "01BACKBYHAND0000001"
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			payload, err := json.Marshal(recoveryPayload{Version: 1, Entries: []recoveryEntry{{
				SessionID: sid, ChildID: 7, Workspace: s.ws, Status: RecoveryStatusLost,
			}}})
			require.NoError(t, err)
			require.NoError(t, s.rs.SaveRecovery(t.Context(), RecoveryRecord{
				State: RecoveryStatePending, CreatedAt: 10, UpdatedAt: 20, Payload: string(payload),
			}))
			live := fleettest.New(t, s.home, fleettest.Options{SessionID: sid})
			live.SetSnapshot(ctl.State{Session: ctl.Session{ID: sid}})
			live.WriteRegistry(t, os.Getpid(), time.Now())
		})

		reply := env.m.Recovery()
		assert.Equal(t, RecoveryStateResumed, reply.State)
		require.Len(t, reply.Entries, 1)
		assert.Equal(t, RecoveryStatusResumed, reply.Entries[0].Status)
		assert.False(t, env.m.lostSession(sid))
		assert.Positive(t, env.m.recoveredSince(sid))
		// the settled record persists nothing unresolved
		assert.NotContains(t, env.rs.record().Payload, sid)
	})

	t.Run("unreadable_payload_starts_over", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			require.NoError(t, s.rs.SaveRecovery(t.Context(), RecoveryRecord{
				State: RecoveryStatePending, CreatedAt: 10, UpdatedAt: 20, Payload: "{not json",
			}))
			s.lostRow(t, "01LOST0000000000001", "", "")
		})

		reply := env.m.Recovery()
		require.Len(t, reply.Entries, 1)
		assert.Equal(t, "01LOST0000000000001", reply.Entries[0].SessionID)
	})
}

func TestRecoveryReply(t *testing.T) {
	t.Parallel()
	env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
		t.Helper()
		s.lostRow(t, "01LOSTPARENT000001", "", "")
		s.lostRow(t, "01LOSTCHILD0000002", "", "")
		require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
			ID: "chn_lost", ParentID: "01LOSTPARENT000001", ChildID: "01LOSTCHILD0000002",
			ChildPrompt: strings.Repeat("c", recoveryPreviewRun+10), State: ChainWaiting,
			CreatedAt: 1, UpdatedAt: 1,
		}))
		require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
			ID: "chn_peer", ParentID: "01LOSTCHILD0000002", ChildID: "01LIVEPEER00000003",
			FinalPrompt: "wrap up", ChildPrompt: "go on", State: ChainWaiting,
			CreatedAt: 2, UpdatedAt: 2,
		}))
		require.NoError(t, s.groups.SaveGroup(t.Context(), Group{
			ID: "grp_lost", Color: 3, CreatedAt: 1, UpdatedAt: 1,
		}))
		require.NoError(t, s.groups.AssignSessions(t.Context(), "grp_lost",
			[]string{"01LOSTPARENT000001", "01LIVEPEER00000003"}))
		_, err := s.parks.SavePark(t.Context(), ParkedPrompt{
			SessionID: "01LOSTPARENT000001", Line: "next please", QueuedAt: time.Now(),
		})
		require.NoError(t, err)
		writeSavedSession(t, s.home, "01LOSTPARENT000001", prompt(t, "01U1", "", "question"))
	})
	chainStubWorkspace(t, env.m, env.home, "01LIVEPEER00000003", env.ws)

	reply := env.m.Recovery()
	require.Len(t, reply.Entries, 2)
	parent := entryOf(t, env.m, "01LOSTPARENT000001")
	child := entryOf(t, env.m, "01LOSTCHILD0000002")
	assert.Equal(t, "01LOSTCHILD0000002", parent.DeliveringTo)
	assert.Equal(t, "chn_lost", parent.DeliveringID)
	assert.Equal(t, "01LOSTPARENT000001", child.ChainedOn)
	assert.Equal(t, "chn_lost", child.ChainedOnID)
	assert.Equal(t, "01LIVEPEER00000003", child.DeliveringTo)
	assert.Equal(t, "grp_lost", parent.GroupID)
	assert.Equal(t, 3, parent.GroupColor)
	assert.Equal(t, 1, parent.Parked)
	assert.Equal(t, "next please", parent.ParkedPrompt)

	require.Len(t, reply.Chains, 2)
	lost := reply.Chains[0]
	assert.Equal(t, "chn_lost", lost.ID)
	assert.Len(t, []rune(lost.ChildPrompt), recoveryPreviewRun+1) // clipped with an ellipsis
	assert.True(t, parent.Resumable)

	require.Len(t, reply.Peers, 1)
	assert.Equal(t, "01LIVEPEER00000003", reply.Peers[0].SessionID)
	assert.Equal(t, "live", reply.Peers[0].State)
	assert.Equal(t, env.ws, reply.Peers[0].Workspace)

	// a group with a lost member survives the prune once adoption settled
	env.m.groupsAdopted.Store(true)
	env.m.mu.Lock()
	env.m.pruneGroupsLocked()
	env.m.mu.Unlock()
	_, ok := env.m.Group("grp_lost")
	assert.True(t, ok)
}

func TestResumeRecoverySelection(t *testing.T) {
	t.Parallel()
	seed := func(t *testing.T, s *recoverySeed) {
		t.Helper()
		s.lostRow(t, "01LOSTPARENT000001", "", "")
		s.lostRow(t, "01LOSTCHILD0000002", "", "")
		require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
			ID: "chn_lost", ParentID: "01LOSTPARENT000001", ChildID: "01LOSTCHILD0000002",
			ChildPrompt: "go", State: ChainWaiting, CreatedAt: 1, UpdatedAt: 1,
		}))
		writeSavedSession(t, s.home, "01LOSTPARENT000001", prompt(t, "01U1", "", "question"))
		writeSavedSession(t, s.home, "01LOSTCHILD0000002", prompt(t, "01U2", "", "question"))
	}

	t.Run("child_without_parent_refuses", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, seed)
		_, err := env.m.ResumeRecovery(t.Context(), []string{"01LOSTCHILD0000002"})
		require.ErrorIs(t, err, ErrRecoverySelection)
		assert.Contains(t, err.Error(), "chained below 01LOSTPARENT000001")
		// the record still awaits a decision
		assert.Equal(t, RecoveryStatePending, env.m.Recovery().State)
	})

	t.Run("unknown_and_empty_refuse", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, seed)
		_, err := env.m.ResumeRecovery(t.Context(), []string{"01NOPE00000000000001"})
		require.ErrorIs(t, err, ErrRecoverySelection)
		_, err = env.m.ResumeRecovery(t.Context(), []string{})
		require.ErrorIs(t, err, ErrRecoverySelection)
		assert.Equal(t, RecoveryStatePending, env.m.Recovery().State)
	})

	t.Run("not_pending_refuses", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, seed)
		reply, err := env.m.SkipRecovery()
		require.NoError(t, err)
		assert.Equal(t, RecoveryStateSkipped, reply.State)
		_, err = env.m.ResumeRecovery(t.Context(), nil)
		require.ErrorIs(t, err, ErrRecoveryNotPending)
		_, err = env.m.SkipRecovery()
		require.ErrorIs(t, err, ErrRecoveryNotPending)
	})

	t.Run("without_record_refuses", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, nil)
		_, err := env.m.ResumeRecovery(t.Context(), nil)
		require.ErrorIs(t, err, ErrRecoveryNotPending)
		assert.Empty(t, env.m.Recovery().State)
		assert.Empty(t, env.m.Recovery().Entries)
	})
}

func TestResumeRecovery(t *testing.T) {
	t.Parallel()
	t.Run("resume_relaunches_and_held_chain_waits_for_a_turn", func(t *testing.T) {
		t.Parallel()
		const parentID = "01LOSTPARENT000001"
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, parentID, "anthropic/claude-x", "")
			writeSavedSession(t, s.home, parentID, prompt(t, "01U1", "", "old question"),
				assistantEntry(t, "01A1", "01U1", "recorded before the crash"))
			require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
				ID: "chn_bare", ParentID: parentID, ChildID: "01LIVECHILD0000002",
				ChildPrompt: "continue", PendingID: "pd1", State: ChainWaiting,
				CreatedAt: 1, UpdatedAt: 1,
			}))
		})
		child := chainStub(t, env.m, env.home, "01LIVECHILD0000002")
		// the chain touched a lost parent, so it restored without a pump
		require.True(t, runHeld(t, env.m, "chn_bare"))
		require.Never(t, func() bool { return len(childSubmits(child)) > 0 }, 200*time.Millisecond, 20*time.Millisecond)

		armLaunch(t, env, parentID)
		reply, err := env.m.ResumeRecovery(t.Context(), nil)
		require.NoError(t, err)
		assert.Equal(t, RecoveryStateResuming, reply.State)

		// the transcript predates the recovery, so it is no review point
		parent := serveLaunched(t, env, parentID, "parent.jsonl",
			prompt(t, "01U1", "", "old question"),
			assistantEntry(t, "01A1", "01U1", "recorded before the crash"))
		assert.Equal(t, RecoveryStatusResumed, waitStatus(t, env.m, parentID, RecoveryStatusResumed).Status)
		require.Eventually(t, func() bool { return !runHeld(t, env.m, "chn_bare") }, 3*time.Second, testPoll)
		// the recorded conversation never releases a recovered parent
		require.Never(t, func() bool { return len(childSubmits(child)) > 0 }, 200*time.Millisecond, 20*time.Millisecond)

		// a fresh turn end after the recovery is the review point
		parent.Broadcast(ctl.EventTurnEnd, ctl.TurnEndData{Stop: "end_turn"})
		require.Eventually(t, func() bool {
			return len(childSubmits(child)) > 0 && strings.HasSuffix(childSubmits(child)[0], "continue")
		}, 3*time.Second, testPoll)
		waitState(t, env.m, RecoveryStateResumed)

		// the launch rode the stored options, the model included
		rec, ok := env.cs.byPID(env.launchedPID(parentID))
		require.True(t, ok)
		assert.Equal(t, string(LaunchResume), rec.LaunchMode)
		assert.Equal(t, parentID, rec.LaunchTarget)
		assert.Equal(t, "anthropic/claude-x", rec.Model)
	})

	t.Run("resumed_final_keeps_its_answer", func(t *testing.T) {
		t.Parallel()
		const parentID = "01LOSTPARENT000001"
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, parentID, "", "")
			writeSavedSession(t, s.home, parentID,
				finalPromptEntry(t, "01F1", "", "chn_final", "wrap up"),
				assistantEntry(t, "01A1", "01F1", "recorded answer"))
			require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
				ID: "chn_final", ParentID: parentID, ChildID: "01LIVECHILD0000002",
				FinalPrompt: "wrap up", ChildPrompt: "continue", PendingID: "pd1",
				State: ChainFinal, Mark: "01F1", FinalAt: 5, CreatedAt: 1, UpdatedAt: 5,
			}))
		})
		child := chainStub(t, env.m, env.home, "01LIVECHILD0000002")
		armLaunch(t, env, parentID)

		_, err := env.m.ResumeRecovery(t.Context(), nil)
		require.NoError(t, err)
		parent := serveLaunched(t, env, parentID, "parent.jsonl",
			finalPromptEntry(t, "01F1", "", "chn_final", "wrap up"),
			assistantEntry(t, "01A1", "01F1", "recorded answer"))

		// the transcript kept the final turn, so the recorded entry binds and the
		// prompt never runs a second time
		require.Eventually(t, func() bool { return !runHeld(t, env.m, "chn_final") }, 3*time.Second, testPoll)
		require.Eventually(t, func() bool {
			return chainStateOf(t, env.m, "chn_final") == ChainDone
		}, 3*time.Second, testPoll)
		assert.Empty(t, parentSubmits(parent))
		lines := childSubmits(child)
		require.Len(t, lines, 1)
		assert.Contains(t, lines[0], "recorded answer")
		run := env.m.ChainList()[0]
		assert.Equal(t, "01F1", run.Mark)
		assert.Equal(t, 0, run.FinalAttempt)
	})

	t.Run("resumed_final_without_an_answer_runs_again", func(t *testing.T) {
		t.Parallel()
		const parentID = "01LOSTPARENT000001"
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, parentID, "", "")
			// the crash cut the final turn before any answer committed
			writeSavedSession(t, s.home, parentID, finalPromptEntry(t, "01F1", "", "chn_final", "wrap up"))
			require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
				ID: "chn_final", ParentID: parentID, ChildID: "01LIVECHILD0000002",
				FinalPrompt: "wrap up", ChildPrompt: "continue", PendingID: "pd1",
				State: ChainFinal, Mark: "01F1", FinalAt: 5, CreatedAt: 1, UpdatedAt: 5,
			}))
		})
		chainStub(t, env.m, env.home, "01LIVECHILD0000002")
		armLaunch(t, env, parentID)

		_, err := env.m.ResumeRecovery(t.Context(), nil)
		require.NoError(t, err)
		parent := serveLaunched(t, env, parentID, "parent.jsonl",
			finalPromptEntry(t, "01F1", "", "chn_final", "wrap up"))

		// the recorded turn earned no answer, so the prompt runs again under its
		// own attempt id and the old entry never binds the new turn
		require.Eventually(t, func() bool {
			return slices.Contains(parentSubmits(parent), "wrap up")
		}, 3*time.Second, testPoll)
		run := env.m.ChainList()[0]
		assert.GreaterOrEqual(t, run.FinalAttempt, 2)
		assert.NotEqual(t, "01F1", run.Mark)
	})

	t.Run("resumed_final_failed_turn_waits", func(t *testing.T) {
		t.Parallel()
		const parentID = "01LOSTPARENT000001"
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, parentID, "", "")
			// the final turn failed before the crash: its partial reply stopped
			// with an error, nothing clean ever answered the prompt
			writeSavedSession(t, s.home, parentID,
				finalPromptEntry(t, "01F1", "", "chn_final", "wrap up"),
				failedEntry(t, "01A1", "01F1", "half an answer"))
			require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
				ID: "chn_final", ParentID: parentID, ChildID: "01LIVECHILD0000002",
				FinalPrompt: "wrap up", ChildPrompt: "continue", PendingID: "pd1",
				State: ChainFinal, Mark: "01F1", FinalAt: 5, CreatedAt: 1, UpdatedAt: 5,
			}))
		})
		child := chainStub(t, env.m, env.home, "01LIVECHILD0000002")
		armLaunch(t, env, parentID)

		_, err := env.m.ResumeRecovery(t.Context(), nil)
		require.NoError(t, err)
		parent := serveLaunched(t, env, parentID, "parent.jsonl",
			finalPromptEntry(t, "01F1", "", "chn_final", "wrap up"),
			failedEntry(t, "01A1", "01F1", "half an answer"))
		assert.Equal(t, RecoveryStatusResumed, waitStatus(t, env.m, parentID, RecoveryStatusResumed).Status)
		require.Eventually(t, func() bool { return !runHeld(t, env.m, "chn_final") }, 3*time.Second, testPoll)

		// the recorded failure is no answer and no reason to re-run: the human
		// owes a clean turn before anything lands
		require.Never(t, func() bool {
			return len(parentSubmits(parent)) > 0 || len(childSubmits(child)) > 0
		}, 5*chainWindow, chainTickEvery)
		assert.Equal(t, ChainFinal, chainStateOf(t, env.m, "chn_final"))

		humanTurn(parent, "01U2", "01A1", "finish it", "01A2", "whole answer")
		require.Eventually(t, func() bool {
			return chainStateOf(t, env.m, "chn_final") == ChainDone
		}, 3*time.Second, testPoll)
		lines := childSubmits(child)
		require.Len(t, lines, 1)
		assert.Contains(t, lines[0], "whole answer")
		assert.NotContains(t, lines[0], "half an answer")
	})

	t.Run("recreated_final_runs_its_prompt_again", func(t *testing.T) {
		t.Parallel()
		const oldID = "01LOSTPARENT000001"
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, oldID, "", "")
			writeSavedSession(t, s.home, oldID, prompt(t, "01U1", "", "question"))
			require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
				ID: "chn_final", ParentID: oldID, ChildID: "01LIVECHILD0000002",
				FinalPrompt: "wrap up", ChildPrompt: "continue", PendingID: "pd1",
				State: ChainFinal, Mark: "01F1", FinalAt: 5, CreatedAt: 1, UpdatedAt: 5,
			}))
		})
		chainStub(t, env.m, env.home, "01LIVECHILD0000002")
		// ajent dropped the transcript between detection and resume
		require.NoError(t, os.RemoveAll(filepath.Join(env.home, "sessions")))
		armLaunch(t, env, "01RECREATED00000001")

		_, err := env.m.ResumeRecovery(t.Context(), nil)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			_, err := os.Stat(stubRecordPath(env.home, "01RECREATED00000001"))
			return err == nil
		}, 5*time.Second, testPoll)
		body, err := os.ReadFile(stubRecordPath(env.home, "01RECREATED00000001"))
		require.NoError(t, err)
		var rec struct {
			PID int `json:"pid"`
		}
		require.NoError(t, json.Unmarshal(body, &rec))
		recreated := fleettest.New(t, env.home, fleettest.Options{
			SessionID: "01RECREATED00000001", Token: "stubtok", PID: rec.PID, Transcript: "new.jsonl",
		})
		recreated.SetSnapshot(ctl.State{Session: ctl.Session{ID: "01RECREATED00000001"}})

		waitStatus(t, env.m, oldID, RecoveryStatusRecreated)
		// the recreated parent lost the recorded answer, its final prompt runs
		// again on the new session
		require.Eventually(t, func() bool {
			return slices.Contains(parentSubmits(recreated), "wrap up")
		}, 3*time.Second, testPoll)
		run := env.chains.rowOf("chn_final")
		assert.Equal(t, "01RECREATED00000001", run.ParentID)
		assert.NotEqual(t, "01F1", run.Mark)
	})

	t.Run("missing_transcript_recreates_and_rebinds", func(t *testing.T) {
		t.Parallel()
		const oldID = "01LOSTPARENT000001"
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			// a no-op prefix the stub binary tolerates, the real one rides the row
			s.lostRow(t, oldID, "openai/gpt-x", "env")
			writeSavedSession(t, s.home, oldID, prompt(t, "01U1", "", "question"))
			require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
				ID: "chn_down", ParentID: oldID, ChildID: "01LIVECHILD0000002",
				FinalPrompt: "wrap up", ChildPrompt: "continue", PendingID: "pd1",
				State: ChainWaiting, CreatedAt: 1, UpdatedAt: 1,
			}))
			require.NoError(t, s.groups.SaveGroup(t.Context(), Group{
				ID: "grp_rebind", Color: 2, CreatedAt: 1, UpdatedAt: 1,
			}))
			require.NoError(t, s.groups.AssignSessions(t.Context(), "grp_rebind", []string{oldID}))
			_, err := s.parks.SavePark(t.Context(), ParkedPrompt{
				SessionID: oldID, Line: "next please", QueuedAt: time.Now(),
			})
			require.NoError(t, err)
		})
		child := chainStub(t, env.m, env.home, "01LIVECHILD0000002")
		// ajent drops the transcript between detection and resume
		require.NoError(t, os.RemoveAll(filepath.Join(env.home, "sessions")))

		armLaunch(t, env, "01RECREATED00000001")
		_, err := env.m.ResumeRecovery(t.Context(), nil)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			_, err := os.Stat(stubRecordPath(env.home, "01RECREATED00000001"))
			return err == nil
		}, 5*time.Second, testPoll)
		// the recreate launch waits for its bind before rebinding, so the
		// stub must exist by then
		body, err := os.ReadFile(stubRecordPath(env.home, "01RECREATED00000001"))
		require.NoError(t, err)
		var rec struct {
			PID int `json:"pid"`
		}
		require.NoError(t, json.Unmarshal(body, &rec))
		recreated := fleettest.New(t, env.home, fleettest.Options{
			SessionID: "01RECREATED00000001", Token: "stubtok", PID: rec.PID, Transcript: "new.jsonl",
		})
		recreated.SetSnapshot(ctl.State{Session: ctl.Session{ID: "01RECREATED00000001"}})

		entry := waitStatus(t, env.m, oldID, RecoveryStatusRecreated)
		assert.Equal(t, "01RECREATED00000001", entry.NewSessionID)
		waitForState(t, env.m, "01RECREATED00000001", ChildOnline)
		waitState(t, env.m, RecoveryStateResumed)

		// every reference moved: the chain, the group, the parks, the record
		// the recreated launch rode the stored options
		launched, ok := env.cs.byPID(env.launchedPID("01RECREATED00000001"))
		require.True(t, ok)
		assert.Equal(t, string(LaunchNew), launched.LaunchMode)
		assert.Equal(t, "openai/gpt-x", launched.Model)
		assert.Equal(t, "env", launched.CommandPrefix)
		run := env.chains.rowOf("chn_down")
		assert.Equal(t, "01RECREATED00000001", run.ParentID)
		assert.Equal(t, ChainWaiting, run.State)
		g, ok := env.m.Group("grp_rebind")
		require.True(t, ok)
		assert.Equal(t, []string{"01RECREATED00000001"}, g.Members)
		// the moved parks reached the actor: at its attach, or through the verb
		require.Eventually(t, func() bool {
			env.m.mu.Lock()
			defer env.m.mu.Unlock()
			_, parked := env.m.restoredParks["01RECREATED00000001"]
			return !parked
		}, 3*time.Second, testPoll)
		assert.Len(t, env.rs.rebinds, 1)
		assert.False(t, env.m.lostSession(oldID))

		// the moved park flushes first, then the chain's final prompt runs on
		// the recreated parent, and nothing reaches the child before that
		// turn ends
		require.Eventually(t, func() bool {
			return slices.Contains(parentSubmits(recreated), "next please") &&
				slices.Contains(parentSubmits(recreated), "wrap up")
		}, 3*time.Second, testPoll)
		assert.Equal(t, ChainFinal, chainStateOf(t, env.m, "chn_down"))
		require.Never(t, func() bool { return len(childSubmits(child)) > 0 }, 200*time.Millisecond, 20*time.Millisecond)
	})

	t.Run("resolved_parent_no_longer_constrains", func(t *testing.T) {
		t.Parallel()
		const parentID = "01LOSTPARENT000001"
		const childID = "01LOSTCHILD0000002"
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, parentID, "", "")
			s.lostRow(t, childID, "", "")
			writeSavedSession(t, s.home, parentID, prompt(t, "01U1", "", "question"))
			writeSavedSession(t, s.home, childID, prompt(t, "01U2", "", "question"))
			require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
				ID: "chn_lost", ParentID: parentID, ChildID: childID,
				ChildPrompt: "go", State: ChainWaiting, CreatedAt: 1, UpdatedAt: 1,
			}))
		})

		// the parent comes back by hand while the record is still pending
		armLaunch(t, env, parentID)
		_, err := env.m.Launch(t.Context(), LaunchRequest{
			Workspace: env.ws, Mode: LaunchResume, Target: parentID,
		})
		require.NoError(t, err)
		serveLaunched(t, env, parentID, "parent.jsonl", prompt(t, "01U1", "", "question"))
		waitStatus(t, env.m, parentID, RecoveryStatusResumed)

		armLaunch(t, env, childID)
		_, err = env.m.ResumeRecovery(t.Context(), []string{childID})
		require.NoError(t, err)
	})

	t.Run("child_with_two_lost_parents_needs_both", func(t *testing.T) {
		t.Parallel()
		const childID = "01LOSTCHILD0000002"
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, "01LOSTPARENT000001", "", "")
			s.lostRow(t, "01LOSTPARENT0000003", "", "")
			s.lostRow(t, childID, "", "")
			for _, parent := range []string{"01LOSTPARENT000001", "01LOSTPARENT0000003"} {
				require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
					ID: "chn_" + parent, ParentID: parent, ChildID: childID,
					ChildPrompt: "go", State: ChainWaiting, CreatedAt: 1, UpdatedAt: 1,
				}))
			}
		})

		_, err := env.m.ResumeRecovery(t.Context(), []string{childID})
		require.ErrorIs(t, err, ErrRecoverySelection)
		// whichever parent the walk reaches first, the other one still owes
		_, err = env.m.ResumeRecovery(t.Context(), []string{childID, "01LOSTPARENT000001"})
		require.ErrorIs(t, err, ErrRecoverySelection)
		assert.Equal(t, RecoveryStatePending, env.m.Recovery().State)
	})

	t.Run("launch_refusal_fails_the_entry", func(t *testing.T) {
		t.Parallel()
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, "01LOST0000000000001", "", "")
			writeSavedSession(t, s.home, "01LOST0000000000001", prompt(t, "01U1", "", "question"))
			// the recorded workspace no longer exists
			require.NoError(t, os.RemoveAll(s.ws))
		})
		_, err := env.m.ResumeRecovery(t.Context(), nil)
		require.NoError(t, err)
		entry := waitStatus(t, env.m, "01LOST0000000000001", RecoveryStatusFailed)
		assert.Contains(t, entry.Detail, "workspace")
		waitState(t, env.m, RecoveryStateResumed)
		assert.True(t, env.m.lostSession("01LOST0000000000001"))
	})

	t.Run("unselected_sessions_stay_skipped_and_chains_wait", func(t *testing.T) {
		t.Parallel()
		const keptID = "01LOSTKEPT0000000001"
		const skippedID = "01LOSTSKIPPED0000002"
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, keptID, "", "")
			s.lostRow(t, skippedID, "", "")
			writeSavedSession(t, s.home, keptID, prompt(t, "01U1", "", "question"))
			writeSavedSession(t, s.home, skippedID, prompt(t, "01U2", "", "question"))
			require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
				ID: "chn_kept", ParentID: keptID, ChildID: skippedID,
				ChildPrompt: "go", State: ChainWaiting, CreatedAt: 1, UpdatedAt: 1,
			}))
		})
		armLaunch(t, env, keptID)
		_, err := env.m.ResumeRecovery(t.Context(), []string{keptID})
		require.NoError(t, err)
		kept := serveLaunched(t, env, keptID, "kept.jsonl", prompt(t, "01U1", "", "question"))

		waitStatus(t, env.m, keptID, RecoveryStatusResumed)
		assert.Equal(t, RecoveryStatusSkipped, entryOf(t, env.m, skippedID).Status)
		waitState(t, env.m, RecoveryStateResumed)
		// the chain still owes its child, so it stays held whatever the parent does
		kept.Broadcast(ctl.EventTurnEnd, ctl.TurnEndData{Stop: "end_turn"})
		assert.True(t, runHeld(t, env.m, "chn_kept"))
		assert.Equal(t, ChainWaiting, chainStateOf(t, env.m, "chn_kept"))
		assert.Empty(t, env.m.RecoveryState()) // the gate opens anyway

		// the skipped child coming back by hand releases the chain
		armLaunch(t, env, skippedID)
		_, err = env.m.Launch(t.Context(), LaunchRequest{
			Workspace: env.ws, Mode: LaunchResume, Target: skippedID,
		})
		require.NoError(t, err)
		skipped := serveLaunched(t, env, skippedID, "skipped.jsonl", prompt(t, "01U2", "", "question"))
		require.Eventually(t, func() bool { return !runHeld(t, env.m, "chn_kept") }, 3*time.Second, testPoll)
		assert.Equal(t, RecoveryStatusResumed, entryOf(t, env.m, skippedID).Status)
		// the parent's review point already passed, the line lands on the child
		require.Eventually(t, func() bool { return len(childSubmits(skipped)) > 0 }, 3*time.Second, testPoll)
	})
}

// launchedPID answers the pid of the row serving one session.
func (env *recoveryEnv) launchedPID(sid string) int {
	env.m.mu.Lock()
	defer env.m.mu.Unlock()
	if cp, ok := env.m.childBySession[sid]; ok {
		return cp.rec.PID
	}
	return 0
}

// parentSubmits reads every line one stub received through submit.
func parentSubmits(f *fleettest.Stub) []string { return childSubmits(f) }

func TestHeldChain(t *testing.T) {
	t.Parallel()
	const parentID = "01LOSTPARENT000001"
	newHeld := func(t *testing.T) (*recoveryEnv, *fleettest.Stub) {
		t.Helper()
		env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
			t.Helper()
			s.lostRow(t, parentID, "", "")
			writeSavedSession(t, s.home, parentID, prompt(t, "01U1", "", "question"))
			require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
				ID: "chn_held", ParentID: parentID, ChildID: "01LIVECHILD0000002",
				FinalPrompt: "wrap up", ChildPrompt: "continue", State: ChainWaiting,
				CreatedAt: 1, UpdatedAt: 1,
			}))
		})
		child := chainStub(t, env.m, env.home, "01LIVECHILD0000002")
		require.True(t, runHeld(t, env.m, "chn_held"))
		return env, child
	}

	t.Run("edit_lands_in_place", func(t *testing.T) {
		t.Parallel()
		env, _ := newHeld(t)
		ch, err := env.m.UpdateChain(t.Context(), "chn_held", ChainParams{
			FinalPrompt: "wrap up", ChildPrompt: "edited",
		})
		require.NoError(t, err)
		assert.Equal(t, "edited", ch.ChildPrompt)
		assert.Equal(t, "edited", env.chains.rowOf("chn_held").ChildPrompt)
		assert.True(t, runHeld(t, env.m, "chn_held"))
		// a held run may gain or drop its final prompt, the pump waits for the
		// parent either way
		ch, err = env.m.UpdateChain(t.Context(), "chn_held", ChainParams{
			ChildPrompt: "x", FinalPrompt: "new final",
		})
		require.NoError(t, err)
		assert.Equal(t, "new final", ch.FinalPrompt)
		assert.Equal(t, ChainWaiting, ch.State)
	})

	t.Run("cancel_lands_without_a_pump", func(t *testing.T) {
		t.Parallel()
		env, _ := newHeld(t)
		require.NoError(t, env.m.CancelChain(t.Context(), "chn_held"))
		assert.Equal(t, ChainCanceled, chainStateOf(t, env.m, "chn_held"))
		require.NoError(t, env.m.CancelChain(t.Context(), "chn_held")) // terminal answers clean
	})

	t.Run("stop_live_child_parks_nothing_held", func(t *testing.T) {
		t.Parallel()
		env, child := newHeld(t)
		exitOnSubmit(child)
		require.NoError(t, env.m.StopSession(t.Context(), "01LIVECHILD0000002"))
		// the held chain touched the stopped child, its teardown lands by choice
		assert.Equal(t, ChainCanceled, chainStateOf(t, env.m, "chn_held"))
	})

	t.Run("stop_lost_parent_ends_its_links", func(t *testing.T) {
		t.Parallel()
		env, _ := newHeld(t)
		// an ended session stops quietly, and the stop lands the chains that
		// touch it the way any confirmed stop does: work behind it is stranded
		require.NoError(t, env.m.StopSession(t.Context(), parentID))
		assert.Equal(t, ChainFailed, chainStateOf(t, env.m, "chn_held"))
		assert.False(t, runHeld(t, env.m, "chn_held"))
	})
}

// TestRecoveryPendingStops pins that a delivered stop owed by a lost parent is
// dropped rather than fired on a session the operator brings back.
func TestRecoveryPendingStops(t *testing.T) {
	t.Parallel()
	env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
		t.Helper()
		s.lostRow(t, "01LOSTPARENT000001", "", "")
		writeSavedSession(t, s.home, "01LOSTPARENT000001", prompt(t, "01U1", "", "question"))
		require.NoError(t, s.chains.SaveChain(t.Context(), Chain{
			ID: "chn_done", ParentID: "01LOSTPARENT000001", ChildID: "01LIVECHILD0000002",
			ChildPrompt: "go", State: ChainDone, StopParent: true, CreatedAt: 1, UpdatedAt: 1,
		}))
	})
	chainStub(t, env.m, env.home, "01LIVECHILD0000002")
	env.m.mu.Lock()
	_, armed := env.m.pendingStops["01LOSTPARENT000001"]
	env.m.mu.Unlock()
	assert.False(t, armed)
}

// TestRecoverySettle pins that a resume stays resuming while a launch is still
// starting, so the gate opens only once every outcome is known.
func TestRecoverySettle(t *testing.T) {
	t.Parallel()
	const sid = "01LOST0000000000001"
	env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
		t.Helper()
		s.lostRow(t, sid, "", "")
	})

	env.m.mu.Lock()
	env.m.recovery.state = RecoveryStateResuming
	env.m.recovery.resuming = false
	env.m.setRecoveryStatusLocked(sid, RecoveryStatusStarting, "replaying its transcript")
	env.m.settleRecoveryLocked()
	assert.Equal(t, RecoveryStateResuming, env.m.recovery.state)
	// the detached finalizer reports the child's death, which closes the record
	env.m.setRecoveryStatusLocked(sid, RecoveryStatusFailed, "exited before serving")
	assert.Equal(t, RecoveryStateResumed, env.m.recovery.state)
	assert.Positive(t, env.m.recovery.resolvedAt)
	env.m.mu.Unlock()
	assert.Empty(t, env.m.RecoveryState())
}

// TestRecoveryNamedRecreate pins that a session launched under a name
// recreates under the same name, so a job or resume targeting the name keeps
// reaching it.
func TestRecoveryNamedRecreate(t *testing.T) {
	t.Parallel()
	const oldID = "01LOSTNAMED00000001"
	env := newRecoveryEnv(t, func(t *testing.T, s *recoverySeed) {
		t.Helper()
		_, err := s.cs.CreateChild(t.Context(), ChildRecord{
			PID: deadPID(t), SessionID: oldID, Workspace: s.ws, Argv: "--serve",
			StartedAt: time.Now().Add(-time.Hour), LaunchMode: string(LaunchSession),
			LaunchTarget: "daily",
		})
		require.NoError(t, err)
	})

	armLaunch(t, env, "01RECREATED00000001")
	_, err := env.m.ResumeRecovery(t.Context(), nil)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := os.Stat(stubRecordPath(env.home, "01RECREATED00000001"))
		return err == nil
	}, 5*time.Second, testPoll)
	// the recreate binds the row only after discovery sees the stub's record,
	// so the launch facts are read once the entry settles
	entry := waitStatus(t, env.m, oldID, RecoveryStatusRecreated)

	launched, ok := env.cs.byPID(env.launchedPID("01RECREATED00000001"))
	require.True(t, ok)
	assert.Equal(t, string(LaunchSession), launched.LaunchMode)
	assert.Equal(t, "daily", launched.LaunchTarget)
	assert.Contains(t, launched.Argv, "--session daily")
	assert.Equal(t, "01RECREATED00000001", entry.NewSessionID)
	assert.Len(t, env.rs.rebinds, 1)
}

// TestRecoveryIntegration resumes a real ajent session across a simulated
// machine death: the first fleet launches it, the child is killed with the
// fleet stopped, and the second fleet detects the loss, resumes it under its
// own session id with the stored launch options and settles.
func TestRecoveryIntegration(t *testing.T) {
	// not parallel: the real child resolves AJENT_HOME itself
	bin := os.Getenv(integrationBin)
	if bin == "" {
		t.Skipf("set %s to a built ajent binary to run the recovery integration test", integrationBin)
	}
	// not parallel: the real child resolves AJENT_HOME itself, so the env
	// must stay pinned to this test's home
	home := testutil.IsolateHome(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, "models.json"), []byte(integrationModels), 0o600))
	ws := filepath.Join(home, "workspace")
	require.NoError(t, os.MkdirAll(ws, 0o700))
	cs := newFakeChildStore()
	rs := newMemRecoveryStore()
	newFleet := func(t *testing.T) *Manager {
		t.Helper()
		m := New(Options{
			Log:           testLogger(),
			Discover:      discoverAt(home),
			SavedSessions: savedAt(home),
			PollInterval:  testPoll,
			BackoffBase:   testBackoff,
			BackoffMax:    testBackoffHi,
			AjentBin:      bin,
			ChildrenDir:   filepath.Join(home, "children"),
			ChildStore:    cs,
			RecoveryStore: rs,
			LaunchWait:    15 * time.Second,
			AwaitPoll:     testPoll,
			ExitGrace:     2 * time.Second,
			TermGrace:     time.Second,
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)
		return m
	}

	first := newFleet(t)
	res, err := first.Launch(t.Context(), LaunchRequest{
		Workspace: ws, Mode: LaunchSession, Target: "recovery-it", Model: "testprov/test-model",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = signalGroup(res.PID, syscall.SIGTERM) })
	require.Eventually(t, func() bool {
		st, ok := rowFor(first.Sessions(), res.SessionID)
		return ok && st.State == ChildOnline
	}, 15*time.Second, testPoll)

	// the service stops, the child outlives it, then the machine dies
	first.Stop()
	require.False(t, pidGone(res.PID))
	first.mu.Lock()
	cp := first.children[res.PID]
	first.mu.Unlock()
	require.NotNil(t, cp)
	require.NoError(t, signalGroup(res.PID, syscall.SIGKILL))
	require.Eventually(t, func() bool { return pidGone(res.PID) }, 10*time.Second, testPoll)
	// this process still reaps the kill, a real crash leaves the row unreeaped
	require.Eventually(t, func() bool { return reaped(cp) }, 10*time.Second, testPoll)
	row := childRowOf(t, cs, res.SessionID)
	row.ExitedAt, row.ExitCode, row.ExitNote, row.LogTail = time.Time{}, nil, "", ""
	require.NoError(t, cs.UpdateChild(t.Context(), row))

	second := newFleet(t)
	reply := second.Recovery()
	require.Equal(t, RecoveryStatePending, reply.State)
	require.Len(t, reply.Entries, 1)
	entry := reply.Entries[0]
	assert.Equal(t, res.SessionID, entry.SessionID)
	assert.True(t, entry.Resumable)
	assert.Equal(t, "testprov/test-model", entry.Model)
	assert.Equal(t, string(LaunchSession), entry.LaunchMode)

	_, err = second.ResumeRecovery(t.Context(), nil)
	require.NoError(t, err)
	entry = waitStatus(t, second, res.SessionID, RecoveryStatusResumed)
	assert.Empty(t, entry.NewSessionID)
	waitState(t, second, RecoveryStateResumed)
	assert.Empty(t, second.RecoveryState()) // the gate opens
	// the killed writer's record lists as a twin until ajent's staleness grace
	// passes, so any online row holding swarm's seat proves the resume
	require.Eventually(t, func() bool {
		for _, st := range second.Sessions() {
			if st.SessionID == res.SessionID && st.State == ChildOnline && st.SeatOurs {
				return true
			}
		}
		return false
	}, 15*time.Second, testPoll)
	// the relaunched row sits beside the lost one, same session, resume mode
	var launched ChildRecord
	for _, row := range cs.rows {
		if row.SessionID == res.SessionID && row.LaunchMode == string(LaunchResume) {
			launched = row
		}
	}
	require.NotZero(t, launched.ID)
	assert.NotEqual(t, res.PID, launched.PID)
	assert.Equal(t, res.SessionID, launched.LaunchTarget)
	assert.Equal(t, "testprov/test-model", launched.Model)
	t.Cleanup(func() { _ = signalGroup(launched.PID, syscall.SIGTERM) })
}

func TestRecoveryWithoutStore(t *testing.T) {
	t.Parallel()
	// a manager without a recovery store keeps today's behavior: dead
	// endpoints fail their chains after the grace
	home := testutil.IsolateDir(t)
	store := newMemChainStore()
	parent := chainPersistStub(t, home, "01PARENTSESSION00000A", "parent.jsonl",
		prompt(t, "01U1", "", "first question"))
	child := chainPersistStub(t, home, "01CHILDSESSION00000B", "child.jsonl")

	m := startChainFleetAt(t, chainFleetConfig{store: store, grace: 250 * time.Millisecond}, home)
	waitForState(t, m, parent.SessionID(), ChildOnline)
	waitForState(t, m, child.SessionID(), ChildOnline)
	ch, err := m.CreateChain(t.Context(), parent.SessionID(), child.SessionID(),
		ChainParams{ChildPrompt: "continue", FinalPrompt: "wrap up", PendingID: "pd1"})
	require.NoError(t, err)
	parent.RemoveRegistry()
	waitChainState(t, m, ch.ID, ChainFailed)
	assert.Empty(t, m.RecoveryState())
	assert.Empty(t, m.Recovery().Entries)
}

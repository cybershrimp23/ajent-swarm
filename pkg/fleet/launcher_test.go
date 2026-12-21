//go:build unix

package fleet

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-analyze/bulk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fleettest "github.com/jentfoo/ajent-swarm/pkg/fleet/fleettest"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
	"github.com/jentfoo/ajent/pkg/client"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/session"
)

// fakeChildStore keeps child rows in memory, mirroring the SQLite store's
// contract for launcher tests.
type fakeChildStore struct {
	mu   sync.Mutex
	next int64
	rows map[int64]ChildRecord
}

func newFakeChildStore() *fakeChildStore {
	return &fakeChildStore{rows: make(map[int64]ChildRecord)}
}

func (f *fakeChildStore) CreateChild(_ context.Context, rec ChildRecord) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	rec.ID = f.next
	if rec.Origin == "" {
		rec.Origin = SpawnedBySwarm
	}
	f.rows[f.next] = rec
	return f.next, nil
}

// CreateChildIfAbsent inserts unless the pid is already recorded, mirroring
// the SQLite store's dedupe for repeated discovery passes.
func (f *fakeChildStore) CreateChildIfAbsent(_ context.Context, rec ChildRecord) (int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, row := range f.rows {
		if row.PID == rec.PID {
			return row.ID, false, nil
		}
	}
	f.next++
	rec.ID = f.next
	if rec.Origin == "" {
		rec.Origin = SpawnedBySwarm
	}
	f.rows[f.next] = rec
	return f.next, true, nil
}

func (f *fakeChildStore) UpdateChild(_ context.Context, rec ChildRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rows[rec.ID]; !ok {
		return fmt.Errorf("no child row %d", rec.ID)
	}
	f.rows[rec.ID] = rec
	return nil
}

// DeleteChild removes one row, mirroring the SQLite store: an unknown id is
// already gone.
func (f *fakeChildStore) DeleteChild(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rows, id)
	return nil
}

func (f *fakeChildStore) Children(_ context.Context) ([]ChildRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := bulk.MapValuesSlice(f.rows)
	// the SQLite store reads newest first, adopt must stay order-agnostic
	slices.SortFunc(out, func(a, b ChildRecord) int { return cmp.Compare(b.ID, a.ID) })
	return out, nil
}

func (f *fakeChildStore) byPID(pid int) (ChildRecord, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rec := range f.rows {
		if rec.PID == pid {
			return rec, true
		}
	}
	return ChildRecord{}, false
}

// launchEnv bundles what launcher tests need: an isolated ajent home, a stub
// ajent binary and a fast manager wired for launching.
type launchEnv struct {
	m    *Manager
	bin  string
	home string
	cs   *fakeChildStore
}

// stubChildScript stands in for the ajent binary. Its behavior follows the
// per-launch config it sources from beside itself, written by stubChildEnv,
// so launches never depend on process environment.
const stubChildScript = `#!/bin/sh
. '%s'
record() {
  mkdir -p "$(dirname "$STUB_RECORD_FILE")"
  printf '{"sessionID":"%%s","socket":"%%s","pid":%%d,"token":"stubtok"}' \
    "$STUB_SESSION" "$STUB_SOCKET" "$$" > "$STUB_RECORD_FILE"
}
if [ "$STUB_CHILD_MODE" = "serve" ]; then
  record
fi
if [ "$STUB_CHILD_MODE" = "late" ]; then
  sleep 0.1
  record
fi
if [ "$STUB_CHILD_MODE" = "exit" ]; then
  echo "ajent: no model configured" >&2
  exit 3
fi
if [ "$STUB_CHILD_MODE" = "termproof" ]; then
  trap '' TERM
  : > "$STUB_ARMED_FILE"
  record
  sleep 300
  exit 0
fi
exec sleep 300
`

// writeStubBin writes the stub binary and points it at a work directory. The
// config path bakes in: each home sources its own, so parallel tests with
// different homes never share launch state.
func writeStubBin(t *testing.T, home string) string {
	t.Helper()
	path := filepath.Join(home, "children-bin", "stub-ajent.sh")
	cfg := filepath.Join(home, "children-bin", "stub-env.sh")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	writeFileAtomic(t, path, []byte(fmt.Sprintf(stubChildScript, cfg)), 0o755)
	// an exec racing this close can read the inode's write count as still held
	// (kernel fput runs via task_work, golang/go#22487): settle before launches
	time.Sleep(50 * time.Millisecond)
	return path
}

// writeFileAtomic writes via a temp name and renames, so an exec racing the
// write never sees a torn file nor the overlayfs copy-up ETXTBSY
// (golang/go#22487).
func writeFileAtomic(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	tmp := path + ".new"
	require.NoError(t, os.WriteFile(tmp, data, perm))
	require.NoError(t, os.Rename(tmp, path))
}

// writeStubEnv records the stub child's launch config beside its binary, the
// file the script sources at exec.
func writeStubEnv(t *testing.T, home string, kv map[string]string) {
	t.Helper()
	var buf strings.Builder
	for _, k := range slices.Sorted(maps.Keys(kv)) {
		buf.WriteString(k + "='" + kv[k] + "'\n")
	}
	path := filepath.Join(home, "children-bin", "stub-env.sh")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	writeFileAtomic(t, path, []byte(buf.String()), 0o600)
}

// stubChildEnv writes the launch config for one stub child: mode plus, when
// sid is set, the registry record to publish. An empty socket names the never-
// serving one, and termproof arms beside the home.
func stubChildEnv(t *testing.T, home, mode, sid, socket string) {
	t.Helper()
	kv := map[string]string{"STUB_CHILD_MODE": mode}
	if mode == "termproof" {
		kv["STUB_ARMED_FILE"] = filepath.Join(home, "armed")
	}
	if sid != "" {
		kv["STUB_SESSION"] = sid
		kv["STUB_RECORD_FILE"] = stubRecordPath(home, sid)
		if socket == "" {
			socket = filepath.Join(home, "control", sid, "missing.sock")
		}
		kv["STUB_SOCKET"] = socket
	}
	writeStubEnv(t, home, kv)
}

// newLaunchEnv isolates AJENT_HOME and starts a fast launch-capable manager.
// killOnExit mirrors the shutdown flag: true makes Stop take children down.
func newLaunchEnv(t *testing.T, killOnExit bool) *launchEnv {
	t.Helper()
	home := testutil.IsolateDir(t)

	env := &launchEnv{bin: writeStubBin(t, home), home: home, cs: newFakeChildStore()}
	env.m = New(Options{
		Log:           testLogger(),
		Discover:      discoverAt(home),
		SavedSessions: savedAt(home),
		PollInterval:  testPoll,
		BackoffBase:   testBackoff,
		BackoffMax:    testBackoffHi,
		AjentBin:      env.bin,
		ChildrenDir:   filepath.Join(home, "children"),
		ChildStore:    env.cs,
		KillOnExit:    killOnExit,
		// generous: CI runners can stall the stub's fork/exec chain
		LaunchWait: 5 * time.Second,
		AwaitPoll:  5 * time.Millisecond, // registry polls stay out of launch timings
		ExitGrace:  40 * time.Millisecond,
		TermGrace:  40 * time.Millisecond,
	})

	env.m.Start(t.Context())
	t.Cleanup(env.m.Stop)
	return env
}

// setStubRecord points the stub's registry write at the record to publish
// when the child starts: a record naming a socket that never serves.
func setStubRecord(t *testing.T, home, sessionID string) {
	t.Helper()
	stubChildEnv(t, home, "serve", sessionID, "")
}

// spawnOrphanRow starts the stub ajent directly and persists its child row,
// the shape a live child whose spawning service died leaves behind. No
// manager owns the process, so whoever stops it records the exit alone.
func spawnOrphanRow(t *testing.T, home, bin string, cs *fakeChildStore, sid, workspace string) *exec.Cmd {
	t.Helper()
	setStubRecord(t, home, sid)
	cmd := exec.CommandContext(t.Context(), bin) // canceled at test end, like the kill below
	cmd.SysProcAttr = procAttrs()                // own process group, like every spawn
	require.NoError(t, cmd.Start())
	go func() { _ = cmd.Wait() }() // reap: a zombie still answers signal 0
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	_, err := cs.CreateChild(t.Context(), ChildRecord{
		PID:       cmd.Process.Pid,
		SessionID: sid,
		Workspace: workspace,
		Argv:      "--serve",
		StartedAt: liveStart(t, cmd.Process.Pid),
	})
	require.NoError(t, err)
	return cmd
}

func launchWorkspace(t *testing.T, home string) string {
	t.Helper()
	ws := filepath.Join(home, "workspace")
	require.NoError(t, os.MkdirAll(ws, 0o700))
	return ws
}

// stubRecordPath names the registry record a serving stub child writes.
func stubRecordPath(home, sid string) string {
	return filepath.Join(home, "control", sid, "stubtok.json")
}

// launchServingChild launches a stub child whose registry record names a
// fleettest control socket bound only after the launch: the stub's hello must
// carry the child's pid for the run's facts to line up, and the fleet redials
// into the socket once it exists. name seeds the session's own ajent name.
func launchServingChild(t *testing.T, env *launchEnv, sid, name string) (*fleettest.Stub, LaunchResult) {
	t.Helper()
	ws := launchWorkspace(t, env.home)
	const token = "stubtok"
	sock := filepath.Join(env.home, "control", sid, token+".sock")

	stubChildEnv(t, env.home, "serve", sid, sock)

	res, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: ws})
	require.NoError(t, err)
	require.Equal(t, sid, res.SessionID)

	stub := fleettest.New(t, env.home, fleettest.Options{
		SessionID: sid, Name: name, Token: token, PID: res.PID,
	})
	require.Eventually(t, func() bool {
		st, ok := rowFor(env.m.Sessions(), sid)
		return ok && st.State == ChildOnline
	}, 3*time.Second, testPoll)
	return stub, res
}

// exitOnSubmit makes the stub end its run the way ajent answers /exit: the
// session exits and the connections close, so the caller's stop falls through
// to signals for the child process itself.
func exitOnSubmit(stub *fleettest.Stub) {
	stub.OnSubmit(func(p ctl.SubmitParams) {
		if p.Line == stopLine {
			stub.Exit("stopped")
		}
	})
}

// childFor returns one launched child's tracked process.
func childFor(env *launchEnv, pid int) *childProc {
	env.m.mu.Lock()
	defer env.m.mu.Unlock()
	return env.m.children[pid]
}

// endChild stops a stub child the way a real ajent exits once its session
// ended, then waits for the fleet to reap it. The process is looked up before
// the stop: an empty run's row drops inside the reap.
func endChild(t *testing.T, cp *childProc) {
	t.Helper()
	require.NotNil(t, cp)
	_ = signalGroup(cp.rec.PID, syscall.SIGTERM)
	require.Eventually(t, func() bool { return reaped(cp) }, 3*time.Second, testPoll)
}

// forgetRegistry retracts the child's registry record, the last thing a real
// ajent removes at exit, so the fleet stops tracking the session.
func forgetRegistry(t *testing.T, home, sid string) {
	t.Helper()
	require.NoError(t, os.Remove(stubRecordPath(home, sid)))
}

// rowFor finds one listing row by session id.
func rowFor(rows []Status, sessionID string) (Status, bool) {
	for _, st := range rows {
		if st.SessionID == sessionID {
			return st, true
		}
	}
	return Status{}, false
}

func TestLauncher(t *testing.T) {
	// the parent stays serial: launch_integration pins AJENT_HOME for the
	// real child, and a parallel parent forbids t.Setenv in its children
	t.Run("child_exits_before_serving", func(t *testing.T) {
		t.Parallel()
		env := newLaunchEnv(t, false)
		stubChildEnv(t, env.home, "exit", "", "")
		ws := launchWorkspace(t, env.home)

		res, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: ws})
		require.ErrorContains(t, err, "exited before serving")
		require.ErrorContains(t, err, "exit status 3")
		require.ErrorContains(t, err, "no model configured") // ajent's own hint from the log
		assert.Empty(t, res.SessionID)

		// the log survived under its pid name, and no session entered the listing
		logs, rerr := os.ReadDir(filepath.Join(env.home, "children"))
		require.NoError(t, rerr)
		require.Len(t, logs, 1)
		assert.Empty(t, env.m.Sessions())
	})

	t.Run("resume_refuses_unrecorded_target", func(t *testing.T) {
		t.Parallel()
		env := newLaunchEnv(t, false)
		ws := launchWorkspace(t, env.home)

		res, err := env.m.Launch(t.Context(), LaunchRequest{
			Workspace: ws, Mode: LaunchResume, Target: "06GMISSING00000000000000",
		})
		require.ErrorIs(t, err, ErrUnknownSaved)
		assert.Empty(t, res.SessionID)

		// refused before any process work: no child log appeared
		_, serr := os.Stat(filepath.Join(env.home, "children"))
		assert.True(t, os.IsNotExist(serr))
	})

	t.Run("resume_recorded_target_serves", func(t *testing.T) {
		t.Parallel()
		env := newLaunchEnv(t, true)
		ws := launchWorkspace(t, env.home)

		store := session.StoreAt(filepath.Join(env.home, "sessions"))
		w, werr := store.Create(ws, session.SessionData{Version: session.Version(), Workspace: ws})
		require.NoError(t, werr)
		target := w.Head() // the root entry id is what --resume takes back
		require.NoError(t, w.Close())

		const sid = "01STUBSERVE0000002"
		setStubRecord(t, env.home, sid)

		res, err := env.m.Launch(t.Context(), LaunchRequest{
			Workspace: ws, Mode: LaunchResume, Target: target,
		})
		require.NoError(t, err)
		assert.Equal(t, sid, res.SessionID)
	})

	t.Run("adopts_record_and_stops", func(t *testing.T) {
		t.Parallel()
		env := newLaunchEnv(t, false)
		const sid = "01STUBSERVE0000001"
		setStubRecord(t, env.home, sid)
		ws := launchWorkspace(t, env.home)

		res, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: ws})
		require.NoError(t, err)
		assert.Equal(t, sid, res.SessionID)
		assert.Equal(t, ws, res.Workspace)
		assert.Positive(t, res.PID)

		// the log moved to a name carrying the session id
		_, err = os.Stat(filepath.Join(env.home, "children", sid+"-"+strconv.Itoa(res.PID)+logSuffix))
		require.NoError(t, err)

		// the fleet attaches it and marks it ours
		require.Eventually(t, func() bool {
			st, ok := rowFor(env.m.Sessions(), sid)
			return ok && st.SpawnedBy == SpawnedBySwarm && st.Argv != "" && st.PID == res.PID
		}, 3*time.Second, testPoll)

		// stopping ends the child and reaps it in the listing
		require.NoError(t, env.m.StopSession(t.Context(), sid))
		require.Eventually(t, func() bool {
			st, ok := rowFor(env.m.Sessions(), sid)
			return ok && st.State == ChildExited && st.ExitCode != nil
		}, 3*time.Second, testPoll)

		rec, ok := env.cs.byPID(res.PID)
		require.True(t, ok)
		assert.Equal(t, sid, rec.SessionID)
		assert.False(t, rec.ExitedAt.IsZero())
		require.NotNil(t, rec.ExitCode)
		assert.Equal(t, -1, *rec.ExitCode) // SIGTERM ended it
	})

	t.Run("children_outlive_and_readopt", func(t *testing.T) {
		t.Parallel()
		env := newLaunchEnv(t, false) // the default: children outlive the manager
		const sid = "01STUBORPHAN00001"
		setStubRecord(t, env.home, sid)
		ws := launchWorkspace(t, env.home)

		res, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: ws})
		require.NoError(t, err)

		env.m.Stop() // the plain shutdown never touches children
		assert.False(t, pidGone(res.PID))

		// a restarted service re-adopts the orphan through the persisted rows
		env2 := &launchEnv{bin: env.bin, home: env.home, cs: env.cs}
		env2.m = New(Options{
			Log:           testLogger(),
			Discover:      discoverAt(env2.home),
			SavedSessions: savedAt(env2.home),
			PollInterval:  testPoll,
			BackoffBase:   testBackoff,
			BackoffMax:    testBackoffHi,
			AjentBin:      env2.bin,
			ChildrenDir:   filepath.Join(env2.home, "children"),
			ChildStore:    env2.cs,
			KillOnExit:    true,
		})
		env2.m.Start(t.Context())
		t.Cleanup(env2.m.Stop)

		require.Eventually(t, func() bool {
			st, ok := rowFor(env2.m.Sessions(), sid)
			return ok && st.SpawnedBy == SpawnedBySwarm && st.PID == res.PID
		}, 3*time.Second, testPoll)

		// the adopted child stops like any other
		require.NoError(t, env2.m.StopSession(t.Context(), sid))
		require.Eventually(t, func() bool { return pidGone(res.PID) }, 3*time.Second, testPoll)
		rec, ok := env.cs.byPID(res.PID)
		require.True(t, ok)
		// either recorder settles the row: the spawning manager's detached
		// reaper still lives in this process, a shape no restart ever produces
		assert.False(t, rec.ExitedAt.IsZero())
	})

	t.Run("readopt_prefers_live_row_for_stop", func(t *testing.T) {
		t.Parallel()
		home := testutil.IsolateDir(t)
		bin := writeStubBin(t, home)
		cs := newFakeChildStore()
		const sid = "01STUBRELIVE00001"
		ws := launchWorkspace(t, home)

		// a previous run of the same session left its exited row behind, the
		// shape every relaunch of a known session produces, and the live run
		// waits as an orphan: its spawner is gone, only the rows remain
		twinPID := deadPID(t)
		_, err := cs.CreateChild(t.Context(), ChildRecord{
			PID:       twinPID,
			SessionID: sid,
			Workspace: ws,
			Argv:      "--serve",
			StartedAt: time.Now().Add(-time.Hour),
			ExitedAt:  time.Now().Add(-30 * time.Minute),
			ExitNote:  "exit status 0",
		})
		require.NoError(t, err)
		cmd := spawnOrphanRow(t, home, bin, cs, sid, ws)

		// a restarted service re-adopts through the persisted rows and must
		// map the session to the live run, never the exited twin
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
			KillOnExit:    true,
			ExitGrace:     40 * time.Millisecond,
			TermGrace:     40 * time.Millisecond,
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)

		require.Eventually(t, func() bool {
			st, ok := rowFor(m.Sessions(), sid)
			return ok && st.SpawnedBy == SpawnedBySwarm && st.PID == cmd.Process.Pid
		}, 3*time.Second, testPoll)

		// the stop must reach the live pid, not answer a stale exited row
		require.NoError(t, m.StopSession(t.Context(), sid))
		require.Eventually(t, func() bool { return pidGone(cmd.Process.Pid) }, 3*time.Second, testPoll)
		rec, ok := cs.byPID(cmd.Process.Pid)
		require.True(t, ok)
		assert.Equal(t, "stopped by swarm", rec.ExitNote)
		// the twin keeps its own exit facts untouched
		twin, ok := cs.byPID(twinPID)
		require.True(t, ok)
		assert.Equal(t, "exit status 0", twin.ExitNote)
	})

	t.Run("external_resume_behind_stale_row_stops", func(t *testing.T) {
		t.Parallel()
		home := testutil.IsolateDir(t)
		ws := launchWorkspace(t, home)
		cs := newFakeChildStore()
		const sid = "01STUTEXTRESUME001"

		// an older swarm run of the session died while the service was down
		_, err := cs.CreateChild(t.Context(), ChildRecord{
			PID: deadPID(t), SessionID: sid, Workspace: ws,
			Argv: "--serve", StartedAt: time.Now().Add(-time.Hour),
		})
		require.NoError(t, err)

		m := New(Options{
			Log: testLogger(), Discover: discoverAt(home), PollInterval: testPoll,
			BackoffBase: testBackoff, BackoffMax: testBackoffHi,
			AjentBin:    writeStubBin(t, home),
			ChildrenDir: filepath.Join(home, "children"), ChildStore: cs,
			ExitGrace: 200 * time.Millisecond, TermGrace: 200 * time.Millisecond,
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)

		// adoption marks the dead run exited and keeps the session lookup
		require.Eventually(t, func() bool {
			st, ok := rowFor(m.Sessions(), sid)
			return ok && st.State == ChildExited
		}, 3*time.Second, testPoll)

		// an external resume of the transcript joins under the same session id,
		// so the listing shows one live row over the stale exited record
		stub := fleettest.New(t, home, fleettest.Options{SessionID: sid})
		stub.WriteRegistry(t, os.Getpid(), time.Now())
		require.Eventually(t, func() bool {
			st, ok := rowFor(m.Sessions(), sid)
			return ok && st.SpawnedBy == SpawnedByExternal && st.State == ChildOnline
		}, 3*time.Second, testPoll)

		// the stop reaches /exit instead of answering the stale row's silence,
		// the resume is not a swarm child, so no signal may fly. The hook fires
		// once the stub answered, and the session ends on the exit event alone:
		// dropping connections here would race the reply already in flight.
		runStop := make(chan struct{})
		stub.OnSubmit(func(p ctl.SubmitParams) {
			if p.Line == stopLine {
				close(runStop)
			}
		})
		errCh := make(chan error, 1)
		go func() { errCh <- m.StopSession(t.Context(), sid) }()

		select {
		case <-runStop:
		case err := <-errCh:
			require.NoError(t, err)
			t.Fatal("stop finished without /exit")
		}
		stub.Broadcast(ctl.EventSessionExit, ctl.SessionExitData{Reason: "stopped"})

		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Fatal("stop did not return")
		}
	})

	t.Run("empty_ended_sessions_removed", func(t *testing.T) {
		t.Parallel()
		t.Run("stopped_fresh_session_dropped", func(t *testing.T) {
			t.Parallel()
			env := newLaunchEnv(t, true) // the shutdown flag takes any stray down
			const sid = "01STUBEMPTY0000001"
			stub, res := launchServingChild(t, env, sid, "")
			cp := childFor(env, res.PID)
			exitOnSubmit(stub)

			require.NoError(t, env.m.StopSession(t.Context(), sid))
			endChild(t, cp)

			// the store row and the manager's maps dropped with the run
			_, ok := env.cs.byPID(res.PID)
			assert.False(t, ok)
			env.m.mu.Lock()
			_, listed := env.m.children[res.PID]
			_, routed := env.m.childBySession[sid]
			env.m.mu.Unlock()
			assert.False(t, listed)
			assert.False(t, routed)

			// the record left discovery, so the listing forgets the session
			forgetRegistry(t, env.home, sid)
			require.Eventually(t, func() bool {
				_, ok := rowFor(env.m.Sessions(), sid)
				return !ok
			}, 3*time.Second, testPoll)
		})

		t.Run("message_entry_keeps_row", func(t *testing.T) {
			t.Parallel()
			env := newLaunchEnv(t, true)
			const sid = "01STUBMSGENV000001"
			stub, res := launchServingChild(t, env, sid, "")
			cp := childFor(env, res.PID)

			// a committed message entry is what ajent retains a transcript for
			stub.Broadcast(ctl.EventEntryAppend, ctl.EntryData{Entry: ctl.Entry{
				ID: "m1", Type: string(session.TypeMessage), TS: time.Now().UnixMilli(),
			}})
			exitOnSubmit(stub)

			require.NoError(t, env.m.StopSession(t.Context(), sid))
			endChild(t, cp)

			rec, ok := env.cs.byPID(res.PID)
			require.True(t, ok)
			assert.False(t, rec.ExitedAt.IsZero())
			require.NotNil(t, rec.ExitCode)

			forgetRegistry(t, env.home, sid)
			require.Eventually(t, func() bool {
				st, ok := rowFor(env.m.Sessions(), sid)
				return ok && st.State == ChildExited
			}, 3*time.Second, testPoll)
		})

		t.Run("named_session_keeps_row", func(t *testing.T) {
			t.Parallel()
			env := newLaunchEnv(t, true)
			const sid = "01STUBNAMED0000001"
			stub, res := launchServingChild(t, env, sid, "daily")
			cp := childFor(env, res.PID)
			exitOnSubmit(stub)

			require.NoError(t, env.m.StopSession(t.Context(), sid))
			endChild(t, cp)

			rec, ok := env.cs.byPID(res.PID)
			require.True(t, ok)
			assert.False(t, rec.ExitedAt.IsZero())

			forgetRegistry(t, env.home, sid)
			require.Eventually(t, func() bool {
				st, ok := rowFor(env.m.Sessions(), sid)
				return ok && st.State == ChildExited
			}, 3*time.Second, testPoll)
		})

		t.Run("resumed_session_keeps_row", func(t *testing.T) {
			t.Parallel()
			env := newLaunchEnv(t, true)
			const sid = "01STUBRESUMED00001"
			stub, res := launchServingChild(t, env, sid, "")
			cp := childFor(env, res.PID)

			// a resumed run backfills committed history: the transcript gains a
			// message entry and a forced resync reads it back in
			stub.WriteTranscript(t, session.Entry{
				ID: "m1", Type: session.TypeMessage, TS: time.Now().UnixMilli(),
				Data: []byte(`{"message":{"role":"user","content":[{"type":"text","text":"hi"}]}}`),
			})
			stub.DropConns()
			// the actor republishes Reconnecting before it redials, so Online
			// beside the second dial proves the resync finished
			require.Eventually(t, func() bool {
				st, ok := rowFor(env.m.Sessions(), sid)
				return ok && st.State == ChildOnline && stub.DialCount() >= 2
			}, 3*time.Second, testPoll)
			exitOnSubmit(stub)

			require.NoError(t, env.m.StopSession(t.Context(), sid))
			endChild(t, cp)

			rec, ok := env.cs.byPID(res.PID)
			require.True(t, ok)
			assert.False(t, rec.ExitedAt.IsZero())

			forgetRegistry(t, env.home, sid)
			require.Eventually(t, func() bool {
				st, ok := rowFor(env.m.Sessions(), sid)
				return ok && st.State == ChildExited
			}, 3*time.Second, testPoll)
		})

		t.Run("relaunch_keeps_older_row", func(t *testing.T) {
			t.Parallel()
			env := newLaunchEnv(t, true)
			const sid = "01STUBRELAUNCH00001"
			ws := launchWorkspace(t, env.home)

			// a previous run of the same session left its exited row behind
			oldPID := deadPID(t)
			old := ChildRecord{
				PID: oldPID, SessionID: sid, Workspace: ws, Argv: "--serve",
				StartedAt: time.Now().Add(-time.Hour), ExitedAt: time.Now().Add(-30 * time.Minute),
				ExitNote: "exit status 0",
			}
			id, err := env.cs.CreateChild(t.Context(), old)
			require.NoError(t, err)
			old.ID = id
			env.m.mu.Lock()
			env.m.children[oldPID] = &childProc{rec: old}
			env.m.mu.Unlock()

			stub, res := launchServingChild(t, env, sid, "")
			cp := childFor(env, res.PID)
			exitOnSubmit(stub)
			require.NoError(t, env.m.StopSession(t.Context(), sid))
			endChild(t, cp)

			// the fresh run's row dropped, the older run's survived untouched
			_, ok := env.cs.byPID(res.PID)
			assert.False(t, ok)
			kept, ok := env.cs.byPID(oldPID)
			require.True(t, ok)
			assert.Equal(t, sid, kept.SessionID)
			assert.False(t, kept.ExitedAt.IsZero())

			forgetRegistry(t, env.home, sid)
			require.Eventually(t, func() bool {
				rows := env.m.Sessions()
				return len(rows) == 1 && rows[0].PID == oldPID
			}, 3*time.Second, testPoll)
		})

		t.Run("adopted_death_drops_empty_row", func(t *testing.T) {
			t.Parallel()
			env := newLaunchEnv(t, false) // children outlive the manager
			const sid = "01STUBADOPT000001"
			_, res := launchServingChild(t, env, sid, "")

			env.m.Stop() // the child and its socket outlive the manager

			// a restarted service re-adopts the orphan and serves its socket
			env2 := &launchEnv{bin: env.bin, home: env.home, cs: env.cs}
			env2.m = New(Options{
				Log:           testLogger(),
				Discover:      discoverAt(env2.home),
				SavedSessions: savedAt(env2.home),
				PollInterval:  testPoll,
				BackoffBase:   testBackoff,
				BackoffMax:    testBackoffHi,
				AjentBin:      env2.bin,
				ChildrenDir:   filepath.Join(env2.home, "children"),
				ChildStore:    env2.cs,
			})
			env2.m.Start(t.Context())
			t.Cleanup(env2.m.Stop)

			require.Eventually(t, func() bool {
				st, ok := rowFor(env2.m.Sessions(), sid)
				return ok && st.State == ChildOnline && st.PID == res.PID
			}, 3*time.Second, testPoll)

			// the process dies on its own: the watch settles the adopted run, and
			// the empty row drops instead of tombstoning
			require.NoError(t, signalGroup(res.PID, syscall.SIGTERM))
			require.Eventually(t, func() bool {
				_, ok := env.cs.byPID(res.PID)
				return !ok
			}, 3*time.Second, testPoll)

			forgetRegistry(t, env.home, sid)
			require.Eventually(t, func() bool {
				_, ok := rowFor(env2.m.Sessions(), sid)
				return !ok
			}, 3*time.Second, testPoll)
		})
	})

	t.Run("sessions_spawned_by_external", func(t *testing.T) {
		t.Parallel()
		env := newLaunchEnv(t, false)
		stub := fleettest.New(t, env.home, fleettest.Options{SessionID: "01STUBEXT00000001"})
		stub.WriteRegistry(t, os.Getpid(), time.Now())

		require.Eventually(t, func() bool {
			st, ok := rowFor(env.m.Sessions(), stub.SessionID())
			return ok && st.SpawnedBy == SpawnedByExternal && st.State == ChildOnline
		}, 3*time.Second, testPoll)
	})

	t.Run("stop_escalates_to_kill", func(t *testing.T) {
		t.Parallel()
		env := newLaunchEnv(t, false)
		const sid = "01STUBTERM00000001"
		stubChildEnv(t, env.home, "termproof", sid, "")
		ws := launchWorkspace(t, env.home)

		// the launch answers only because the trap armed before the record: the
		// session never serves, so stopping it must reach the signals
		res, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: ws})
		require.NoError(t, err)

		require.NoError(t, env.m.StopSession(t.Context(), sid))
		assert.True(t, pidGone(res.PID))

		// the exit note proves the escalation: TERM was trapped, KILL landed
		rec, ok := env.cs.byPID(res.PID)
		require.True(t, ok)
		require.NotNil(t, rec.ExitCode)
		assert.Equal(t, -1, *rec.ExitCode)
		assert.Equal(t, "signal: killed", rec.ExitNote)
	})

	t.Run("stop_unknown_session", func(t *testing.T) {
		t.Parallel()
		env := newLaunchEnv(t, false)
		err := env.m.StopSession(t.Context(), "01NOPE")
		require.ErrorIs(t, err, ErrUnknownSession)
	})

	t.Run("launch_not_configured", func(t *testing.T) {
		t.Parallel()
		testutil.IsolateDir(t)
		m := New(Options{Log: testLogger(), Discover: func() ([]ctl.Instance, error) { return nil, nil }})
		m.Start(t.Context())
		t.Cleanup(m.Stop)

		_, err := m.Launch(t.Context(), LaunchRequest{Workspace: t.TempDir()})
		require.ErrorContains(t, err, "launching is not configured")
	})
	t.Run("adopt_dead_readopt_live", func(t *testing.T) {
		t.Parallel()
		home := testutil.IsolateDir(t)

		ws := launchWorkspace(t, home)
		cs := newFakeChildStore()
		ctx := t.Context()

		// a child that died while the previous service was down
		deadPID := deadPID(t)
		_, err := cs.CreateChild(ctx, ChildRecord{
			PID: deadPID, SessionID: "01ADOPTDEAD0000001", Workspace: ws,
			Argv: "--serve", LogPath: filepath.Join(home, "children", "dead.log"),
			StartedAt: time.Now().Add(-time.Hour),
		})
		require.NoError(t, err)

		// a child still running: the test process stands in for it
		liveID := "01ADOPTLIVE00000001"
		_, err = cs.CreateChild(ctx, ChildRecord{
			PID: os.Getpid(), SessionID: liveID, Workspace: ws,
			Argv: "--serve --session daily", LogPath: filepath.Join(home, "children", "live.log"),
			StartedAt: liveStart(t, os.Getpid()),
		})
		require.NoError(t, err)

		// its registry record, pointing at a socket that never serves
		rec, err := json.Marshal(ctl.Instance{
			SessionID: liveID, Workspace: ws, PID: os.Getpid(),
			Token: "adopttok", Socket: filepath.Join(home, "control", liveID, "missing.sock"),
		})
		require.NoError(t, err)
		dir := filepath.Join(home, "control", liveID)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "adopttok.json"), rec, 0o600))

		m := New(Options{
			Log:           testLogger(),
			Discover:      discoverAt(home),
			SavedSessions: savedAt(home),
			PollInterval:  testPoll,
			BackoffBase:   testBackoff,
			BackoffMax:    testBackoffHi,
			AjentBin:      writeStubBin(t, home),
			ChildrenDir:   filepath.Join(home, "children"),
			ChildStore:    cs,
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)

		t.Run("dead_child_marked_exited", func(t *testing.T) {
			t.Parallel()
			require.Eventually(t, func() bool {
				_, ok := rowFor(m.Sessions(), "01ADOPTDEAD0000001")
				return ok
			}, 3*time.Second, testPoll)
			dead, ok := rowFor(m.Sessions(), "01ADOPTDEAD0000001")
			require.True(t, ok)
			assert.Equal(t, ChildExited, dead.State)
			assert.Equal(t, "not running when the service started", dead.Detail)
			assert.Equal(t, SpawnedBySwarm, dead.SpawnedBy)

			row, ok := cs.byPID(deadPID)
			require.True(t, ok)
			assert.Equal(t, "not running when the service started", row.ExitNote)
		})

		t.Run("live_orphan_readopted_as_owned", func(t *testing.T) {
			t.Parallel()
			require.Eventually(t, func() bool {
				live, ok := rowFor(m.Sessions(), liveID)
				return ok && live.SpawnedBy == SpawnedBySwarm && live.Argv == "--serve --session daily"
			}, 3*time.Second, testPoll)
		})
	})

	t.Run("launch_integration", func(t *testing.T) {
		// not parallel: the real child resolves AJENT_HOME itself, so the env
		// must stay pinned to this test's home
		bin := os.Getenv(integrationBin)
		if bin == "" {
			t.Skipf("set %s to a built ajent binary to run the launch integration test", integrationBin)
		}
		if _, err := os.Stat(bin); err != nil {
			t.Fatalf("ajent binary %s: %v", bin, err)
		}

		home := testutil.IsolateHome(t)
		require.NoError(t, os.WriteFile(filepath.Join(home, "models.json"), []byte(integrationModels), 0o600))

		ws := filepath.Join(home, "workspace")
		require.NoError(t, os.MkdirAll(ws, 0o700))

		env := &launchEnv{bin: bin, home: home, cs: newFakeChildStore()}
		env.m = New(Options{
			Log:          testLogger(),
			PollInterval: testPoll,
			BackoffBase:  testBackoff,
			BackoffMax:   testBackoffHi,
			AjentBin:     bin,
			ChildrenDir:  filepath.Join(home, "children"),
			ChildStore:   env.cs,
		})
		env.m.Start(t.Context())
		t.Cleanup(env.m.Stop)

		var res LaunchResult
		t.Run("launch_attaches_and_holds_seat", func(t *testing.T) {
			out, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: ws, Mode: LaunchNew})
			require.NoError(t, err)
			require.NotEmpty(t, out.SessionID)
			assert.Equal(t, ws, out.Workspace)
			res = out

			// the fleet attaches, holds the seat, and the log lives under its name
			require.Eventually(t, func() bool {
				st, ok := rowFor(env.m.Sessions(), res.SessionID)
				return ok && st.State == ChildOnline && st.SpawnedBy == SpawnedBySwarm && st.SeatOurs
			}, 15*time.Second, testPoll)
			_, err = os.Stat(filepath.Join(home, "children",
				res.SessionID+"-"+strconv.Itoa(res.PID)+logSuffix))
			require.NoError(t, err)
		})

		t.Run("observer_submit_is_refused", func(t *testing.T) {
			// submit is refused: swarm holds the seat, so an outside controller
			// attaches as an observer and every write answers observer
			assertSubmitRefused(t, res.SessionID, res.PID)
		})

		t.Run("sub_agent_verbs_answer", func(t *testing.T) {
			// agents.list answers any connection: a wired session lists its jobs
			// (empty this early), an unwired one keeps the coded refusal, so both
			// outcomes pin the pass-through against the real binary
			list, err := env.m.AgentsList(t.Context(), res.SessionID)
			var ce *ctl.Error
			if errors.As(err, &ce) && ce.Code == ctl.CodeUnavailable {
				t.Skip("the run launched without sub-agent wiring")
			}
			require.NoError(t, err)
			assert.NotNil(t, list.Jobs)

			// nothing is in flight yet, so a stop-all cancels none and answers 0
			stopped, err := env.m.AgentsStop(t.Context(), res.SessionID, ctl.AgentsStopParams{All: true})
			require.NoError(t, err)
			assert.Zero(t, stopped.Stopped)
		})

		t.Run("stop_exits_and_reaps", func(t *testing.T) {
			// the stop path ends the child without signals, this run is provably
			// empty, so like stopped_fresh_session_dropped its rows drop instead of
			// tombstoning with an exit code nothing can resume from
			require.NoError(t, env.m.StopSession(t.Context(), res.SessionID))
			require.Eventually(t, func() bool { return pidGone(res.PID) }, 15*time.Second, testPoll)
			require.Eventually(t, func() bool {
				_, listed := rowFor(env.m.Sessions(), res.SessionID)
				_, stored := env.cs.byPID(res.PID)
				return !listed && !stored
			}, 15*time.Second, testPoll)
		})

		t.Run("external_session_joins_as_external", func(t *testing.T) {
			cmd := exec.Command(bin, "--serve") //nolint:noctx // the test owns the process lifetime directly
			cmd.Dir = ws
			require.NoError(t, cmd.Start())
			// the test owns the process, so only a reap turns its exit visible
			// to signal zero, one waiter reaps it for every check here
			waited := make(chan struct{})
			go func() {
				_, _ = cmd.Process.Wait()
				close(waited)
			}()
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				<-waited
			})

			var sid string
			require.Eventually(t, func() bool {
				live, err := client.DiscoverLive()
				if err != nil {
					return false
				}
				for _, in := range live {
					if in.PID == cmd.Process.Pid {
						sid = in.SessionID
						return true
					}
				}
				return false
			}, 15*time.Second, testPoll)

			require.Eventually(t, func() bool {
				st, ok := rowFor(env.m.Sessions(), sid)
				return ok && st.SpawnedBy == SpawnedByExternal && st.State == ChildOnline
			}, 15*time.Second, testPoll)

			// an external session ends through /exit alone
			require.NoError(t, env.m.StopSession(t.Context(), sid))
			require.Eventually(t, func() bool {
				select {
				case <-waited:
					return true
				default:
				}
				return pidGone(cmd.Process.Pid)
			}, 15*time.Second, testPoll)
		})
	})
}

// integrationBin names the env var holding a built ajent binary for the
// launcher integration tests, unit runs stay hermetic without it.
const integrationBin = "AJENT_SWARM_TEST_AJENT"

// integrationModels seeds a minimal provider so ajent serve starts without
// walking a human through provider setup.
const integrationModels = `{
  "version": 1,
  "providers": {
    "testprov": {
      "api": "openai-completions",
      "baseUrl": "http://127.0.0.1:1/v1",
      "apiKey": "dummy",
      "models": [{"id": "test-model", "contextWindow": 8192}]
    }
  }
}
`

// assertSubmitRefused dials the child's control socket the way any outside
// controller would and checks that swarm's seat blocks writes.
func assertSubmitRefused(t *testing.T, sessionID string, pid int) {
	t.Helper()
	live, err := client.DiscoverLive()
	require.NoError(t, err)
	var socket string
	for _, in := range live {
		if in.PID == pid {
			socket = in.Socket
		}
	}
	require.NotEmpty(t, socket)

	conn, hello, err := client.Dial(socket)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	assert.Equal(t, sessionID, hello.Session.ID)

	events := make(chan ctl.Event, 64)
	go conn.Serve(func(ev ctl.Event) { events <- ev })

	cctx, cancel := context.WithTimeout(t.Context(), client.CallWait)
	err = conn.Submit(cctx, ctl.SubmitParams{Line: "hello"})
	cancel()
	require.Error(t, err)
	var ce *ctl.Error
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, ctl.CodeObserver, ce.Code)
	assert.Equal(t, holderName, ce.Holder) // swarm held the seat
}

// failingDeleteStore answers every delete with an error, the shape a broken
// store takes, every other verb forwards to the in-memory fake.
type failingDeleteStore struct{ *fakeChildStore }

func (f failingDeleteStore) DeleteChild(context.Context, int64) error {
	return errors.New("store down")
}

func TestLaunchBinding(t *testing.T) {
	t.Parallel()
	t.Run("launch_options_ride_the_row", func(t *testing.T) {
		t.Parallel()
		env := newLaunchEnv(t, false)
		stubChildEnv(t, env.home, "serve", "01WITHOPTIONS0000001", "")
		ws := launchWorkspace(t, env.home)

		_, err := env.m.Launch(t.Context(), LaunchRequest{
			Workspace: ws, Mode: LaunchSession, Target: "daily",
			Model: "anthropic/claude-x", CommandPrefix: "env",
		})
		require.NoError(t, err)
		row := childRowOf(t, env.cs, "01WITHOPTIONS0000001")
		assert.Equal(t, string(LaunchSession), row.LaunchMode)
		assert.Equal(t, "daily", row.LaunchTarget)
		assert.Equal(t, "anthropic/claude-x", row.Model)
		assert.Equal(t, "env", row.CommandPrefix)
		assert.Equal(t, "env ajent --serve --session daily --model anthropic/claude-x", row.Argv)
		st, ok := rowFor(env.m.Sessions(), "01WITHOPTIONS0000001")
		require.True(t, ok)
		assert.Equal(t, "anthropic/claude-x", st.Model)
		assert.Equal(t, "env", st.CommandPrefix)
		assert.Equal(t, "session", st.LaunchMode)
	})

	t.Run("command_prefix_binds_through_the_group", func(t *testing.T) {
		t.Parallel()
		env := newLaunchEnv(t, false)
		stubChildEnv(t, env.home, "serve", "01PREFIXED0000000001", "")
		ws := launchWorkspace(t, env.home)

		// the prefix's shell runs the script as a grandchild, its record still
		// resolves to the spawn through the process group
		res, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: ws, CommandPrefix: "env"})
		require.NoError(t, err)
		assert.Equal(t, "01PREFIXED0000000001", res.SessionID)
		cp := childFor(env, res.PID)
		require.NotNil(t, cp)
		assert.Equal(t, "01PREFIXED0000000001", cp.rec.SessionID)
		body, err := os.ReadFile(stubRecordPath(env.home, res.SessionID))
		require.NoError(t, err)
		var rec struct {
			PID int `json:"pid"`
		}
		require.NoError(t, json.Unmarshal(body, &rec))
		require.NotEqual(t, res.PID, rec.PID)
		assert.True(t, env.m.ownedInstance(ctl.Instance{PID: rec.PID, SessionID: res.SessionID}))
		assert.True(t, cp.rec.spawned(rec.PID))
		st, ok := rowFor(env.m.Sessions(), "01PREFIXED0000000001")
		require.True(t, ok)
		assert.Equal(t, SpawnedBySwarm, st.SpawnedBy)
		assert.Equal(t, "env", st.CommandPrefix)
	})

	t.Run("late_launch_binds_once_serving", func(t *testing.T) {
		t.Parallel()
		env := newLaunchEnv(t, false)
		stubChildEnv(t, env.home, "late", "01LATELAUNCH00000001", "")
		ws := launchWorkspace(t, env.home)
		env.m.mu.Lock()
		env.m.launchWait = 40 * time.Millisecond
		env.m.mu.Unlock()

		res, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: ws})
		require.ErrorIs(t, err, ErrLaunchPending)
		assert.Positive(t, res.PID) // the caller can follow the child
		assert.Empty(t, res.SessionID)

		// the detached finalizer binds the row once the record shows
		require.Eventually(t, func() bool {
			env.m.mu.Lock()
			defer env.m.mu.Unlock()
			return env.m.childBySession["01LATELAUNCH00000001"] != nil
		}, 5*time.Second, testPoll)
		row := childRowOf(t, env.cs, "01LATELAUNCH00000001")
		assert.Equal(t, "01LATELAUNCH00000001", row.SessionID)
		assert.Contains(t, row.LogPath, "01LATELAUNCH00000001")
	})
}

// TestStopAlreadyExited pins stop integration for external sessions: a
// session that ended on its own stops quietly even though no /exit can land,
// since its control connection is already down by then.
func TestStopAlreadyExited(t *testing.T) {
	t.Parallel()
	m, home := newTestFleet(t, nil)
	f := fleettest.New(t, home, fleettest.Options{SessionID: "01STOPEXITED000001"})
	f.WriteRegistry(t, os.Getpid(), time.Now())
	waitForState(t, m, f.SessionID(), ChildOnline)

	f.Exit("done")
	waitForState(t, m, f.SessionID(), ChildExited)
	require.NoError(t, m.StopSession(t.Context(), f.SessionID()))
}

// strangerProcess spawns a sleep process in its own process group, standing in
// for whatever process inherited a dead child's pid. Group signals must never
// reach it, so callers assert it outlived the stop.
func strangerProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sleep", "300")
	cmd.SysProcAttr = procAttrs()
	require.NoError(t, cmd.Start())
	waited := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(waited)
	}()
	t.Cleanup(func() {
		_ = signalGroup(cmd.Process.Pid, syscall.SIGKILL)
		<-waited
	})
	return cmd.Process.Pid
}

// seedChild installs one adopted child row the way a restart finds it.
func seedChild(m *Manager, rec ChildRecord) *childProc {
	cp := &childProc{rec: rec, adopted: true, exit: make(chan struct{})}
	m.mu.Lock()
	m.children[rec.PID] = cp
	m.childBySession[rec.SessionID] = cp
	m.mu.Unlock()
	return cp
}

func TestStopSession(t *testing.T) {
	t.Parallel()
	// no store or discovery: the rows below are seeded by hand, the way a
	// restart finds them
	newManager := func(t *testing.T) *Manager {
		t.Helper()
		m := New(Options{
			Log:          testLogger(),
			PollInterval: time.Hour,
			Discover:     func() ([]ctl.Instance, error) { return nil, nil },
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)
		return m
	}

	t.Run("exited_row_never_signals", func(t *testing.T) {
		t.Parallel()
		m := newManager(t)
		pid := strangerProcess(t)
		seedChild(m, ChildRecord{
			PID: pid, SessionID: "01STOPEXITREUSE01", Workspace: "/w",
			StartedAt: time.Now().Add(-time.Hour),
			ExitedAt:  time.Now().Add(-time.Minute),
		})

		require.NoError(t, m.StopSession(t.Context(), "01STOPEXITREUSE01"))
		assert.False(t, pidGone(pid))
	})

	t.Run("reused_pid_never_signals", func(t *testing.T) {
		t.Parallel()
		m := newManager(t)
		pid := strangerProcess(t)
		cp := seedChild(m, ChildRecord{
			PID: pid, SessionID: "01STOPRUNREUSE001", Workspace: "/w",
			StartedAt: time.Now().Add(-time.Hour),
		})

		require.NoError(t, m.StopSession(t.Context(), "01STOPRUNREUSE001"))
		assert.False(t, pidGone(pid))

		// the row settles as gone: its process died long before the stop
		m.mu.Lock()
		defer m.mu.Unlock()
		assert.Equal(t, "gone", cp.rec.ExitNote)
	})

	t.Run("exited_row_leaves_actor_alone", func(t *testing.T) {
		t.Parallel()
		home := testutil.IsolateDir(t)
		m := New(Options{
			Log: testLogger(), Discover: discoverAt(home), PollInterval: testPoll,
			BackoffBase: testBackoff, BackoffMax: testBackoffHi,
			ExitGrace: 40 * time.Millisecond, TermGrace: 40 * time.Millisecond,
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)

		const sid = "01STOPEXITLIVE001"
		pid := strangerProcess(t)
		seedChild(m, ChildRecord{
			PID: pid, SessionID: sid, Workspace: "/w",
			StartedAt: time.Now().Add(-time.Hour),
			ExitedAt:  time.Now().Add(-time.Minute),
		})

		// a session still registered under that pid, serving nothing: its
		// actor cannot connect, so only the child path could end it
		rec, err := json.Marshal(ctl.Instance{
			SessionID: sid, Workspace: "/w", PID: pid,
			Token: "steadtok", Socket: filepath.Join(home, "control", sid, "missing.sock"),
		})
		require.NoError(t, err)
		dir := filepath.Join(home, "control", sid)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "steadtok.json"), rec, 0o600))
		require.Eventually(t, func() bool { return m.route(sid) != nil }, 3*time.Second, testPoll)

		// the exited row is no swarm child, so the stop refuses rather than
		// answer a stranger's silence with a signal
		require.Error(t, m.StopSession(t.Context(), sid))
		assert.False(t, pidGone(pid))
	})
}

func TestSignalChild(t *testing.T) {
	skipWithoutProcStart(t)
	t.Parallel()

	t.Run("signals_spawned_child", func(t *testing.T) {
		t.Parallel()
		m := New(Options{Log: testLogger()})
		pid := strangerProcess(t)
		cp := seedChild(m, ChildRecord{
			PID: pid, SessionID: "01SIGOWN0000000001", StartedAt: liveStart(t, pid),
		})

		require.True(t, m.signalChild(cp, syscall.SIGTERM))
		assert.Eventually(t, func() bool { return pidGone(pid) }, 3*time.Second, testPoll)
	})

	t.Run("refuses_reused_pid", func(t *testing.T) {
		t.Parallel()
		m := New(Options{Log: testLogger()})
		pid := strangerProcess(t)
		cp := seedChild(m, ChildRecord{
			PID: pid, SessionID: "01SIGREUSE000000001", StartedAt: time.Now().Add(-time.Hour),
		})

		assert.False(t, m.signalChild(cp, syscall.SIGTERM))
		assert.False(t, pidGone(pid))
		assert.Equal(t, "gone", cp.rec.ExitNote)
	})

	t.Run("refuses_exited_row", func(t *testing.T) {
		t.Parallel()
		m := New(Options{Log: testLogger()})
		pid := strangerProcess(t)
		// the pid still answers for a process matching the stamp, but the
		// recorded exit ends the row as a signal target regardless
		cp := seedChild(m, ChildRecord{
			PID: pid, SessionID: "01SIGEXIT0000000001", StartedAt: liveStart(t, pid),
			ExitedAt: time.Now().Add(-time.Minute),
		})

		assert.False(t, m.signalChild(cp, syscall.SIGTERM))
		assert.False(t, pidGone(pid))
	})
}

func TestKillChildren(t *testing.T) {
	t.Parallel()
	skipWithoutProcStart(t)
	env := newLaunchEnv(t, true) // the shutdown flag takes children down

	// a real termproof child beside a stale row whose pid a stranger inherited:
	// the KILL escalation must re-check identities too
	const sid = "01KILLCHILD0000001"
	stubChildEnv(t, env.home, "termproof", sid, "")
	res, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: launchWorkspace(t, env.home)})
	require.NoError(t, err)

	stranger := strangerProcess(t)
	seedChild(env.m, ChildRecord{
		PID: stranger, SessionID: "01KILLREUSE0000001", StartedAt: time.Now().Add(-time.Hour),
	})

	env.m.killChildren()

	require.Eventually(t, func() bool { return pidGone(res.PID) }, 3*time.Second, testPoll)
	assert.False(t, pidGone(stranger))
}

func TestAdopt(t *testing.T) {
	t.Parallel()
	skipWithoutProcStart(t)

	newManager := func(t *testing.T, home string, cs *fakeChildStore) *Manager {
		t.Helper()
		m := New(Options{
			Log:           testLogger(),
			Discover:      discoverAt(home),
			SavedSessions: savedAt(home),
			PollInterval:  testPoll,
			BackoffBase:   testBackoff,
			BackoffMax:    testBackoffHi,
			AjentBin:      writeStubBin(t, home),
			ChildrenDir:   filepath.Join(home, "children"),
			ChildStore:    cs,
		})
		m.Start(t.Context()) // adopt runs before the watch starts
		t.Cleanup(m.Stop)
		return m
	}

	t.Run("reused_pid_stays_unowned", func(t *testing.T) {
		t.Parallel()
		home := testutil.IsolateDir(t)
		cs := newFakeChildStore()
		const sid = "01ADOPTREUSE000001"
		// the pid was recycled since this row was written: the live process
		// started long after the recorded spawn
		_, err := cs.CreateChild(t.Context(), ChildRecord{
			PID: os.Getpid(), SessionID: sid, Workspace: "/w", Argv: "--serve",
			StartedAt: time.Now().Add(-time.Hour),
		})
		require.NoError(t, err)

		m := newManager(t, home, cs)

		rec, ok := cs.byPID(os.Getpid())
		require.True(t, ok)
		assert.False(t, rec.ExitedAt.IsZero())
		assert.Equal(t, "not running when the service started", rec.ExitNote)
		assert.False(t, m.ownedInstance(ctl.Instance{PID: os.Getpid(), SessionID: sid}))

		// end to end: the instance serving under that pid keeps its seat
		stub := fleettest.New(t, home, fleettest.Options{SessionID: sid, PID: os.Getpid()})
		stub.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, sid, ChildOnline)
		assert.Empty(t, stub.SeatHolder())
	})

	t.Run("own_child_stays_owned", func(t *testing.T) {
		t.Parallel()
		home := testutil.IsolateDir(t)
		cs := newFakeChildStore()
		const sid = "01ADOPTOWN00000001"
		_, err := cs.CreateChild(t.Context(), ChildRecord{
			PID: os.Getpid(), SessionID: sid, Workspace: "/w", Argv: "--serve",
			StartedAt: liveStart(t, os.Getpid()),
		})
		require.NoError(t, err)

		m := newManager(t, home, cs)

		assert.True(t, m.ownedInstance(ctl.Instance{PID: os.Getpid(), SessionID: sid}))

		stub := fleettest.New(t, home, fleettest.Options{SessionID: sid, PID: os.Getpid()})
		stub.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, sid, ChildOnline)
		assert.Equal(t, holderName, stub.SeatHolder())
	})
}

func TestReconcileAdopted(t *testing.T) {
	skipWithoutProcStart(t)
	t.Parallel()

	m := New(Options{Log: testLogger()})
	pid := strangerProcess(t)
	// an adopted row whose child died and whose pid another process took
	cp := seedChild(m, ChildRecord{
		PID: pid, SessionID: "01RECONCILEREUSE1", StartedAt: time.Now().Add(-time.Hour),
	})

	m.reconcileAdopted()

	m.mu.Lock()
	defer m.mu.Unlock()
	assert.Equal(t, "gone", cp.rec.ExitNote)
	assert.False(t, pidGone(pid))
}

func TestDropChild(t *testing.T) {
	t.Parallel()

	newRow := func(pid int, sid string) ChildRecord {
		return ChildRecord{PID: pid, SessionID: sid, Workspace: "/w"}
	}

	t.Run("removes_one_run_everywhere", func(t *testing.T) {
		t.Parallel()
		cs := newFakeChildStore()
		m := New(Options{
			Log: testLogger(), PollInterval: time.Hour, ChildStore: cs,
			Discover: func() ([]ctl.Instance, error) { return nil, nil },
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)

		gone := newRow(4242, "01DROPRUN000000001")
		id, err := cs.CreateChild(t.Context(), gone)
		require.NoError(t, err)
		gone.ID = id
		other := newRow(4243, "01DROPRUN000000001") // a newer run of the session
		other.ID, err = cs.CreateChild(t.Context(), other)
		require.NoError(t, err)

		m.mu.Lock()
		m.children[gone.PID] = &childProc{rec: gone}
		m.children[other.PID] = &childProc{rec: other}
		m.childBySession[other.SessionID] = m.children[other.PID] // the live run owns it
		m.externals[gone.PID] = gone                              // both indexes of one pid drop together
		m.mu.Unlock()

		assert.True(t, m.dropChild(gone))

		m.mu.Lock()
		_, childGone := m.children[gone.PID]
		_, extGone := m.externals[gone.PID]
		cur, sessionRouted := m.childBySession[other.SessionID]
		m.mu.Unlock()
		assert.False(t, childGone)
		assert.False(t, extGone)
		assert.True(t, sessionRouted)
		assert.Equal(t, other.PID, cur.rec.PID) // the surviving run keeps the session

		_, ok := cs.byPID(gone.PID)
		assert.False(t, ok)
		kept, ok := cs.byPID(other.PID)
		assert.True(t, ok)
		assert.Equal(t, other.ID, kept.ID)
	})

	t.Run("failed_delete_keeps_the_row", func(t *testing.T) {
		t.Parallel()
		cs := newFakeChildStore()
		m := New(Options{
			Log: testLogger(), PollInterval: time.Hour, ChildStore: failingDeleteStore{cs},
			Discover: func() ([]ctl.Instance, error) { return nil, nil },
		})
		m.Start(t.Context())
		t.Cleanup(m.Stop)

		rec := newRow(4342, "01DROPFAIL00000001")
		id, err := cs.CreateChild(t.Context(), rec)
		require.NoError(t, err)
		rec.ID = id
		m.mu.Lock()
		m.children[rec.PID] = &childProc{rec: rec}
		m.mu.Unlock()

		assert.False(t, m.dropChild(rec))

		m.mu.Lock()
		_, listed := m.children[rec.PID]
		m.mu.Unlock()
		assert.True(t, listed)
		_, ok := cs.byPID(rec.PID)
		assert.True(t, ok)
	})
}

func TestEmptyRunProof(t *testing.T) {
	m := New(Options{Log: testLogger()})
	rec := ChildRecord{PID: 4242, SessionID: "01EMPTYRUN00000001"}
	cp := &childProc{rec: rec}
	m.children[rec.PID] = cp

	t.Run("unstamped_and_unserved_keeps", func(t *testing.T) {
		assert.False(t, m.emptyRun(cp))
	})

	t.Run("serving_actor_rows", func(t *testing.T) {
		a := &sessionActor{}
		a.key.sessionID = rec.SessionID
		m.actors[a.key] = a
		t.Cleanup(func() { delete(m.actors, a.key) })

		cases := []struct {
			name        string
			pid         int
			served      bool
			hadActivity bool
			want        bool
		}{
			{"served_empty_proves", rec.PID, true, false, true},
			{"another_pid_never_answers", rec.PID + 1, true, false, false},
			{"had_activity_keeps", rec.PID, true, true, false},
			{"unserved_keeps", rec.PID, false, false, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				a.status.Store(&Status{
					digestFacts: digestFacts{SessionID: rec.SessionID, PID: tc.pid},
					State:       ChildOnline,
					served:      tc.served, hadActivity: tc.hadActivity,
				})
				assert.Equal(t, tc.want, m.emptyRun(cp))
			})
		}
	})

	t.Run("stamped_run_proves_empty", func(t *testing.T) {
		m.mu.Lock()
		m.markEmptyRunLocked(rec.PID)
		m.mu.Unlock()
		assert.True(t, m.emptyRun(cp))
	})
}

func TestLaunchWorkspaceGroup(t *testing.T) {
	t.Parallel()
	env := newLaunchEnv(t, true)
	wsA := launchWorkspace(t, env.home)

	// two launches from one directory group; a third elsewhere stays out
	setStubRecord(t, env.home, "01LAUNCHONE0000000A")
	res1, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: wsA})
	require.NoError(t, err)
	assert.Nil(t, res1.Group) // a lone launch opens no group

	setStubRecord(t, env.home, "01LAUNCHTWO0000000B")
	res2, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: wsA})
	require.NoError(t, err)
	require.NotNil(t, res2.Group)
	assert.Equal(t, "created", res2.Group.Action) // the first launch stayed ungrouped
	assert.Equal(t, 2, res2.Group.Members)

	g1, ok := groupOfSession(t, env.m, res1.SessionID)
	require.True(t, ok)
	g2, ok := groupOfSession(t, env.m, res2.SessionID)
	require.True(t, ok)
	assert.Equal(t, g1.ID, g2.ID)
	assert.Equal(t, g1.ID, res2.Group.ID)
	assert.ElementsMatch(t, []string{res1.SessionID, res2.SessionID}, g1.Members)

	wsB := filepath.Join(env.home, "workspace-b")
	require.NoError(t, os.MkdirAll(wsB, 0o700))
	setStubRecord(t, env.home, "01LAUNCHTHREE00000C")
	res3, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: wsB})
	require.NoError(t, err)
	assert.Nil(t, res3.Group)
	_, ok = groupOfSession(t, env.m, res3.SessionID)
	assert.False(t, ok)

	// a caller can stand one launch down, the way the scheduler does
	setStubRecord(t, env.home, "01LAUNCHFOUR00000D")
	res4, err := env.m.Launch(t.Context(), LaunchRequest{Workspace: wsA, AutoGroup: ptr(false)})
	require.NoError(t, err)
	assert.Nil(t, res4.Group)
	_, ok = groupOfSession(t, env.m, res4.SessionID)
	assert.False(t, ok)
}

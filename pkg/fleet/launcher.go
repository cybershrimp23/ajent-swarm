package fleet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-analyze/bulk"
	"github.com/jentfoo/ajent/pkg/ctl"
)

// resumePathSuffix marks targets naming an ajent-resolved transcript path,
// which the cross-workspace listing never carries.
const resumePathSuffix = ".jsonl"

// Launch and stop tuning. The launch window must cover a resuming child
// replaying a large transcript before it serves.
const (
	launchWaitDefault = 30 * time.Second
	exitGraceDefault  = 10 * time.Second // /exit settles before SIGTERM
	termGraceDefault  = 5 * time.Second  // SIGTERM before SIGKILL
	killGrace         = 3 * time.Second

	stopPollEvery = 25 * time.Millisecond

	stopLine  = "/exit"
	logSuffix = ".log"
	dirPerm   = 0o700

	tailLimit = 8 << 10 // failure hints kept in the child record
)

// awaitPollEvery is the default registry poll cadence while awaiting a
// launched child, Options.AwaitPoll overrides it.
const awaitPollEvery = 250 * time.Millisecond

// childProc tracks one ajent process swarm spawned: its record, its command
// while it runs, and an exit channel closed once the process is reaped and
// recorded. Adopted orphans carry no waitable command, their death is judged
// by pid.
type childProc struct {
	rec      ChildRecord
	cmd      *exec.Cmd // nil for adopted orphans
	adopted  bool      // re-adopted across a restart
	stopping bool      // a stop is in flight, so the death is swarm's doing
	empty    bool      // the run proved empty: served and observed no activity
	exit     chan struct{}
}

// reaped reports whether the child's exit was recorded.
func reaped(cp *childProc) bool {
	if cp == nil {
		return false
	}
	select {
	case <-cp.exit:
		return true
	default:
		return false
	}
}

// ErrLaunchPending marks a launch whose child outlived the launch window
// without serving: the process keeps running and binds once it registers.
var ErrLaunchPending = errors.New("launch still starting")

// launchFinalizeWait bounds how long a timed-out launch keeps polling for its
// child's socket before leaving the row unbound.
const launchFinalizeWait = 10 * time.Minute

// Launch spawns one headless ajent session as a child of the service and
// waits, bounded, for its control socket to appear. The child joins its own
// process group so it outlives the service, the registry record it writes
// hands it to the manager for dialing. Nothing after the spawn depends on
// ctx: bookkeeping always completes, so a child never launches half-known. A
// child still replaying its transcript at the deadline answers
// ErrLaunchPending with the pid set, and a detached finalizer binds it once
// it serves.
func (m *Manager) Launch(ctx context.Context, req LaunchRequest) (LaunchResult, error) {
	if !spawnSupported() {
		return LaunchResult{}, errNoSpawn
	}
	norm := req.normalized()
	if err := norm.validate(); err != nil {
		return LaunchResult{}, err
	}
	// spawn nothing for a target whose transcript ajent already dropped
	if norm.Mode == LaunchResume && !strings.HasSuffix(norm.Target, resumePathSuffix) {
		if _, err := m.savedRow(norm.Target); errors.Is(err, ErrUnknownSaved) {
			return LaunchResult{}, err
		}
	}
	if m.ctx == nil {
		return LaunchResult{}, errors.New("manager is not started")
	}
	if m.bin == "" || m.childrenDir == "" {
		return LaunchResult{}, errors.New("launching is not configured; pass --ajent-bin")
	}
	if err := os.MkdirAll(m.childrenDir, dirPerm); err != nil {
		return LaunchResult{}, fmt.Errorf("children dir: %w", err)
	}

	m.mu.Lock()
	cp, err := m.spawnLocked(norm)
	m.mu.Unlock()
	if err != nil {
		return LaunchResult{}, err
	}
	go m.reapChild(cp)

	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.launchWait)
	defer cancel()
	sid, err := m.awaitSocket(actx, cp)
	if err != nil {
		if errors.Is(err, ErrLaunchPending) {
			// the row binds once the socket shows, so stop and the listing keep
			// working for a child that outlived the launch window
			go m.finishLaunchWhenServing(m.ctx, cp) //nolint:contextcheck // bound to the manager lifecycle, like reapChild
			return LaunchResult{PID: cp.rec.PID, Workspace: cp.rec.Workspace},
				fmt.Errorf("launch in %s: %w", norm.Workspace, err)
		}
		return LaunchResult{}, fmt.Errorf("launch in %s: %w", norm.Workspace, err)
	}
	m.finishLaunch(cp, sid)
	m.log.Info("child serving", "pid", cp.rec.PID, "session", sid, "workspace", norm.Workspace)
	// the launch joins its directory's group unless the caller stands it down;
	// chains re-group at link time
	var group *LaunchGroup
	if req.AutoGroup == nil || *req.AutoGroup {
		group = m.inheritWorkspaceGroup(sid, norm.Workspace)
	}

	m.mu.Lock()
	res := LaunchResult{
		SessionID: sid,
		PID:       cp.rec.PID,
		Workspace: cp.rec.Workspace,
		LogPath:   cp.rec.LogPath,
		Group:     group,
	}
	m.mu.Unlock()
	return res, nil
}

// spawnLocked starts the child process and registers it, holding the manager
// lock so the registry watch cannot discover it between start and
// registration. Everything here binds the manager's store context: the
// child and its records outlive this request and the service itself.
// mu must be held.
func (m *Manager) spawnLocked(req LaunchRequest) (*childProc, error) {
	logf, err := os.CreateTemp(m.childrenDir, "spawn-*"+logSuffix)
	if err != nil {
		return nil, fmt.Errorf("child log: %w", err)
	}
	argv := req.argv(m.bin)
	cmd := exec.CommandContext(m.storeCtx, argv[0], argv[1:]...)
	cmd.Dir = req.Workspace
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = procAttrs()
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		_ = os.Remove(logf.Name())
		return nil, fmt.Errorf("spawn ajent: %w", err)
	}
	// the child inherits its own fd, the parent's closes after the rename
	path := filepath.Join(m.childrenDir, strconv.Itoa(cmd.Process.Pid)+logSuffix)
	if err := os.Rename(logf.Name(), path); err != nil {
		path = logf.Name()
	}
	_ = logf.Close()

	rec := ChildRecord{
		PID:           cmd.Process.Pid,
		Workspace:     req.Workspace,
		Argv:          req.summary(),
		LogPath:       path,
		StartedAt:     time.Now(),
		LaunchMode:    string(req.Mode),
		LaunchTarget:  req.Target,
		Model:         req.Model,
		CommandPrefix: req.CommandPrefix,
	}
	if m.childStore != nil {
		id, err := m.childStore.CreateChild(m.storeCtx, rec)
		if err != nil {
			m.log.Warn("child record not persisted", "pid", rec.PID, "err", err)
		}
		rec.ID = id
	}
	cp := &childProc{rec: rec, cmd: cmd, exit: make(chan struct{})}
	m.children[rec.PID] = cp
	return cp, nil
}

// reapChild waits the child out and records its exit, publishing the reaped
// status to the session's viewers. A run its actor proves empty drops its row
// instead: upstream retention keeps only sessions that did something. Runs
// once per spawn, detached: children outlive swarm, so nothing waits on this
// goroutine.
func (m *Manager) reapChild(cp *childProc) {
	_ = cp.cmd.Wait()
	note := "exited"
	var code int
	if ps := cp.cmd.ProcessState; ps != nil {
		code = ps.ExitCode()
		note = ps.String()
	} else {
		code = -1
	}

	m.mu.Lock()
	path := cp.rec.LogPath
	m.mu.Unlock()
	tail := readTail(path, tailLimit)

	m.mu.Lock()
	cp.rec.ExitedAt = time.Now()
	cp.rec.ExitCode = &code
	cp.rec.ExitNote = note
	cp.rec.LogTail = tail
	rec := cp.rec
	m.mu.Unlock()

	m.settleChild(cp, rec)
	if rec.SessionID != "" {
		m.publishChildEvent(rec.SessionID, ChildFrame{
			Type: FrameChild, SessionID: rec.SessionID, State: ChildExited, Detail: note,
		})
	}
	m.log.Info("child reaped", "pid", rec.PID, "session", rec.SessionID, "status", note)
	close(cp.exit)
}

// settleChild finishes one ended child's row: a run its actor proves empty
// drops everywhere, anything else persists the recorded exit facts.
func (m *Manager) settleChild(cp *childProc, rec ChildRecord) {
	if m.emptyRun(cp) && m.dropChild(rec) {
		return
	}
	m.persistChild(rec)
}

// markEmptyRunLocked stamps one spawned child's run as proven empty, keyed by
// pid so a relaunched session's rows never bleed together. mu must be held.
func (m *Manager) markEmptyRunLocked(pid int) {
	if cp, ok := m.children[pid]; ok {
		cp.empty = true
	}
}

// emptyRun reports whether one run provably ended empty, the shape ajent
// deletes at exit: its actor stamped the run, or the actor table still
// carries the run's serving facts. Anything unproven, like a row adopted
// with no view facts, keeps its slot.
func (m *Manager) emptyRun(cp *childProc) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cp.empty {
		return true
	}
	for _, a := range m.actors {
		if st := a.status.Load(); st.PID == cp.rec.PID && st.SessionID == cp.rec.SessionID {
			return st.emptyRun()
		}
	}
	return false
}

// dropChild removes one ended run's row everywhere it is retained, so a
// session whose transcript ajent deleted never lists or resumes again. The
// store row goes first: a failed delete keeps every in-memory row.
func (m *Manager) dropChild(rec ChildRecord) bool {
	if rec.ID != 0 && m.childStore != nil {
		if err := m.childStore.DeleteChild(m.storeCtx, rec.ID); err != nil {
			m.log.Warn("empty ended session not removed", "pid", rec.PID, "err", err)
			return false
		}
	}
	m.mu.Lock()
	delete(m.children, rec.PID)
	delete(m.externals, rec.PID)
	if cur, ok := m.childBySession[rec.SessionID]; ok && cur.rec.PID == rec.PID {
		delete(m.childBySession, rec.SessionID)
	}
	m.mu.Unlock()
	m.log.Info("removed empty ended session", "pid", rec.PID, "session", rec.SessionID)
	return true
}

// awaitSocket polls discovery until the child's registry record appears and
// returns the session id it registered under. A child that dies first fails
// the launch with its log tail attached, so ajent's own hint surfaces.
func (m *Manager) awaitSocket(ctx context.Context, cp *childProc) (string, error) {
	tick := time.NewTicker(m.awaitPoll)
	defer tick.Stop()
	for {
		live, err := m.discover()
		if err != nil {
			m.log.Debug("discovery while awaiting child failed", "err", err)
		} else {
			if i := slices.IndexFunc(live, func(in ctl.Instance) bool {
				return in.SessionID != "" && cp.rec.spawned(in.PID)
			}); i >= 0 {
				return live[i].SessionID, nil
			}
		}
		select {
		case <-cp.exit:
			return "", fmt.Errorf("child exited before serving (%s); log tail:\n%s",
				cp.rec.ExitNote, cp.rec.LogTail)
		case <-ctx.Done():
			if reaped(cp) { // the exit may have landed beside the deadline
				return "", fmt.Errorf("child exited before serving (%s); log tail:\n%s",
					cp.rec.ExitNote, cp.rec.LogTail)
			}
			return "", fmt.Errorf("%w: child did not register within %s; it is still running "+
				"and joins the fleet when it serves", ErrLaunchPending, m.launchWait)
		case <-tick.C:
		}
	}
}

// finishLaunchWhenServing keeps polling discovery for a launched child that
// outlived its launch window, binding it once its socket shows. The poll ends
// at the child's exit, the manager's or a bounded wait, whichever comes first.
func (m *Manager) finishLaunchWhenServing(ctx context.Context, cp *childProc) {
	deadline := time.NewTimer(launchFinalizeWait)
	defer deadline.Stop()
	tick := time.NewTicker(m.awaitPoll)
	defer tick.Stop()
	for {
		m.mu.Lock()
		bound := cp.rec.SessionID != ""
		m.mu.Unlock()
		if bound {
			return
		}
		live, err := m.discover()
		if err == nil {
			if i := slices.IndexFunc(live, func(in ctl.Instance) bool {
				return in.SessionID != "" && cp.rec.spawned(in.PID)
			}); i >= 0 {
				m.finishLaunch(cp, live[i].SessionID)
				m.log.Info("late launch bound", "pid", cp.rec.PID, "session", live[i].SessionID)
				return
			}
		}
		select {
		case <-cp.exit:
			return
		case <-ctx.Done():
			return
		case <-deadline.C:
			m.log.Warn("late launch never served, row left unbound", "pid", cp.rec.PID)
			return
		case <-tick.C:
		}
	}
}

// finishLaunch binds the launched pid to its session: the log moves to a
// name carrying the session id, the record persists it, and the registry
// watch wakes so the manager attaches without waiting out its tick.
func (m *Manager) finishLaunch(cp *childProc, sessionID string) {
	m.mu.Lock()
	cp.rec.SessionID = sessionID
	m.childBySession[sessionID] = cp
	old := cp.rec.LogPath
	m.mu.Unlock()

	renamed := filepath.Join(m.childrenDir,
		sessionID+"-"+strconv.Itoa(cp.rec.PID)+logSuffix)
	moved := os.Rename(old, renamed) == nil

	m.mu.Lock()
	if moved {
		cp.rec.LogPath = renamed
	}
	rec := cp.rec
	m.mu.Unlock()

	m.persistChild(rec)
	select { // wake the watch so the fresh child attaches without the tick
	case m.nudge <- struct{}{}:
	default:
	}
}

// persistChild writes a child record through to the store, best effort.
func (m *Manager) persistChild(rec ChildRecord) {
	if m.childStore == nil || rec.ID == 0 {
		return
	}
	if err := m.childStore.UpdateChild(m.storeCtx, rec); err != nil {
		m.log.Warn("child record not persisted", "pid", rec.PID, "err", err)
	}
}

// publishChildEvent fans one lifecycle frame out to a session's viewers.
func (m *Manager) publishChildEvent(sessionID string, frame ChildFrame) {
	if a := m.route(sessionID); a != nil {
		a.hub.publishChild(frame)
	}
}

// StopSession ends a session: /exit through the control connection first,
// then SIGTERM and SIGKILL for children swarm spawned, external sessions end
// through /exit alone, since swarm never signals a process it did not spawn.
// ctx bounds only the control calls. Stopping an already-exited session
// succeeds quietly, no other path tears children down (KillOnExit excepted).
func (m *Manager) StopSession(ctx context.Context, sessionID string) (err error) {
	// a confirmed stop settles its chains, a refused one leaves them armed:
	// the pumps park first so no handoff races the stop itself
	paused := m.pauseChainsForSession(sessionID)
	defer func() {
		if err == nil {
			m.landPausedChains(paused, sessionID)
			return
		}
		m.resumePausedChains(paused)
	}()
	return m.stopSession(ctx, sessionID)
}

func (m *Manager) stopSession(ctx context.Context, sessionID string) error {
	a := m.route(sessionID)
	if a != nil && a.remote {
		upstreamErr, err := mailboxCall(ctx, a, func(reply chan error) actorMsg { return msgStop{reply: reply} })
		if err != nil {
			return err
		}
		if upstreamErr == nil {
			if m.awaitEnded(a, nil, 0, m.exitGrace+m.termGrace) {
				return nil
			}
			return fmt.Errorf("remote session did not exit after %s", stopLine)
		}
		err = upstreamErr
		var ce *ctl.Error
		if errors.As(err, &ce) {
			return err
		}
		return fmt.Errorf("remote session cannot be stopped: %w", err)
	}
	pid := 0
	m.mu.Lock()
	cp := m.childBySession[sessionID]
	// a recorded exit ends the child's story: the pid may answer for a process
	// that merely reused it, so the row is never a signal target
	if cp != nil && !cp.rec.ExitedAt.IsZero() {
		if a == nil {
			m.mu.Unlock()
			return nil
		}
		cp = nil
	}
	if cp != nil {
		pid = cp.rec.PID
		cp.stopping = true
	} else if a != nil {
		pid = a.status.Load().PID
	}
	m.mu.Unlock()
	if a == nil && cp == nil {
		return ErrUnknownSession
	}

	var exited bool
	if a != nil {
		err, _ := mailboxCall(ctx, a, func(reply chan error) actorMsg { return msgStop{reply: reply} })
		var ce *ctl.Error
		if errors.As(err, &ce) {
			return err // a coded refusal reaches the caller: a held seat is never displaced
		}
		if err != nil {
			m.log.Warn("stop: /exit failed", "session", sessionID, "err", err)
		} else {
			exited = true
		}
	}

	if cp == nil {
		if !exited {
			// the /exit reply can lose a select race against the session exiting on
			// that very line, so confirm the end before refusing: an already-exited
			// stop succeeds quietly
			if m.awaitEnded(a, nil, pid, m.exitGrace) {
				return nil
			}
			return fmt.Errorf("session %s cannot be stopped: its control connection is down"+
				" and it is not a swarm child", sessionID)
		}
		if m.awaitEnded(a, nil, pid, m.exitGrace+m.termGrace) {
			return nil
		}
		return fmt.Errorf("session %s did not exit after %s; it is not a swarm child,"+
			" so no signal was sent", sessionID, stopLine)
	}

	// the child may have died since its row was read and its pid been reused:
	// no signal may reach whatever holds the pid now
	if _, ok := m.liveChild(cp); !ok {
		m.log.Info("stop: pid no longer names the child, no signal sent",
			"session", sessionID, "pid", pid)
		m.markStopped(cp, "gone")
		return nil
	}

	grace := time.Duration(0) // no /exit landed: signals take over at once
	if exited {
		grace = m.exitGrace
	}
	if m.awaitEnded(a, cp, pid, grace) {
		m.markStopped(cp, "stopped by swarm")
		return nil
	}
	if !m.signalChild(cp, syscall.SIGTERM) {
		return nil
	}
	if m.awaitEnded(a, cp, pid, m.termGrace) {
		m.markStopped(cp, "stopped by swarm")
		return nil
	}
	if !m.signalChild(cp, syscall.SIGKILL) {
		return nil
	}
	if m.awaitEnded(a, cp, pid, killGrace) {
		m.markStopped(cp, "stopped by swarm")
		return nil
	}
	return fmt.Errorf("child %d outlived SIGKILL", pid)
}

// liveChild returns cp's record and whether it still names a process swarm
// spawned: no exit recorded, and a pid whose kernel start time agrees with the
// record's spawn stamp. A missing row, a recorded exit or a reused pid answer
// false, so none can take a signal.
func (m *Manager) liveChild(cp *childProc) (ChildRecord, bool) {
	if cp == nil {
		return ChildRecord{}, false
	}
	m.mu.Lock()
	rec := cp.rec
	m.mu.Unlock()
	return rec, rec.ExitedAt.IsZero() && stillOurs(rec.PID, rec.StartedAt)
}

// signalChild sends sig to the child's process group while its record still
// names a process swarm spawned, and reports whether it did. A recorded exit or
// a pid inherited by another process settles the row as gone instead, so no
// signal can reach a stranger.
func (m *Manager) signalChild(cp *childProc, sig syscall.Signal) bool {
	rec, ok := m.liveChild(cp)
	if !ok {
		m.log.Info("stop: pid no longer names the child, no signal sent",
			"session", rec.SessionID, "pid", rec.PID)
		m.markStopped(cp, "gone")
		return false
	}
	m.log.Info("stop: signaling", "session", rec.SessionID, "pid", rec.PID, "signal", sig.String())
	_ = signalGroup(rec.PID, sig)
	return true
}

// awaitEnded polls for the end of a session: a reaped child, an actor that
// saw session.exit, or a pid that provably died for children without a
// waitable handle.
func (m *Manager) awaitEnded(a *sessionActor, cp *childProc, pid int, within time.Duration) bool {
	timer := time.NewTimer(within)
	defer timer.Stop()
	for {
		if reaped(cp) || ((cp == nil || cp.adopted) && pidGone(pid)) {
			return true
		}
		if a != nil && a.status.Load().State == ChildExited {
			return true
		}
		select {
		case <-timer.C:
			return false
		case <-time.After(stopPollEvery):
		}
	}
}

// markStopped records the exit of an adopted child, whose process swarm
// cannot wait on, dropping the row instead when its actor proves the run
// empty. Spawned children record their own exit in reapChild.
func (m *Manager) markStopped(cp *childProc, note string) {
	if !cp.adopted {
		return
	}
	m.mu.Lock()
	if !cp.rec.ExitedAt.IsZero() {
		m.mu.Unlock()
		return
	}
	cp.rec.ExitedAt = time.Now()
	cp.rec.ExitNote = note
	rec := cp.rec
	m.mu.Unlock()
	m.settleChild(cp, rec)
}

// adopt loads persisted children at startup: running swarm children count as
// owned again so their seat is force-claimed when they serve, and ones whose
// pid is provably dead are marked exited. External rows only re-join the
// listing, with the same dead-pid marking. The marked rows return unpersisted,
// so startup records the loss before the exit marks land.
func (m *Manager) adopt(ctx context.Context) []ChildRecord {
	if m.childStore == nil {
		return nil
	}
	rows, err := m.childStore.Children(ctx)
	if err != nil {
		m.log.Warn("children re-adoption failed", "err", err)
		return nil
	}
	var lost []ChildRecord
	for _, rec := range rows {
		swarm := rec.spawnedBy() == SpawnedBySwarm
		running := rec.ExitedAt.IsZero()
		if running {
			// a swarm row must prove the pid is still the process it spawned,
			// an external row only needs a live pid: it is never signaled
			running = !pidGone(rec.PID)
			if swarm {
				running = stillOurs(rec.PID, rec.StartedAt)
			}
			if !running {
				rec.ExitedAt = time.Now()
				rec.ExitNote = "not running when the service started"
				rec.LogTail = readTail(rec.LogPath, tailLimit)
				lost = append(lost, rec)
				m.log.Info("child lost across restart", "pid", rec.PID, "session", rec.SessionID)
			} else if swarm {
				m.log.Info("re-adopted child", "pid", rec.PID, "session", rec.SessionID)
			}
		}
		m.mu.Lock()
		if swarm {
			// indexed for the listing, stop lookups and the seat policy
			cp := &childProc{rec: rec, adopted: running, exit: make(chan struct{})}
			m.children[rec.PID] = cp
			if rec.SessionID != "" {
				// the live row wins the session lookup, else stop reads the dead row
				cur, ok := m.childBySession[rec.SessionID]
				if !ok || (running && !cur.rec.ExitedAt.IsZero()) {
					m.childBySession[rec.SessionID] = cp
				}
			}
		} else if _, ok := m.externals[rec.PID]; !ok {
			m.externals[rec.PID] = rec // retained for the listing alone
		}
		m.mu.Unlock()
	}
	return lost
}

// persistLostChildren writes the exit marks adopt gave the dead rows, after
// the recovery record named the loss so a crash between the two never
// hides it.
func (m *Manager) persistLostChildren(lost []ChildRecord) {
	for _, rec := range lost {
		m.persistChild(rec)
	}
}

// reconcileAdopted marks re-adopted children exited once their pid provably
// died: no waitable handle exists, so only the watch notices. A run its actor
// proves empty drops its row instead. Called from the registry watch, whose
// cadence keeps this cheap.
func (m *Manager) reconcileAdopted() {
	m.mu.Lock()
	candidates := bulk.SliceFilter(func(cp *childProc) bool {
		// adopted cps have no reaper, so only the exited flag ends one
		return cp.adopted && cp.rec.ExitedAt.IsZero()
	}, bulk.MapValuesSlice(m.children))
	m.mu.Unlock()

	// the start-time probe can block, so it stays outside the lock
	lost := bulk.SliceFilter(func(cp *childProc) bool {
		return !stillOurs(cp.rec.PID, cp.rec.StartedAt)
	}, candidates)

	for _, cp := range lost {
		m.mu.Lock()
		if !cp.rec.ExitedAt.IsZero() { // a concurrent stop may have marked it
			m.mu.Unlock()
			continue
		}
		cp.rec.ExitedAt = time.Now()
		cp.rec.ExitNote = "gone"
		if cp.stopping { // the stop path claims the attribution
			cp.rec.ExitNote = "stopped by swarm"
		}
		rec := cp.rec
		m.mu.Unlock()
		m.settleChild(cp, rec)
		if rec.SessionID != "" {
			m.publishChildEvent(rec.SessionID, ChildFrame{
				Type: FrameChild, SessionID: rec.SessionID, State: ChildExited, Detail: rec.ExitNote,
			})
		}
		m.log.Info("adopted child gone", "pid", rec.PID, "session", rec.SessionID)
	}
}

// killChildren terminates every running child, used only when the operator
// asked the service to take its children down on exit.
func (m *Manager) killChildren() {
	m.mu.Lock()
	running := bulk.SliceFilter(func(cp *childProc) bool { return cp.rec.ExitedAt.IsZero() },
		bulk.MapValuesSlice(m.children))
	m.mu.Unlock()
	// the start-time probe can block, so it stays outside the lock
	pids := m.signalLive(running, syscall.SIGTERM)
	if len(pids) == 0 {
		return
	}
	m.log.Info("terminating children on shutdown", "count", len(pids))
	if !pidsGone(pids, m.termGrace) {
		m.signalLive(running, syscall.SIGKILL) // a pid may have been reused meanwhile
		pidsGone(pids, killGrace)
	}
}

// signalLive sends sig to every child's process group whose record still
// names a process swarm spawned, and returns the pids it signaled. A recorded
// exit or a reused pid skips the child, so no signal reaches a stranger.
func (m *Manager) signalLive(cps []*childProc, sig syscall.Signal) []int {
	var pids []int
	for _, cp := range cps {
		rec, ok := m.liveChild(cp)
		if !ok {
			continue
		}
		if signalGroup(rec.PID, sig) == nil {
			pids = append(pids, rec.PID)
		}
	}
	return pids
}

// pidsGone waits until every pid stops answering, bounded.
func pidsGone(pids []int, within time.Duration) bool {
	deadline := time.NewTimer(within)
	defer deadline.Stop()
	for {
		pids = bulk.SliceFilter(func(pid int) bool { return !pidGone(pid) }, pids)
		if len(pids) == 0 {
			return true
		}
		select {
		case <-deadline.C:
			return false
		case <-time.After(stopPollEvery):
		}
	}
}

// readTail returns the last n bytes of a child log, for failure hints.
func readTail(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err == nil && fi.Size() > n {
		if _, err := f.Seek(-n, io.SeekEnd); err != nil {
			return ""
		}
	}
	buf, err := io.ReadAll(io.LimitReader(f, n))
	if err != nil {
		return ""
	}
	return strings.TrimLeft(string(buf), "\n")
}

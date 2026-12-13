package sched

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jentfoo/ajent-swarm/pkg/fleet"
	"github.com/jentfoo/ajent-swarm/pkg/store"
	"github.com/jentfoo/ajent/pkg/ctl"
)

// Run execution tuning. The submit window covers a session that is still
// starting and a resumed one whose old dialog is about to clear, a refusal
// after it records the failure instead of hanging.
const (
	framesQueue = 256
	maxRunError = 8 << 10 // launch failures carry log tails, keep rows bounded

	triggerCommandTimeout = 5 * time.Minute  // a hung gate cannot wedge the loop
	triggerOutputMax      = 4 << 10          // gate output prepended to the prompt
	stopCallWait          = 30 * time.Second // teardown bound: Stop never hangs on a wedged runner
)

// maxGateNote bounds the exit detail inside a skip reason.
const maxGateNote = 200

// Retry cadences are vars so tests can shrink them below their production
// values while keeping the retry structure intact.
var (
	submitWait     = 15 * time.Second
	submitEvery    = 500 * time.Millisecond
	resubscribeGap = 250 * time.Millisecond

	// timeoutUnit converts a job's configured minutes, shrunk by tests too.
	timeoutUnit = time.Minute
)

// idleWindow is how long a provider must have seen no agent activity before
// a run-when-idle job on it may fire. A var so tests can shrink it.
var idleWindow = 10 * time.Minute

// queuedIdleWindow is how long a provider must have been quiet before one of
// the Queue action's queued prompts may fire: the same window the park queue
// uses, unlike scheduled run-when-idle jobs' longer fleet hold. A var so
// tests can shrink it.
var queuedIdleWindow = time.Minute

// jobIdleWindow names how long a job's provider must be quiet before it may
// fire: queued prompts wait out the park window, scheduled run-when-idle
// jobs the longer fleet hold.
func jobIdleWindow(j store.Job) time.Duration {
	if j.Queued {
		return queuedIdleWindow
	}
	return idleWindow
}

// Runner is the fleet surface every run goes through: spawn (or resume) a
// serve session, drive it over the control socket and watch its stream. A
// zero ProviderBusyAt reports a provider with no known agent activity.
// ClaimRelease hands out a provider's idle points one release at a time,
// NoteRelease marks releases that did not gate on idleness, and both surface
// through ProviderBusyAt until the released turn reports facts of its own.
type Runner interface {
	Launch(ctx context.Context, req fleet.LaunchRequest) (fleet.LaunchResult, error)
	Submit(ctx context.Context, sessionID string, params ctl.SubmitParams) error
	ToolsSet(ctx context.Context, sessionID string, names []string) (ctl.ToolsSetResult, error)
	SetTitle(ctx context.Context, sessionID, title string) error
	StopSession(ctx context.Context, sessionID string) error
	Subscribe(sessionID string, deliver func([]byte), onDrop func()) (*fleet.Subscription, error)
	Unsubscribe(sub *fleet.Subscription)
	Resync(sub *fleet.Subscription) // re-pushes one subscription's init
	ProviderBusyAt(provider string) time.Time
	ClaimRelease(provider string, window time.Duration) bool
	NoteRelease(provider string)
}

// The manager satisfies the runner surface.
var _ Runner = (*fleet.Manager)(nil)

// execute drives one claimed run to its terminal row, tearing the session
// down afterwards unless keep_alive says otherwise. Runs detached from callers
// so a slow launch never blocks the trigger loop.
func (s *Scheduler) execute(run store.Run, j store.Job) {
	defer s.wg.Done()

	ctx := s.baseCtx

	prompt := j.Prompt
	if gate := strings.TrimSpace(j.TriggerCommand); gate != "" {
		out, code, err := runTriggerCommand(ctx, strings.TrimSpace(j.Workspace), gate)
		passed, why := gatePassed(j.TriggerOn, code, err)
		if !passed { // the schedule already advanced, history records the veto
			s.finish(run, j, store.RunSkipped, why)
			return
		}
		if prompt != "" {
			prompt = prependGateOutput(gate, code, out, prompt)
		}
	}

	// scheduled runs never join a directory group: their workspace repeats
	// across runs, and one job's directory may host several unrelated jobs
	var noAutoGroup bool
	req := fleet.LaunchRequest{
		Workspace:     j.Workspace,
		Mode:          fleet.LaunchMode(j.SpawnMode),
		Target:        j.SessionTarget,
		Model:         j.Model,
		Permission:    j.Permission,
		CommandPrefix: j.CommandPrefix,
		AutoGroup:     &noAutoGroup,
	}
	res, err := s.runner.Launch(ctx, req)
	if err != nil {
		s.finish(run, j, store.RunFailed, err.Error())
		return
	}
	s.runner.NoteRelease(fleet.ProviderOf(j.Model)) // the launched turn is provider activity until facts land
	run.SessionID = res.SessionID
	run.Prompt = prompt // the gate's output rides the stored row too
	if err := s.store.UpdateRun(s.ctx, run); err != nil {
		s.log.Warn("run session not persisted", "run", run.ID, "err", err)
	}
	s.titleFromJob(ctx, req.Mode, run.SessionID, j)

	// tools.set is free before any prompt lands, refusal fails the run
	if j.ToolsCustom {
		// unknown names drop upstream, widen-only sessions keep extras
		err := s.controlRetry(ctx, "tools", func() error {
			_, err := s.runner.ToolsSet(ctx, run.SessionID, parseToolList(j.Tools))
			return err
		})
		if err != nil {
			s.finish(run, j, store.RunFailed, err.Error())
			return
		}
	}

	if prompt == "" { // a launcher job: serving is the whole deliverable
		s.finish(run, j, store.RunOK, "")
		return
	}

	frames := make(chan []byte, framesQueue)
	resync := make(chan struct{}, 1)
	watching := make(chan struct{})
	go s.pump(res.SessionID, frames, resync, watching)
	defer close(watching)

	// the prompt carries its synthetic pendingId, matching the stream watcher
	err = s.controlRetry(ctx, "submit", func() error {
		return s.runner.Submit(ctx, run.SessionID, ctl.SubmitParams{
			Line:      run.Prompt,
			PendingID: pendingID(run),
		})
	})
	var uncertain string
	if err != nil {
		if !outcomeOpen(err) {
			s.finish(run, j, store.RunFailed, err.Error())
			return
		}
		// the link died around the call: a resend could run the prompt twice, so
		// the stream alone settles whether the child took it
		uncertain = err.Error()
	}

	status := s.awaitSettled(run, j, frames, resync, uncertain)
	s.finish(run, j, status.status, status.err)
}

// frameSink is one subscription's handoff into the watcher's frame channel.
// Once retired it refuses every frame, so nothing from a replaced subscription
// lands behind its replacement's greeting.
type frameSink struct {
	mu   sync.Mutex
	out  chan<- []byte
	live bool
}

// deliver offers one frame to the watcher: a retired sink or a full channel
// drops it, the sender never blocks.
func (f *frameSink) deliver(b []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.live {
		return
	}
	select {
	case f.out <- b:
	default:
	}
}

// retire closes the handoff, later frames offered here go nowhere.
func (f *frameSink) retire() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.live = false
}

// pump keeps one live subscription on the session's stream for as long as
// watching lasts: it re-subscribes after an overflow drop, retries while no
// actor tracks the session yet, and answers each resync request by re-pulling
// the subscription's init. Drops need no signal, because every fresh
// subscription greets with a reconciling init.
func (s *Scheduler) pump(sessionID string, out chan<- []byte,
	resync <-chan struct{}, done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		default:
		}

		sink := &frameSink{out: out, live: true}
		dropped := make(chan struct{}, 1)
		sub, err := s.runner.Subscribe(sessionID, sink.deliver, func() {
			select {
			case dropped <- struct{}{}:
			default:
			}
		})
		if err != nil {
			select {
			case <-done:
				return
			case <-time.After(resubscribeGap):
			}
			continue
		}

		var replaced bool
		for !replaced {
			select {
			case <-done:
				sink.retire()
				s.runner.Unsubscribe(sub)
				return
			case <-dropped: // the queue overflowed, rebuild on a fresh subscription
				sink.retire()
				s.runner.Unsubscribe(sub)
				replaced = true
			case <-resync: // held state may have missed events, pull a fresh init
				s.runner.Resync(sub)
			}
		}
	}
}

// controlRetry drives one launch-time control call through the bounded retry
// window: a still-starting session refuses briefly, so retriable refusals wait
// theirs out while real rejections fail at once. A refusal after the window
// lands in history instead of hanging.
func (s *Scheduler) controlRetry(ctx context.Context, verb string, call func() error) error {
	deadline := time.Now().Add(submitWait)
	var last error
	for {
		err := call()
		if err == nil {
			return nil
		}
		last = err

		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("%s cancelled: %w", verb, ctx.Err())
		case time.Now().After(deadline):
			return fmt.Errorf("%s refused after retrying for %s: %w",
				verb, submitWait, last)
		case retriable(err):
			select { // brief pause between attempts
			case <-ctx.Done():
				return fmt.Errorf("%s cancelled: %w", verb, ctx.Err())
			case <-time.After(submitEvery):
			}
		default:
			return fmt.Errorf("%s refused: %w", verb, err)
		}
	}
}

// titleFromJob labels a freshly launched session with the job's name, so its
// listings read as the job before any prompt lands. Only new sessions take
// the label, resumed ones carry their own history and titles stay put.
func (s *Scheduler) titleFromJob(ctx context.Context, mode fleet.LaunchMode,
	sessionID string, j store.Job) {
	// an unset spawn mode launches fresh, matching LaunchRequest normalization
	if strings.TrimSpace(j.Name) == "" ||
		(mode != fleet.LaunchNew && mode != "") {
		return
	}
	// best effort: a failed write only logs, titling never gates the run
	if err := s.runner.SetTitle(ctx, sessionID, j.Name); err != nil {
		s.log.Warn("run session not titled", "job", j.ID,
			"session", sessionID, "err", err)
	}
}

// retriable reports whether one submit refusal may clear on its own: a session
// that is still starting or reconnecting, and a queue worth retrying.
func retriable(err error) bool {
	if errors.Is(err, fleet.ErrUnknownSession) {
		return true // the actor has not attached yet
	}
	var ce *ctl.Error
	if !errors.As(err, &ce) {
		return false
	}
	switch ce.Code {
	case ctl.CodeUnavailable, ctl.CodeBusy:
		return true
	default:
		return false
	}
}

// outcomeOpen reports whether a failed submit may still have landed: the link
// died around the call, so the child's answer never arrived and only the stream
// can tell whether it took the prompt. A coded refusal, a session nobody tracks
// yet and a shutdown are definite answers.
func outcomeOpen(err error) bool {
	var ce *ctl.Error
	switch {
	case errors.As(err, &ce), errors.Is(err, fleet.ErrUnknownSession):
		return false
	case errors.Is(err, context.Canceled):
		return false
	}
	return true
}

// watchState is the run watcher's reconciled view of one session, kept in step
// with the TS session store: an init replaces the derived facts and resets the
// watermark, events apply only above it.
type watchState struct {
	pid string // the run's pendingId
	seq uint64 // last applied event number, everything at or below is dropped

	landed   bool // a committed entry carries our pendingId in its queueIds
	queued   bool // our pendingId sits in the queue, taken but not committed yet
	idle     bool // the session's rest state, counted once the prompt landed
	dialogs  int  // open dialogs from the latest init, tracked by events since
	awaiting bool // awaiting_input recorded on the run row
	stopped  bool // the session ended, a gone one may still get a replacement
	exited   bool // it exited cleanly, which completes a landed prompt
	degraded bool // the child lost its link since the last init
}

// outcome is a terminal watcher conclusion, an empty status keeps waiting.
type outcome struct {
	status string
	err    string
}

// apply folds one raw stream frame into the state, reporting any terminal
// conclusion it implies. persist records transient status flips on the run
// row, resync asks for a fresh init whenever the stream's continuity broke and
// held state may have missed events.
func (w *watchState) apply(raw []byte, persist func(status string), resync func()) outcome {
	var head struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &head) != nil {
		return outcome{}
	}

	switch head.Type {
	case fleet.FrameInit:
		var f fleet.InitFrame
		if err := json.Unmarshal(raw, &f); err == nil {
			w.applyInit(f)
		}

	case fleet.FrameEvent:
		var f fleet.EventFrame
		if err := json.Unmarshal(raw, &f); err == nil {
			return w.applyEvent(f.Event, persist)
		}

	case fleet.FrameChild:
		var f fleet.ChildFrame
		if err := json.Unmarshal(raw, &f); err == nil {
			w.applyChild(f.State, resync)
		}
	}

	return w.settle(persist)
}

// applyInit replaces the derived view with one init's snapshot and entry
// tail, resetting the watermark: an instance renumbers seq from one.
func (w *watchState) applyInit(f fleet.InitFrame) {
	w.seq = 0
	w.degraded = false
	w.dialogs = len(f.State.Interactions)
	// fold in order: a late subscriber's landing lives only in the entry tail,
	// and landing feeds idle below. Sticky: a short tail never un-commits it.
	if slices.ContainsFunc(f.Entries, func(e ctl.Entry) bool { return landsEntry(e, w.pid) }) {
		w.landed = true
	}
	w.queued = slices.ContainsFunc(f.State.QueuedRows, func(r ctl.QueueRow) bool { return r.ID == w.pid })
	w.idle = w.landed && f.State.Idle
}

// applyChild folds one swarm lifecycle transition. A redial greets held
// subscribers with nothing, so a child back online after a gap asks for the
// snapshot a resync carries.
func (w *watchState) applyChild(state string, resync func()) {
	switch state {
	case fleet.ChildReconnecting:
		w.degraded = true
	case fleet.ChildOnline:
		if w.degraded {
			resync()
		}
	case fleet.ChildExited:
		w.stopped, w.exited = true, true
	case fleet.ChildGone:
		w.stopped = true
	}
}

// applyEvent folds one upstream event into the state. Events at or below the
// watermark drop, a replayed frame never counts twice.
func (w *watchState) applyEvent(ev ctl.Event, persist func(string)) outcome {
	if ev.Seq <= w.seq {
		return outcome{}
	}
	w.seq = ev.Seq

	switch ev.Name {
	case ctl.EventEntryAppend:
		var d ctl.EntryData
		if err := ev.Decode(&d); err == nil && landsEntry(d.Entry, w.pid) {
			w.landed = true
		}

	case ctl.EventQueued: // a full replacement: our row may sit in it uncommitted
		var d ctl.QueuedData
		if err := ev.Decode(&d); err == nil {
			w.queued = slices.ContainsFunc(d.Rows, func(r ctl.QueueRow) bool { return r.ID == w.pid })
		}

	case ctl.EventQueueDropped: // the prompt left the queue without committing
		if !w.landed {
			var d ctl.QueueDroppedData
			if err := ev.Decode(&d); err == nil &&
				slices.ContainsFunc(d.Rows, func(r ctl.QueueRow) bool { return r.ID == w.pid }) {
				return outcome{store.RunFailed,
					fmt.Sprintf("prompt dropped before it ran (cause %s)", orNone(d.Cause))}
			}
		}

	case ctl.EventInteractionPending:
		w.dialogs++

	case ctl.EventInteractionSettled:
		if w.dialogs > 0 {
			w.dialogs--
		}

	case ctl.EventIdle:
		var d ctl.IdleData
		if err := ev.Decode(&d); err == nil {
			w.idle = w.landed && d.Idle // the rest state counts once the prompt landed
		}

	case ctl.EventSessionExit: // always the last event before close
		var d ctl.SessionExitData
		_ = ev.Decode(&d)
		if w.landed { // the prompt's work happened, a clean end completes it
			return outcome{store.RunOK, ""}
		}
		return outcome{store.RunFailed,
			"session exited before the run settled: " + orNone(d.Reason)}
	}

	return w.settle(persist)
}

// taken reports whether the child accepted the prompt: committed, or waiting
// in its queue behind the running turn.
func (w *watchState) taken() bool { return w.landed || w.queued }

// settle derives transient status flips and any terminal conclusion from the
// reconciled state.
func (w *watchState) settle(persist func(status string)) outcome {
	switch {
	case w.stopped && !w.landed:
		return outcome{store.RunFailed, "session ended before it accepted the prompt"}
	case w.exited: // the session.exit event's rule: a landed prompt's clean end completes it
		return outcome{store.RunOK, ""}
	case w.dialogs > 0 && !w.awaiting: // parked at a tool barrier or question
		w.awaiting = true
		persist(store.RunAwaitingInput)
	case w.dialogs == 0 && w.awaiting:
		w.awaiting = false
		persist(store.RunRunning)
	}
	if w.landed && w.idle && w.dialogs == 0 {
		return outcome{store.RunOK, ""}
	}
	return outcome{}
}

// runBudget resolves a job's watch duration in minutes, zero watches unbounded.
func runBudget(minutes int) (time.Duration, bool) {
	if minutes <= 0 { // validation rejects negatives, but old rows may hold them
		return 0, false
	}
	return time.Duration(minutes) * timeoutUnit, true
}

// awaitSettled consumes the run's stream until it concludes or its bounded
// timeout lands. The watcher's requests for a fresh init flow out through
// resync to the pump. The budget runs from the row's start, so launch time
// counts, a job with no timeout watches unbounded. An uncertain submit, whose
// answer was lost with the link, keeps watching until the stream shows the
// prompt taken and records the submit failure once the submit window closes
// without it.
func (s *Scheduler) awaitSettled(run store.Run, j store.Job, frames <-chan []byte,
	resync chan<- struct{}, uncertain string) outcome {
	w := &watchState{pid: pendingID(run)}
	persist := func(status string) {
		run.Status = status
		if err := s.store.UpdateRun(s.ctx, run); err != nil {
			s.log.Warn("run status not persisted", "run", run.ID, "err", err)
		}
	}
	requestResync := func() {
		select {
		case resync <- struct{}{}:
		default: // one pending request covers every frame until the pump catches up
		}
	}

	var unanswered <-chan time.Time
	if uncertain != "" {
		timer := time.NewTimer(submitWait)
		defer timer.Stop()
		unanswered = timer.C
	}

	var timedOut <-chan time.Time
	if budget, ok := runBudget(j.TimeoutMinutes); ok {
		timer := time.NewTimer(time.Until(run.StartedAt.Add(budget)))
		defer timer.Stop()
		timedOut = timer.C
	}

	for {
		select {
		case <-unanswered:
			return outcome{store.RunFailed, uncertain}

		case <-timedOut:
			return outcome{store.RunTimeout, w.timeoutNote()}

		case <-s.baseCtx.Done():
			return outcome{store.RunFailed, interruptedNote}

		case raw := <-frames:
			if o := w.apply(raw, persist, requestResync); o.status != "" {
				return o
			}
			if unanswered != nil && w.taken() {
				unanswered = nil // the child took the prompt, the run watches on
			}
		}
	}
}

// timeoutNote explains what the run was doing when its budget ran out.
func (w *watchState) timeoutNote() string {
	if w.dialogs > 0 || w.awaiting {
		return "parked at an open dialog until the timeout"
	}
	switch {
	case !w.taken():
		return "session never accepted the prompt before the timeout"
	case w.queued: // taken, but still waiting behind a running turn
		return "prompt stayed queued without committing before the timeout"
	default:
		return "prompt did not settle before the timeout"
	}
}

// landsEntry reports whether one committed entry is our prompt's landing.
func landsEntry(e ctl.Entry, pid string) bool {
	if e.Type != "message" || len(e.Data) == 0 {
		return false
	}
	var data struct {
		QueueIDs []string `json:"queueIds"`
	}
	if json.Unmarshal(e.Data, &data) != nil {
		return false
	}
	return slices.Contains(data.QueueIDs, pid)
}

// orNone renders an empty free-form reason as a word instead of nothing.
func orNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "no reason given"
	}
	return s
}

// finish records the terminal status, then tears the session down unless the
// job keeps it alive. A queued job's row goes once its outcome is recorded,
// the keep/stop decision reads the stored row first so KeepAlive still wins.
// Bookkeeping detaches from shutdown cancellation so a stopping service still
// writes what it knows.
func (s *Scheduler) finish(run store.Run, j store.Job, status string, note string) {
	fin := time.Now()
	run.Status = status
	run.FinishedAt = &fin
	run.Error = clipRunes(note, maxRunError)
	if err := s.store.UpdateRun(s.ctx, run); err != nil {
		s.log.Warn("run outcome not persisted", "run", run.ID, "err", err)
	}
	s.log.Info("run finished", "job", j.ID, "session", run.SessionID,
		"status", status)

	stop := s.stopAfter(run)
	if j.Queued {
		s.dropQueuedJob(j.ID)
	}
	if !stop {
		return
	}
	stopCtx, cancel := context.WithTimeout(s.ctx, stopCallWait)
	defer cancel()
	if err := s.runner.StopSession(stopCtx, run.SessionID); err != nil {
		s.log.Warn("run session could not be stopped", "session",
			run.SessionID, "err", err)
	}
}

// dropQueuedJob removes a queued row whose run reached a terminal outcome,
// a concurrent drop (a user deleting it mid-run) is fine. DeleteJob unlinks
// its runs, so history rows read as ad-hoc manual runs afterwards.
func (s *Scheduler) dropQueuedJob(id int64) {
	if err := s.store.DeleteJob(s.ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Warn("queued job not removed", "job", id, "err", err)
	}
}

// stopAfter reports whether a finished run tears its session down: only runs
// that launched one, for jobs without keep-alive (or whose job went away).
func (s *Scheduler) stopAfter(run store.Run) bool {
	if run.JobID == nil || run.SessionID == "" {
		return false // nothing spawned, nothing to tear down
	}
	j, err := s.store.JobByID(s.ctx, *run.JobID)
	if err != nil {
		return true // a deleted job's session is nobody's to keep alive
	}
	return !j.KeepAlive
}

// runTriggerCommand executes one gate under sh -c with a bounded wait,
// returning its combined output and exit code, an interrupted context or a
// timeout reports the Go error instead. The empty dir inherits swarm's cwd.
func runTriggerCommand(ctx context.Context, dir, command string) (string, int, error) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), triggerCommandTimeout)
	defer cancel()

	cmd := exec.CommandContext(rctx, "sh", "-c", command)
	if dir != "" { // an optional/legacy empty workspace keeps the inherit
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		return string(out), code, err
	}
	return string(out), 0, nil
}

// gatePassed compares one gate outcome with the job's chosen policy. A veto
// carries the reason history records.
func gatePassed(policy string, code int, err error) (bool, string) {
	if err != nil && code < 0 { // never exited: cancelled or timed out
		return false, fmt.Sprintf("skipped: trigger command did not finish (%v)", err)
	}
	succeeded := err == nil && code == 0
	switch policy {
	case store.TriggerOnError:
		if succeeded {
			return false, "skipped: trigger command exited 0, the job runs on failure only"
		}
		return true, ""
	default: // success, including stored rows from before the field existed
		if !succeeded {
			var msg string // empty when the command failed without an error
			if err != nil {
				msg = err.Error()
			}
			detail := orNone(strings.TrimSpace(clipRunes(msg, maxGateNote)))
			return false, fmt.Sprintf("skipped: trigger command exited %d (%s)", code, detail)
		}
		return true, ""
	}
}

// prependGateOutput folds the gate's output ahead of the prompt, so the
// session sees what its pre-run command printed before it starts.
func prependGateOutput(command string, code int, out, prompt string) string {
	outcome := "succeeded"
	if code != 0 {
		outcome = fmt.Sprintf("failed with exit %d", code)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Pre-run command `%s` %s; its output:\n\n", command, outcome)
	b.WriteString(clipRunes(strings.TrimRight(out, "\n"), triggerOutputMax))
	b.WriteString("\n\n---\n\n")
	b.WriteString(prompt)
	return b.String()
}

// clipRunes bounds s to at most n runes.
func clipRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

// pendingID is the synthetic correlation every fire derives from its run id,
// so queue rows and committed entries resolve deterministically.
func pendingID(run store.Run) string {
	return fmt.Sprintf("run-%d", run.ID)
}

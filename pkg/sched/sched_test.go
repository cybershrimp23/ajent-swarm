package sched

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent-swarm/pkg/fleet"
	"github.com/jentfoo/ajent-swarm/pkg/store"
	"github.com/jentfoo/ajent/pkg/ctl"
)

// fakeRunner scripts the fleet surface: launches return a fixed session,
// submits may fail before succeeding, and tests push stream frames by hand.
type fakeRunner struct {
	mu        sync.Mutex
	launches  []fleet.LaunchRequest
	submits   []ctl.SubmitParams
	toolsSets [][]string // names per ToolsSet call, in order
	ops       []string   // verb log across calls: "tools", "submit"
	stopped   []string
	titles    map[string]string // last title written per session id
	subs      []fakeSub         // every subscription served, oldest first
	resyncs   int               // Resync calls served

	launchErr      error                // Launch fails with this when set
	sessionID      string               // session id Launch returns
	submitFailN    int                  // the first N submits fail as unavailable
	submitErr      error                // every later submit fails with this, uncoded like a lost link
	submitErrLands bool                 // with submitErr: the child took the prompt before the link died
	toolsSetErr    error                // ToolsSet fails with this when set
	titleErr       error                // SetTitle fails with this when set
	blockLaunch    chan struct{}        // set: Launch blocks until closed, per call
	busyAt         map[string]time.Time // provider -> scripted activity moment
	floors         map[string]time.Time // release floors, folded into busy at
}

// fakeSub is one subscription the fake served: tests drive its sink and drop
// signal by hand.
type fakeSub struct {
	deliver func([]byte)
	onDrop  func()
}

// The fake satisfies the runner surface.
var _ Runner = (*fakeRunner)(nil)

// sharesGate reports whether a fact keyed by one provider applies to
// another's gate.
func sharesGate(key, provider string) bool {
	return key == "" || provider == "" || key == provider
}

// setBusy scripts one provider's activity moment for the idle gates. The
// empty provider scripts an unattributed fleet-wide fact.
func (f *fakeRunner) setBusy(provider string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.busyAt == nil {
		f.busyAt = make(map[string]time.Time)
	}
	f.busyAt[provider] = at
}

// ProviderBusyAt answers with the scripted activity moment for one provider,
// releases included. An unscripted provider reads quiet.
func (f *fakeRunner) ProviderBusyAt(provider string) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	var last time.Time
	for p, at := range f.busyAt {
		if sharesGate(p, provider) && at.After(last) {
			last = at
		}
	}
	for p, floor := range f.floors {
		if sharesGate(p, provider) && floor.After(last) {
			last = floor
		}
	}
	return last
}

// ClaimRelease mirrors the manager's one-release-per-idle-point gate.
func (f *fakeRunner) ClaimRelease(provider string, window time.Duration) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	for p, floor := range f.floors {
		if sharesGate(p, provider) && now.Sub(floor) < window {
			return false
		}
	}
	if f.floors == nil {
		f.floors = make(map[string]time.Time)
	}
	f.floors[provider] = now
	return true
}

// NoteRelease records a release that did not gate on idleness.
func (f *fakeRunner) NoteRelease(provider string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.floors == nil {
		f.floors = make(map[string]time.Time)
	}
	if now := time.Now(); now.After(f.floors[provider]) {
		f.floors[provider] = now
	}
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{sessionID: "01RUNFAKESESSION00"}
}

func (f *fakeRunner) Launch(ctx context.Context, req fleet.LaunchRequest) (fleet.LaunchResult, error) {
	f.mu.Lock()
	f.launches = append(f.launches, req)
	gate := f.blockLaunch
	f.mu.Unlock()

	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done(): // cleanup closed the gate or canceled the run
		}
	}
	if f.launchErr != nil {
		return fleet.LaunchResult{}, f.launchErr
	}
	return fleet.LaunchResult{SessionID: f.sessionID}, nil
}

func (f *fakeRunner) Submit(_ context.Context, _ string, params ctl.SubmitParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if n := len(f.submits); n < f.submitFailN {
		f.submits = append(f.submits, params)
		return ctl.Errf(ctl.CodeUnavailable, "session is still starting")
	}
	f.submits = append(f.submits, params)
	if f.submitErr != nil {
		if f.submitErrLands {
			f.deliverToWatcher()
		}
		return f.submitErr
	}
	f.ops = append(f.ops, "submit")
	f.deliverToWatcher()
	return nil
}

// ToolsSet records the requested set, toolsSetErr scripts a refusal.
func (f *fakeRunner) ToolsSet(_ context.Context, _ string,
	names []string) (ctl.ToolsSetResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.toolsSets = append(f.toolsSets, slices.Clone(names))
	f.ops = append(f.ops, "tools")
	return ctl.ToolsSetResult{}, f.toolsSetErr
}

// SetTitle records the last title written per session, titleErr scripts a
// failed write.
func (f *fakeRunner) SetTitle(_ context.Context, sessionID, title string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.titles == nil {
		f.titles = make(map[string]string)
	}
	f.titles[sessionID] = title
	return f.titleErr
}

// deliverToWatcher plays the landing sequence a real ajent emits after a
// submit: the committed entry carrying our pendingId, then idle. It sinks into
// the newest subscription, mu must be held.
func (f *fakeRunner) deliverToWatcher() {
	if len(f.subs) == 0 {
		return
	}
	deliver := f.subs[len(f.subs)-1].deliver
	pid := f.submits[len(f.submits)-1].PendingID
	go func() {
		deliver(landingFrame(pid))
		deliver(idleFrame())
	}()
}

func (f *fakeRunner) StopSession(_ context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, sessionID)
	return nil
}

func (f *fakeRunner) Subscribe(_ string, deliver func([]byte), onDrop func()) (*fleet.Subscription, error) {
	f.mu.Lock()
	sub := fakeSub{deliver: deliver, onDrop: onDrop}
	f.subs = append(f.subs, sub)
	pid, submitted := f.landingLocked()
	f.mu.Unlock()

	// model the reconciling greeting: a landing that committed before this
	// subscription attached still reaches the watcher through its init
	if submitted {
		go sub.deliver(greeting(f.sessionID, pid))
	}
	return nil, nil // a fake needs no real subscription handle
}

func (f *fakeRunner) Unsubscribe(*fleet.Subscription) {}

// Resync re-greets the newest subscription the way the manager re-pushes its
// init, carrying whatever landing already committed.
func (f *fakeRunner) Resync(*fleet.Subscription) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resyncs++
	pid, submitted := f.landingLocked()
	if submitted && len(f.subs) > 0 {
		go f.subs[len(f.subs)-1].deliver(greeting(f.sessionID, pid))
	}
}

// landingLocked reports the prompt a greeting reconciles, the latest submit's
// pendingId. mu must be held.
func (f *fakeRunner) landingLocked() (string, bool) {
	if len(f.submits) == 0 || (f.submitErr != nil && !f.submitErrLands) {
		return "", false // nothing reached the session
	}
	return f.submits[len(f.submits)-1].PendingID, true
}

// greeting is the init a fresh or resynced subscription is greeted with: a
// prompt that already went out reads as landed and idle in the snapshot.
func greeting(sessionID, pid string) []byte {
	return mustJSON(fleet.InitFrame{Type: fleet.FrameInit, SessionID: sessionID,
		State:   fleet.SessionState{State: ctl.State{Idle: true}},
		Entries: []ctl.Entry{landingEntry(pid)}})
}

// mustJSON encodes v, only unreachable types fail.
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic("sched: encode " + err.Error())
	}
	return b
}

// noRefireWindow is how long double-fire assertions watch for a stray run.
const noRefireWindow = 60 * time.Millisecond

// settleWindow bounds load-sensitive waits: every condition here arrives via
// an event-driven pipeline with its own retries, so the ceiling only needs
// headroom for slow scheduling and sqlite writes on a starved machine.
const settleWindow = 15 * time.Second

// testHarness wires one scheduler over a temp store with tight timings.
type testHarness struct {
	t      *testing.T
	sched  *Scheduler
	runner *fakeRunner
	store  *store.Store
	dir    string // real workspace directory jobs can point at
}

func newHarness(t *testing.T, mutate func(*Options)) *testHarness {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), store.FileName))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	runner := newFakeRunner()
	opts := Options{
		Log:    testLogger(),
		Store:  st,
		Runner: runner,
		Tick:   20 * time.Millisecond,
	}
	if mutate != nil {
		mutate(&opts)
	}
	return &testHarness{t: t, sched: New(opts), runner: runner, store: st, dir: t.TempDir()}
}

// start runs the scheduler for the test's duration.
func (h *testHarness) start(ctx context.Context) {
	h.sched.Start(ctx)
	h.t.Cleanup(h.sched.Stop)
}

// newHarnessWithRunner builds the harness over a caller-supplied runner, so
// tests can splice real fleet plumbing in behind a faked launch.
func newHarnessWithRunner(t *testing.T, runner Runner, mutate func(*Options)) *testHarness {
	t.Helper()
	return newHarness(t, func(o *Options) {
		o.Runner = runner
		if mutate != nil {
			mutate(o)
		}
	})
}

// addJob inserts one due interval job and returns its id.
func (h *testHarness) addJob(name string, mutate func(*store.Job)) int64 {
	h.t.Helper()
	j := store.Job{
		Name:            name,
		Workspace:       h.dir,
		Enabled:         true,
		ScheduleKind:    store.ScheduleInterval,
		IntervalSeconds: 1, // the smallest cadence seconds allow
		OnMissed:        store.MissSkip,
		Overlap:         store.OverlapRun,
		CreatedAt:       time.Now(),
	}
	if mutate != nil {
		mutate(&j)
	}
	id, err := h.store.CreateJob(h.t.Context(), j)
	require.NoError(h.t, err)
	return id
}

// addQueuedJob inserts one queued one-shot due at once, the exact row shape
// the queue endpoint stores, and returns its id.
func (h *testHarness) addQueuedJob(name, prompt string) int64 {
	h.t.Helper()
	return h.addJob(name, func(j *store.Job) {
		j.Queued = true
		j.ScheduleKind = store.ScheduleOnce
		j.Prompt = prompt
		j.KeepAlive = true
		j.RunWhenIdle = true
		slot := time.Now().Add(10 * time.Millisecond)
		j.NextRunAt = &slot
	})
}

// runRows lists the runs recorded so far for one job.
func (h *testHarness) runRows(jobID int64) []store.Run {
	h.t.Helper()
	rows, err := h.store.Runs(h.t.Context(), jobID, 100)
	require.NoError(h.t, err)
	return rows
}

// waitForRun polls until one run of the job reached a terminal status.
func (h *testHarness) waitForRun(jobID int64, status string) store.Run {
	h.t.Helper()
	var hit store.Run
	require.Eventually(h.t, func() bool {
		for _, r := range h.runRows(jobID) {
			if r.Status == status {
				hit = r
				return true
			}
		}
		return false
	}, settleWindow, 10*time.Millisecond)
	return hit
}

// jobByID re-reads one job row.
func (h *testHarness) jobByID(id int64) store.Job {
	h.t.Helper()
	j, err := h.store.JobByID(h.t.Context(), id)
	require.NoError(h.t, err)
	return j
}

// submittedPrompt reads back the first prompt line the runner received.
func (h *testHarness) submittedPrompt() string {
	h.t.Helper()
	h.runner.mu.Lock()
	defer h.runner.mu.Unlock()
	return h.runner.submits[0].Line
}

func testLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// noRefire watches one job across a quiet window and fails if a second run
// appears, proving a claimed slot never double-fires. Store reads after the
// test's context is cancelled count as quiet, so a late Never tick that lands
// outside the test body cannot fail the suite.
func (h *testHarness) requireNoRefire(jobID int64) {
	h.t.Helper()
	require.Never(h.t, func() bool {
		rows, err := h.store.Runs(h.t.Context(), jobID, 100)
		return err == nil && len(rows) > 1
	}, noRefireWindow, 20*time.Millisecond)
}
func TestScheduler(t *testing.T) {
	t.Run("fires_interval_job_once", func(t *testing.T) {
		h := newHarness(t, nil)
		h.start(t.Context())

		id := h.addJob("cadence", func(j *store.Job) {
			j.IntervalSeconds = 3600 // no second slot may race the claim check
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})

		run := h.waitForRun(id, store.RunOK)

		// the schedule advanced far ahead: replaying the tick never double-fires
		h.requireNoRefire(id)
		assert.Len(t, h.runRows(id), 1)

		j := h.jobByID(id)
		require.NotNil(t, j.NextRunAt)
		assert.True(t, j.NextRunAt.After(run.StartedAt))
	})

	t.Run("survives_restart_without_double_firing", func(t *testing.T) {
		h := newHarness(t, nil)
		ctx := t.Context()

		id := h.addJob("restart", func(j *store.Job) {
			j.IntervalSeconds = 3600 // no further slot may interfere with the claim check
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		h.sched.Start(ctx)
		h.waitForRun(id, store.RunOK)
		h.sched.Stop()

		// a fresh scheduler over the same store does not refire the advanced slot
		again := New(h.sched.opts)
		again.Start(ctx)
		t.Cleanup(again.Stop)
		h.requireNoRefire(id)
		assert.Len(t, h.runRows(id), 1)
	})

	t.Run("missed_policy_skips", func(t *testing.T) {
		h := newHarness(t, func(o *Options) { o.MissedGrace = time.Second })
		h.start(t.Context())

		id := h.addJob("missed", func(j *store.Job) {
			slot := time.Now().Add(-5 * time.Second) // far past the tiny grace
			j.NextRunAt = &slot
		})

		run := h.waitForRun(id, store.RunSkipped)
		assert.Contains(t, run.Error, "missed")

		// the schedule advanced to a future slot instead of firing late
		j := h.jobByID(id)
		require.NotNil(t, j.NextRunAt)
		assert.True(t, j.NextRunAt.After(run.StartedAt))
	})

	t.Run("missed_policy_fires_late", func(t *testing.T) {
		h := newHarness(t, func(o *Options) { o.MissedGrace = time.Second })
		h.start(t.Context())

		id := h.addJob("late", func(j *store.Job) {
			slot := time.Now().Add(-5 * time.Second)
			j.NextRunAt = &slot
			j.OnMissed = store.MissFireLate
		})

		run := h.waitForRun(id, store.RunOK) // fired once late instead of skipping

		// and the schedule advanced past the late fire instead of re-firing
		next := h.jobByID(id).NextRunAt
		require.NotNil(t, next)
		assert.True(t, next.After(run.StartedAt))
	})

	t.Run("once_job_fires_and_clears", func(t *testing.T) {
		// slots persist as whole unix seconds, so the future fire below can
		// truncate to the current second and read nearly a second late, the wide
		// grace keeps that from racing while the late one-shot still clears it
		h := newHarness(t, func(o *Options) { o.MissedGrace = 5 * time.Second })
		h.start(t.Context())

		slot := time.Now().Add(10 * time.Millisecond)
		id := h.addJob("oneshot", func(j *store.Job) {
			j.ScheduleKind = store.ScheduleOnce
			j.NextRunAt = &slot
		})

		run := h.waitForRun(id, store.RunOK)
		assert.Nil(h.t, h.jobByID(id).NextRunAt) // nothing left to fire

		h.requireNoRefire(id)
		assert.Equal(t, run.ID, h.runRows(id)[0].ID)

		// a one-shot past its grace is skipped, never fired
		late := time.Now().Add(-10 * time.Second)
		id2 := h.addJob("oneshot-late", func(j *store.Job) {
			j.ScheduleKind = store.ScheduleOnce
			j.NextRunAt = &late
		})
		skipped := h.waitForRun(id2, store.RunSkipped)
		assert.Contains(t, skipped.Error, "one-shot missed")
	})

	t.Run("global_run_limit", func(t *testing.T) {
		gate := make(chan struct{})
		h := newHarness(t, func(o *Options) { o.MaxConcurrent = 1 })
		h.runner.blockLaunch = gate
		h.start(t.Context())
		t.Cleanup(func() { close(gate) }) // after start: closes before Stop unwinds

		// the first due job occupies the single live slot
		first := h.addJob("holder", func(j *store.Job) {
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		h.waitForRun(first, store.RunRunning)

		// a second job due in the same window records why it could not run
		second := h.addJob("capped", func(j *store.Job) {
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		run := h.waitForRun(second, store.RunSkipped)
		assert.Contains(t, run.Error, "global run limit")
	})

	t.Run("manual_fire_disabled_job", func(t *testing.T) {
		h := newHarness(t, nil)
		h.start(t.Context())

		id := h.addJob("manual", func(j *store.Job) {
			j.Enabled = false
			j.Prompt = "run the nightly sweep"
		})

		run, err := h.sched.FireNow(h.t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, store.TriggerManual, run.Trigger)

		got := h.waitForRun(id, store.RunOK)
		assert.Equal(t, "01RUNFAKESESSION00", got.SessionID)

		// a manual fire leaves the schedule alone
		j := h.jobByID(id)
		assert.False(t, j.Enabled)
		assert.Nil(h.t, j.NextRunAt)

		// the prompt went out with the run's own pendingId, and the session was
		// torn down because the job keeps nothing alive. Stop trails the terminal
		// row finish persists, so poll until it lands
		prompt := h.submittedPrompt()
		assert.Equal(t, "run the nightly sweep", prompt)
		require.Eventually(t, func() bool {
			h.runner.mu.Lock()
			stopped := slices.Contains(h.runner.stopped, "01RUNFAKESESSION00")
			h.runner.mu.Unlock()
			return stopped
		}, settleWindow, 10*time.Millisecond)
	})

	t.Run("manual_fire_refuses_when_overlapping", func(t *testing.T) {
		gate := make(chan struct{})
		h := newHarness(t, nil)
		h.runner.blockLaunch = gate
		h.start(t.Context())
		t.Cleanup(func() { close(gate) }) // after start: closes before Stop unwinds

		id := h.addJob("busy", func(j *store.Job) {
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
			j.Overlap = store.OverlapSkipIfRunning
		})
		h.waitForRun(id, store.RunRunning)

		_, err := h.sched.FireNow(h.t.Context(), id)
		require.ErrorIs(t, err, store.ErrLiveRun)
	})

	t.Run("launch_failure_records_reason", func(t *testing.T) {
		h := newHarness(t, nil)
		h.runner.launchErr = errors.New("spawn ajent: binary missing")
		h.start(t.Context())

		id := h.addJob("broken", func(j *store.Job) {
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})

		run := h.waitForRun(id, store.RunFailed)
		assert.Contains(t, run.Error, "binary missing")
		assert.Empty(t, run.SessionID)

		// the job keeps its cadence: a next slot was scheduled past the failure
		next := h.jobByID(id).NextRunAt
		require.NotNil(t, next)
		assert.True(t, next.After(run.StartedAt))
	})

	t.Run("nudge_fires_enabled_job_promptly", func(t *testing.T) {
		h := newHarness(t, nil)
		id := h.addJob("nudged", func(j *store.Job) {
			j.IntervalSeconds = 3600 // no cadence refire may race the row count
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		h.start(t.Context())

		h.waitForRun(id, store.RunOK)

		// re-enabling with a fresh slot lands without waiting out the tick. The
		// slot sits just in the past on purpose: slots persist as whole unix
		// seconds, so a future millisecond slot can truncate nearly a full second
		// away and turn this into a boundary-timing test.
		slot := time.Now().Add(-10 * time.Millisecond)
		j := h.jobByID(id)
		j.NextRunAt = &slot
		require.NoError(h.t, h.store.UpdateJob(h.t.Context(), j))
		h.sched.Nudge()

		// a nudged edit lands within a tick or two, the generous ceiling matches
		// maxTick, since a loaded machine can starve the trigger loop longer than
		// any tighter bound would honestly allow
		require.Eventually(t, func() bool { return len(h.runRows(id)) == 2 },
			10*time.Second, 10*time.Millisecond)
	})

	t.Run("run_when_idle_waits_quiet", func(t *testing.T) {
		h := newHarness(t, nil)
		// the fleet is busy right now: nothing may fire while the window holds
		h.runner.setBusy("", time.Now())

		slot := time.Now().Add(10 * time.Millisecond)
		id := h.addJob("idle-wait", func(j *store.Job) {
			j.IntervalSeconds = 3600 // no second slot may interfere
			j.NextRunAt = &slot
			j.RunWhenIdle = true
		})
		h.start(t.Context())

		require.Never(h.t, func() bool { return len(h.runRows(id)) > 0 },
			noRefireWindow, 20*time.Millisecond) // stays due without a run row

		// once ten quiet minutes pass, the held fire lands with no reason recorded
		h.runner.setBusy("", time.Now().Add(-11*time.Minute))
		run := h.waitForRun(id, store.RunOK)
		assert.Empty(t, run.Error)

		// and the schedule advanced past the late slot: no missed-policy skip ran
		require.NotNil(t, h.jobByID(id).NextRunAt)
	})

	t.Run("idle_past_delay_cap_skips", func(t *testing.T) {
		h := newHarness(t, nil)
		h.runner.setBusy("", time.Now()) // busy for the whole test

		slot := time.Now().Add(-2 * time.Hour) // held far past a 1h cap already
		id := h.addJob("idle-cap", func(j *store.Job) {
			j.IntervalSeconds = 3600
			j.NextRunAt = &slot
			j.RunWhenIdle = true
			j.IdleMaxDelaySeconds = 3600
		})
		h.start(t.Context())

		run := h.waitForRun(id, store.RunSkipped)
		assert.Contains(t, run.Error, "still busy")
		assert.Empty(t, run.SessionID)

		// the schedule advanced: the next slot will try again instead of re-deciding
		require.NotNil(t, h.jobByID(id).NextRunAt)
	})

	t.Run("idle_without_cap_never_skips", func(t *testing.T) {
		h := newHarness(t, nil)
		h.runner.setBusy("", time.Now().Add(-2*time.Hour)) // idle already: fires at once

		slot := time.Now().Add(10 * time.Millisecond)
		id := h.addJob("idle-forever", func(j *store.Job) {
			j.IntervalSeconds = 3600
			j.NextRunAt = &slot
			j.RunWhenIdle = true // zero cap waits, but idle now means fire now
		})
		h.start(t.Context())
		h.waitForRun(id, store.RunOK)
	})

	t.Run("idle_hold_never_spins", func(t *testing.T) {
		h := newHarness(t, func(o *Options) { o.Tick = 50 * time.Millisecond })

		slot := time.Now().Add(-time.Minute) // due now, held by a busy fleet
		id := h.addJob("held", func(j *store.Job) {
			j.IntervalSeconds = 3600
			j.NextRunAt = &slot
			j.RunWhenIdle = true
		})
		h.runner.setBusy("", time.Now())

		// without the hold floor the past slot collapses the wait to zero and the
		// loop spins two queries per round for the whole idle window
		held := map[string]time.Duration{"": idleWindow}
		assert.Positive(t, h.sched.nextWait(held))
		assert.LessOrEqual(t, h.sched.nextWait(held), 50*time.Millisecond)

		// no held job: a past slot still means due now, exactly as before
		assert.Zero(t, h.sched.nextWait(map[string]time.Duration{}))

		// and once the fleet quiets the wait runs out and the fire lands
		h.runner.setBusy("", time.Now().Add(-11*time.Minute))
		h.start(t.Context())
		h.waitForRun(id, store.RunOK)
	})

	t.Run("idle_gate_scopes_to_provider", func(t *testing.T) {
		h := newHarness(t, nil)
		// openai is busy right now; the job runs on anthropic and must not care
		h.runner.setBusy("openai", time.Now())

		slot := time.Now().Add(10 * time.Millisecond)
		id := h.addJob("other-provider", func(j *store.Job) {
			j.IntervalSeconds = 3600
			j.NextRunAt = &slot
			j.RunWhenIdle = true
			j.Model = "anthropic/claude-test"
		})
		h.start(t.Context())
		run := h.waitForRun(id, store.RunOK)
		assert.Empty(t, run.Error)

		// the launch recorded its release under the job's provider, so parked
		// prompts there hold while openai's facts stay on their own gate
		h.runner.mu.Lock()
		released := !h.runner.floors["anthropic"].IsZero()
		h.runner.mu.Unlock()
		assert.True(t, released)
	})

	t.Run("idle_gate_holds_own_provider", func(t *testing.T) {
		h := newHarness(t, nil)
		h.runner.setBusy("anthropic", time.Now()) // the job's own provider is busy

		slot := time.Now().Add(10 * time.Millisecond)
		id := h.addJob("own-provider", func(j *store.Job) {
			j.IntervalSeconds = 3600
			j.NextRunAt = &slot
			j.RunWhenIdle = true
			j.Model = "anthropic/claude-test"
		})
		h.start(t.Context())

		require.Never(h.t, func() bool { return len(h.runRows(id)) > 0 },
			noRefireWindow, 20*time.Millisecond) // stays due without a run row

		// quiet past the window clears the hold and the fire lands
		h.runner.setBusy("anthropic", time.Now().Add(-11*time.Minute))
		h.waitForRun(id, store.RunOK)
	})

	t.Run("queued_jobs_drip_one_per_window", func(t *testing.T) {
		prev := queuedIdleWindow // shrink so the held job's retry stays in test time
		queuedIdleWindow = 40 * time.Millisecond
		t.Cleanup(func() { queuedIdleWindow = prev })

		h := newHarness(t, nil)
		h.addQueuedJob("first", "first prompt")   // oldest slot wins the idle point
		h.addQueuedJob("second", "second prompt") // due at the same moment
		h.start(t.Context())

		// finished runs unlink from their deleted queued rows, so read history
		prompts := func() []string {
			rows, err := h.store.Runs(h.t.Context(), 0, 100)
			require.NoError(h.t, err)
			out := make([]string, 0, len(rows))
			for _, r := range rows {
				if r.Status == store.RunOK {
					out = append(out, r.Prompt)
				}
			}
			return out
		}

		require.Eventually(h.t, func() bool { return len(prompts()) == 1 },
			settleWindow, 10*time.Millisecond)
		assert.Equal(h.t, []string{"first prompt"}, prompts())

		require.Eventually(h.t, func() bool {
			return slices.Contains(prompts(), "second prompt")
		}, settleWindow, 10*time.Millisecond)

		// the loser waits out its own window instead of riding the same one,
		// checked on recorded starts so observation lag cannot flake the assert
		rows, err := h.store.Runs(h.t.Context(), 0, 100)
		require.NoError(t, err)
		var firstAt, secondAt time.Time
		for _, r := range rows {
			if r.Status != store.RunOK {
				continue
			}
			switch r.Prompt {
			case "first prompt":
				firstAt = r.StartedAt
			case "second prompt":
				secondAt = r.StartedAt
			}
		}
		require.False(t, firstAt.IsZero())
		require.False(t, secondAt.IsZero())
		// the slack absorbs unix-milli truncation of the persisted start stamps
		assert.GreaterOrEqual(t, secondAt.Sub(firstAt), queuedIdleWindow-5*time.Millisecond)
	})

	t.Run("startup_sweeps_abandoned_queued", func(t *testing.T) {
		h := newHarness(t, nil)

		mkQueued := func(name string, slot *time.Time) int64 {
			return h.addJob(name, func(j *store.Job) {
				j.Queued = true
				j.ScheduleKind = store.ScheduleOnce
				j.KeepAlive = true
				j.RunWhenIdle = true
				j.Prompt = name + " prompt"
				j.NextRunAt = slot
			})
		}
		future := time.Now().Add(time.Hour)     // beyond the loop's reach: no fire races
		abandoned := mkQueued("abandoned", nil) // crash shape: slot claimed, run gone
		waiting := mkQueued("waiting", &future)

		// the realistic crash leaves a live run behind, the interrupted sweep
		// settles it before the queued sweep decides
		crashed := mkQueued("crashed", nil)
		jobID := crashed
		_, err := h.store.BeginManualRun(h.t.Context(), jobID, false, 4, store.Run{
			JobID: &jobID, Prompt: "crashed prompt", Trigger: store.TriggerSchedule,
			Status: store.RunRunning, StartedAt: time.Now()})
		require.NoError(t, err)

		h.start(t.Context())

		for _, gone := range []int64{abandoned, crashed} {
			require.Eventually(t, func() bool {
				_, err := h.store.JobByID(h.t.Context(), gone)
				return errors.Is(err, store.ErrNotFound)
			}, settleWindow, 10*time.Millisecond)
		}
		_, err = h.store.JobByID(h.t.Context(), waiting)
		require.NoError(t, err) // a waiting row keeps its slot and survives

		rows, err := h.store.Runs(h.t.Context(), 0, 100)
		require.NoError(t, err)
		var settled *store.Run
		for i := range rows {
			if rows[i].Prompt == "crashed prompt" {
				settled = &rows[i]
			}
		}
		require.NotNil(t, settled)
		assert.Equal(t, store.RunFailed, settled.Status)
		assert.Nil(t, settled.JobID) // unlinked, history reads as an ad-hoc run
	})

	t.Run("trigger_command_gate", func(t *testing.T) {
		t.Run("success_gate_runs_on_zero", func(t *testing.T) {
			h := newHarness(t, nil)
			slot := time.Now().Add(10 * time.Millisecond)
			id := h.addJob("gate-ok", func(j *store.Job) {
				j.NextRunAt = &slot
				j.Prompt = "do the thing"
				j.TriggerCommand = "echo deployed"
			})
			h.start(t.Context())

			run := h.waitForRun(id, store.RunOK)
			prompt := h.submittedPrompt()

			assert.Contains(t, prompt, "Pre-run command `echo deployed` succeeded")
			assert.True(t, strings.HasSuffix(prompt, "do the thing"))
			assert.Empty(t, run.Error)
		})

		t.Run("success_gate_skips_on_error", func(t *testing.T) {
			h := newHarness(t, nil)
			slot := time.Now().Add(10 * time.Millisecond)
			id := h.addJob("gate-fail", func(j *store.Job) {
				j.NextRunAt = &slot
				j.Prompt = "do the thing"
				j.TriggerCommand = "exit 3"
			})
			h.start(t.Context())

			run := h.waitForRun(id, store.RunSkipped)
			assert.Contains(t, run.Error, "exited 3")
			assert.Empty(t, run.SessionID)
		})

		t.Run("error_gate_runs_on_failure", func(t *testing.T) {
			h := newHarness(t, nil)
			slot := time.Now().Add(10 * time.Millisecond)
			id := h.addJob("gate-on-error", func(j *store.Job) {
				j.NextRunAt = &slot
				j.Prompt = "do the thing"
				j.TriggerCommand = "exit 7"
				j.TriggerOn = store.TriggerOnError
			})
			h.start(t.Context())
			h.waitForRun(id, store.RunOK)
		})

		t.Run("error_gate_skips_on_success", func(t *testing.T) {
			h := newHarness(t, nil)
			slot := time.Now().Add(10 * time.Millisecond)
			id := h.addJob("gate-on-success-veto", func(j *store.Job) {
				j.NextRunAt = &slot
				j.Prompt = "do the thing"
				j.TriggerCommand = "true"
				j.TriggerOn = store.TriggerOnError
			})
			h.start(t.Context())
			run := h.waitForRun(id, store.RunSkipped)
			assert.Contains(t, run.Error, "exited 0")
		})

		t.Run("gate_output_prepends_prompt", func(t *testing.T) {
			h := newHarness(t, nil)
			slot := time.Now().Add(10 * time.Millisecond)
			id := h.addJob("gate-output", func(j *store.Job) {
				j.NextRunAt = &slot
				j.Prompt = "summarize the changes"
				j.TriggerCommand = "printf 'line one\\nline two'"
			})
			h.start(t.Context())
			h.waitForRun(id, store.RunOK)
			prompt := h.submittedPrompt()

			assert.Contains(t, prompt, "line one\nline two")
			assert.True(t, strings.HasSuffix(prompt, "summarize the changes"))
		})

		t.Run("launcher_job_skips_without_prompt", func(t *testing.T) {
			h := newHarness(t, nil)
			slot := time.Now().Add(10 * time.Millisecond)
			id := h.addJob("gate-launcher", func(j *store.Job) {
				j.NextRunAt = &slot
				j.Prompt = ""
				j.TriggerCommand = "exit 1"
			})
			h.start(t.Context())
			run := h.waitForRun(id, store.RunSkipped)
			assert.Empty(t, run.SessionID)
		})

		t.Run("gate_runs_in_job_workspace", func(t *testing.T) {
			h := newHarness(t, nil)
			ws := t.TempDir()
			slot := time.Now().Add(10 * time.Millisecond)
			id := h.addJob("gate-workspace", func(j *store.Job) {
				j.NextRunAt = &slot
				j.Prompt = "do the thing"
				j.Workspace = ws
				j.TriggerCommand = "pwd"
			})
			h.start(t.Context())
			run := h.waitForRun(id, store.RunOK)
			prompt := h.submittedPrompt()

			assert.Empty(t, run.Error)
			assert.Contains(t, prompt, "Pre-run command `pwd` succeeded")
			assert.Contains(t, prompt, ws)
		})

		t.Run("empty_workspace_inherits_cwd", func(t *testing.T) {
			h := newHarness(t, nil)
			slot := time.Now().Add(10 * time.Millisecond)
			id := h.addJob("gate-inherit", func(j *store.Job) {
				j.NextRunAt = &slot
				j.Prompt = "do the thing"
				j.Workspace = "" // an optional/legacy field must not break firing
				j.TriggerCommand = "pwd"
			})
			h.start(t.Context())
			run := h.waitForRun(id, store.RunOK)
			prompt := h.submittedPrompt()

			wd, err := os.Getwd() // the gate ran from swarm's own working directory
			require.NoError(t, err)
			assert.Empty(t, run.Error)
			assert.Contains(t, prompt, "Pre-run command `pwd` succeeded")
			assert.Contains(t, prompt, wd)
		})
	})
}

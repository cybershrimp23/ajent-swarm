package sched

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent-swarm/pkg/fleet"
	fleettest "github.com/jentfoo/ajent-swarm/pkg/fleet/fleettest"
	"github.com/jentfoo/ajent-swarm/pkg/store"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/llm"
	"github.com/jentfoo/ajent/pkg/session"
)

// scriptSeq stamps every scripted event with a rising seq, so a script never
// trips the watermark gate by accident.
var scriptSeq atomic.Uint64

// landingEntry is the committed message entry a prompt's queueIds ride.
func landingEntry(pid string) ctl.Entry {
	return ctl.Entry{ID: "e1", Type: "message",
		Data: json.RawMessage(`{"queueIds":["` + pid + `"]}`)}
}

func landingFrame(pid string) []byte {
	return eventFrame(ctl.EventEntryAppend, ctl.EntryData{Entry: landingEntry(pid)})
}

func idleFrame() []byte {
	return eventFrame(ctl.EventIdle, ctl.IdleData{Idle: true})
}

func dialogFrame(id uint64) []byte {
	return eventFrame(ctl.EventInteractionPending,
		ctl.InteractionPendingData{ID: id, Kind: "confirm", Prompt: "allow?"})
}

func settledFrame(id uint64) []byte {
	return eventFrame(ctl.EventInteractionSettled,
		ctl.InteractionSettledData{ID: id, Answered: true})
}

func droppedFrame(pid string) []byte {
	return eventFrame(ctl.EventQueueDropped, ctl.QueueDroppedData{
		Rows:  []ctl.QueueRow{{ID: pid}},
		Cause: "interrupt",
	})
}

func exitFrame(reason string) []byte {
	return eventFrame(ctl.EventSessionExit, ctl.SessionExitData{Reason: reason})
}

// eventFrame builds one event frame at the next scripted seq.
func eventFrame(name string, data any) []byte {
	return eventFrameSeq(scriptSeq.Add(1), name, data)
}

// eventFrameSeq builds one event frame at an explicit seq, for watermark tests.
func eventFrameSeq(seq uint64, name string, data any) []byte {
	return mustJSON(fleet.EventFrame{
		Type:      fleet.FrameEvent,
		SessionID: "01RUNFAKESESSION00",
		Event:     ctl.NewEvent(name, seq, data),
	})
}

// childFrame is one swarm lifecycle transition for the scripted session.
func childFrame(state string) []byte {
	return mustJSON(fleet.ChildFrame{Type: fleet.FrameChild,
		SessionID: "01RUNFAKESESSION00", State: state})
}

// initFrame is the subscribe greeting beside its committed entry tail.
func initFrame(entries ...ctl.Entry) []byte {
	return initWith(ctl.State{}, entries...)
}

// initWith is one init greeting carrying the given snapshot beside its tail.
func initWith(state ctl.State, entries ...ctl.Entry) []byte {
	return mustJSON(fleet.InitFrame{Type: fleet.FrameInit, SessionID: "01RUNFAKESESSION00",
		State: fleet.SessionState{State: state}, Entries: entries})
}

// seedRun records one live run row to watch, returning it.
func (h *testHarness) seedRun(jobID int64) store.Run {
	h.t.Helper()
	job := jobID
	id, err := h.store.BeginManualRun(h.t.Context(), job, false, 10, store.Run{
		JobID:     &job,
		Prompt:    "go",
		Trigger:   store.TriggerSchedule,
		Status:    store.RunRunning,
		StartedAt: time.Now(),
	})
	require.NoError(h.t, err)
	run, err := h.store.RunByID(h.t.Context(), id)
	require.NoError(h.t, err)
	return run
}

// scriptWatcher plays one scripted frame sequence into awaitSettled.
func (h *testHarness) scriptWatcher(run store.Run, j store.Job, frames ...[]byte) (string, string) {
	h.t.Helper()
	return h.scriptResync(run, j, nil, frames...)
}

// scriptResync plays one scripted frame sequence into awaitSettled. Every
// resync request the watcher raises runs onResync, which feeds the frames the
// answering init carries, a few at most so the channel never fills.
func (h *testHarness) scriptResync(run store.Run, j store.Job,
	onResync func(in chan<- []byte), frames ...[]byte) (string, string) {
	h.t.Helper()
	return h.scriptUncertain(run, j, "", onResync, frames...)
}

// scriptUncertain is scriptResync behind a submit whose answer was lost with
// the link: uncertain is the failure the watcher records unless the stream
// shows the prompt taken within the submit window.
func (h *testHarness) scriptUncertain(run store.Run, j store.Job, uncertain string,
	onResync func(in chan<- []byte), frames ...[]byte) (string, string) {
	h.t.Helper()
	in := make(chan []byte, len(frames)+8)
	for _, f := range frames {
		in <- f
	}

	resync := make(chan struct{}, 1)
	quit := make(chan struct{})
	go func() {
		for {
			select {
			case <-resync:
				if onResync != nil {
					onResync(in)
				}
			case <-quit:
				return
			}
		}
	}()
	o := h.sched.awaitSettled(run, j, in, resync, uncertain)
	close(quit)
	return o.status, o.err
}

// shrinkSubmitWait scales the uncertain-submit window down, so a lost answer
// records its failure in milliseconds instead of the production 15 seconds.
func shrinkSubmitWait(t *testing.T, window time.Duration) {
	t.Helper()
	prev := submitWait
	submitWait = window
	t.Cleanup(func() { submitWait = prev })
}

// shrinkTimeout scales configured minutes down so tests arm real budgets in
// milliseconds.
func shrinkTimeout(t *testing.T) {
	t.Helper()
	old := timeoutUnit
	timeoutUnit = time.Millisecond
	t.Cleanup(func() { timeoutUnit = old })
}

// watchJob arms one bounded watch: with the unit shrunk, its budget is a few
// milliseconds, so a regression reads as a timeout instead of a hang.
func watchJob(t *testing.T) store.Job {
	t.Helper()
	shrinkTimeout(t)
	j := sampleJob(store.ScheduleOnce)
	j.TimeoutMinutes = 30
	return j
}

func TestRunBudget(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		minutes int
		want    time.Duration
		bounded bool
	}{
		{name: "zero_watches_unbounded", minutes: 0},
		{name: "negative_watches_unbounded", minutes: -5},
		{name: "configured_converts", minutes: 30, want: 30 * time.Minute, bounded: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, bounded := runBudget(tc.minutes)
			assert.Equal(t, tc.want, d)
			assert.Equal(t, tc.bounded, bounded)
		})
	}
}

func TestRunner(t *testing.T) {
	t.Run("settles_on_landing_then_idle", func(t *testing.T) {
		h := newHarness(t, nil)
		j := sampleJob(store.ScheduleOnce)
		run := h.seedRun(h.addJob("watch", nil))

		status, note := h.scriptWatcher(run, j,
			initFrame(), // pre-landing baseline
			landingFrame(pendingID(run)),
			idleFrame(),
		)
		assert.Equal(t, store.RunOK, status)
		assert.Empty(t, note)
	})

	t.Run("settles_after_dialog_answer", func(t *testing.T) {
		h := newHarness(t, nil)
		j := sampleJob(store.ScheduleOnce)
		run := h.seedRun(h.addJob("watch", nil))

		// a dialog that opens and closes mid-run parks and resumes the row
		status, note := h.scriptWatcher(run, j,
			initFrame(),
			landingFrame(pendingID(run)),
			dialogFrame(8),
			settledFrame(8),
			idleFrame(),
		)
		assert.Equal(t, store.RunOK, status)
		assert.Empty(t, note)
	})

	t.Run("landing_via_init_entries", func(t *testing.T) {
		h := newHarness(t, nil)
		j := sampleJob(store.ScheduleOnce)
		run := h.seedRun(h.addJob("watch", nil))

		// a re-subscribe greets with an init whose tail already holds the landing
		status, _ := h.scriptWatcher(run, j,
			initFrame(landingEntry(pendingID(run))),
			idleFrame(),
		)
		assert.Equal(t, store.RunOK, status)
	})

	t.Run("init_settles_landed_idle", func(t *testing.T) {
		h := newHarness(t, nil)
		j := sampleJob(store.ScheduleOnce)
		run := h.seedRun(h.addJob("watch", nil))

		// the subscription attached after both facts happened: a submit whose
		// landing and idle were applied to the view before any subscriber sat
		// down arrives as one init carrying them together, with no event after
		status, note := h.scriptWatcher(run, j,
			initWith(ctl.State{Idle: true}, landingEntry(pendingID(run))))
		assert.Equal(t, store.RunOK, status)
		assert.Empty(t, note)
	})

	t.Run("resyncs_after_reconnect", func(t *testing.T) {
		j := watchJob(t)
		h := newHarness(t, nil)
		run := h.seedRun(h.addJob("watch", nil))

		// the landing and the final idle both committed while the link was down.
		// A redial greets a held subscription with nothing, so the watcher's own
		// resync is what lands the run instead of hanging on an idle session
		status, note := h.scriptResync(run, j, func(in chan<- []byte) {
			in <- initWith(ctl.State{Idle: true}, landingEntry(pendingID(run)))
		},
			initFrame(),
			childFrame(fleet.ChildReconnecting),
			childFrame(fleet.ChildOnline),
		)
		assert.Equal(t, store.RunOK, status)
		assert.Empty(t, note)
	})

	t.Run("counts_dialog_opened_in_gap", func(t *testing.T) {
		j := watchJob(t)
		h := newHarness(t, nil)
		run := h.seedRun(h.addJob("watch", nil))
		dlg := ctl.InteractionPendingData{ID: 9, Kind: "confirm", Prompt: "allow?"}

		// a permission dialog opened while the link was down. Uncounted, the
		// idle after the redial would settle the run and tear the session down
		// over the open dialog
		status, note := h.scriptResync(run, j, func(in chan<- []byte) {
			in <- initWith(ctl.State{Interactions: []ctl.InteractionPendingData{dlg}},
				landingEntry(pendingID(run)))
			in <- idleFrame()
		},
			initFrame(),
			landingFrame(pendingID(run)),
			childFrame(fleet.ChildReconnecting),
			childFrame(fleet.ChildOnline),
		)
		assert.Equal(t, store.RunTimeout, status)
		assert.Contains(t, note, "open dialog")

		row, err := h.store.RunByID(t.Context(), run.ID)
		require.NoError(t, err)
		assert.Equal(t, store.RunAwaitingInput, row.Status)
	})

	t.Run("init_clears_stale_idle", func(t *testing.T) {
		j := watchJob(t)
		h := newHarness(t, nil)
		run := h.seedRun(h.addJob("watch", nil))

		// idle after landing, parked at a dialog the user answered during the
		// gap. The resync's snapshot shows the turn resumed: a stale idle must
		// not settle the run over it, so the run stays open until its timeout
		status, _ := h.scriptResync(run, j, func(in chan<- []byte) {
			in <- initWith(ctl.State{Idle: false}, landingEntry(pendingID(run)))
		},
			initFrame(),
			landingFrame(pendingID(run)),
			dialogFrame(9),
			idleFrame(),
			childFrame(fleet.ChildReconnecting),
			childFrame(fleet.ChildOnline),
		)
		assert.Equal(t, store.RunTimeout, status)

		// the closed dialog flipped the row back to running on the way
		row, err := h.store.RunByID(t.Context(), run.ID)
		require.NoError(t, err)
		assert.Equal(t, store.RunRunning, row.Status)
	})

	t.Run("init_resets_watermark", func(t *testing.T) {
		j := watchJob(t)
		h := newHarness(t, nil)
		run := h.seedRun(h.addJob("watch", nil))

		// a replacement instance renumbers seq from one: the init the migrated
		// subscription greets with must let its low seqs through
		status, _ := h.scriptWatcher(run, j,
			eventFrameSeq(40, ctl.EventEntryAppend,
				ctl.EntryData{Entry: landingEntry(pendingID(run))}),
			childFrame(fleet.ChildGone),
			initFrame(landingEntry(pendingID(run))),
			eventFrameSeq(1, ctl.EventIdle, ctl.IdleData{Idle: true}),
		)
		assert.Equal(t, store.RunOK, status)
	})

	t.Run("replayed_event_drops", func(t *testing.T) {
		j := watchJob(t)
		h := newHarness(t, nil)
		run := h.seedRun(h.addJob("watch", nil))
		dlg := ctl.InteractionPendingData{ID: 9, Kind: "confirm", Prompt: "allow?"}

		// the pending arrives twice at one seq: counted twice, the settle would
		// leave a phantom dialog open and the run would never settle
		status, _ := h.scriptWatcher(run, j,
			initFrame(),
			eventFrameSeq(1, ctl.EventEntryAppend,
				ctl.EntryData{Entry: landingEntry(pendingID(run))}),
			eventFrameSeq(2, ctl.EventInteractionPending, dlg),
			eventFrameSeq(2, ctl.EventInteractionPending, dlg),
			eventFrameSeq(3, ctl.EventInteractionSettled, ctl.InteractionSettledData{ID: 9}),
			eventFrameSeq(4, ctl.EventIdle, ctl.IdleData{Idle: true}),
		)
		assert.Equal(t, store.RunOK, status)
	})

	t.Run("fails_on_prompt_drop", func(t *testing.T) {
		h := newHarness(t, nil)
		j := sampleJob(store.ScheduleOnce)
		run := h.seedRun(h.addJob("watch", nil))

		status, note := h.scriptWatcher(run, j,
			initFrame(),
			droppedFrame(pendingID(run)),
		)
		assert.Equal(t, store.RunFailed, status)
		assert.Contains(t, note, "interrupt")
	})

	t.Run("fails_on_early_exit", func(t *testing.T) {
		h := newHarness(t, nil)
		j := sampleJob(store.ScheduleOnce)
		run := h.seedRun(h.addJob("watch", nil))

		status, note := h.scriptWatcher(run, j,
			initFrame(),
			exitFrame("done for now"),
		)
		assert.Equal(t, store.RunFailed, status)
		assert.Contains(t, note, "done for now")

		// after the prompt landed, a clean exit completes the run instead
		status, _ = h.scriptWatcher(run, j,
			initFrame(),
			landingFrame(pendingID(run)),
			exitFrame("done for now"),
		)
		assert.Equal(t, store.RunOK, status)
	})

	t.Run("ignores_unrelated_traffic", func(t *testing.T) {
		j := watchJob(t)
		h := newHarness(t, nil)
		run := h.seedRun(h.addJob("watch", nil))

		// other prompts' landings and garbage frames never conclude our run
		status, _ := h.scriptWatcher(run, j,
			initFrame(),
			landingFrame(pendingID(store.Run{ID: 99999})),
			[]byte("{not json"),
			eventFrame(ctl.EventIdle, ctl.IdleData{Idle: true}),
		)
		assert.Equal(t, store.RunTimeout, status) // our landing never came
	})

	t.Run("fails_when_submit_never_lands", func(t *testing.T) {
		j := watchJob(t)
		h := newHarness(t, nil)
		run := h.seedRun(h.addJob("watch", nil))

		// the queue holds our row uncommitted: no landing ever commits
		queued := eventFrame(ctl.EventQueued, ctl.QueuedData{
			Rows: []ctl.QueueRow{{ID: pendingID(run), Text: "go"}},
		})
		status, note := h.scriptWatcher(run, j,
			initFrame(),
			queued,
		)
		assert.Equal(t, store.RunTimeout, status)
		assert.Contains(t, note, "stayed queued")
	})

	t.Run("lost_answer_lands_on_stream", func(t *testing.T) {
		h := newHarness(t, nil)
		j := sampleJob(store.ScheduleOnce)
		run := h.seedRun(h.addJob("watch", nil))

		// the child took the prompt but the link died before its reply reached
		// swarm: the landing plus idle on the stream complete the run
		status, note := h.scriptUncertain(run, j, "submit refused: control connection closed", nil,
			initFrame(),
			landingFrame(pendingID(run)),
			idleFrame(),
		)
		assert.Equal(t, store.RunOK, status)
		assert.Empty(t, note)
	})

	t.Run("lost_answer_queued_counts_as_taken", func(t *testing.T) {
		shrinkSubmitWait(t, 20*time.Millisecond)
		shrinkTimeout(t)
		j := sampleJob(store.ScheduleOnce)
		j.TimeoutMinutes = 50 // 50 milliseconds: past the window, so the budget concludes
		h := newHarness(t, nil)
		run := h.seedRun(h.addJob("watch", nil))

		// the prompt waits in the queue behind a running turn: the row proves the
		// child took it, so the window closing never records the submit failure
		queued := eventFrame(ctl.EventQueued, ctl.QueuedData{
			Rows: []ctl.QueueRow{{ID: pendingID(run), Text: "go"}},
		})
		status, note := h.scriptUncertain(run, j, "submit refused: control connection closed", nil,
			initFrame(),
			queued,
		)
		assert.Equal(t, store.RunTimeout, status) // the budget concluded, not the window
		assert.Contains(t, note, "stayed queued")
	})

	t.Run("lost_answer_unanswered_fails", func(t *testing.T) {
		shrinkSubmitWait(t, 50*time.Millisecond)
		h := newHarness(t, nil)
		j := sampleJob(store.ScheduleOnce) // unbounded: only the window concludes
		run := h.seedRun(h.addJob("watch", nil))

		// an idle stream with no trace of the prompt: the window records the
		// submit failure instead of watching a prompt that never was
		status, note := h.scriptUncertain(run, j, "submit refused: control connection closed", nil,
			initFrame(),
			idleFrame(),
		)
		assert.Equal(t, store.RunFailed, status)
		assert.Equal(t, "submit refused: control connection closed", note)
	})

	t.Run("lost_answer_resync_lands", func(t *testing.T) {
		h := newHarness(t, nil)
		j := sampleJob(store.ScheduleOnce)
		run := h.seedRun(h.addJob("watch", nil))

		// the landing committed while the link was down: the redial's resync
		// init carries it, the same way a normally answered submit would
		status, _ := h.scriptUncertain(run, j, "submit refused: control connection closed",
			func(in chan<- []byte) {
				in <- initWith(ctl.State{Idle: true}, landingEntry(pendingID(run)))
			},
			initFrame(),
			childFrame(fleet.ChildReconnecting),
			childFrame(fleet.ChildOnline),
		)
		assert.Equal(t, store.RunOK, status)
	})

	t.Run("zero_timeout_never_fires", func(t *testing.T) {
		shrinkTimeout(t) // any finite budget would conclude long before shutdown
		h := newHarness(t, nil)
		h.start(t.Context())
		j := sampleJob(store.ScheduleOnce)
		run := h.seedRun(h.addJob("watch", nil))

		frames := make(chan []byte) // no traffic: only shutdown may conclude it
		done := make(chan outcome, 1)
		go func() { done <- h.sched.awaitSettled(run, j, frames, make(chan struct{}, 1), "") }()
		h.sched.Stop()

		var o outcome
		require.Eventually(t, func() bool {
			select {
			case o = <-done:
				return true
			default:
				return false
			}
		}, settleWindow, 10*time.Millisecond)
		assert.Equal(t, store.RunFailed, o.status)
		assert.Contains(t, o.err, "interrupt")
	})

	t.Run("applies_custom_tools_before_submit", func(t *testing.T) {
		h := newHarness(t, nil)
		id := h.fireWithTools("tooled", " web_search , builtin:read ")
		h.start(t.Context())

		h.waitForRun(id, store.RunOK)

		h.runner.mu.Lock()
		toolsSets := slices.Clone(h.runner.toolsSets)
		ops := slices.Clone(h.runner.ops)
		h.runner.mu.Unlock()
		// the set applied once, parsed onto clean names, ahead of the prompt so
		// ajent's widen-only rule never sees a dispatched turn first
		require.Len(h.t, toolsSets, 1)
		assert.Equal(t, []string{"builtin:read", "web_search"}, toolsSets[0])
		assert.Equal(t, []string{"tools", "submit"}, ops)
	})

	t.Run("default_job_never_touches_tools", func(t *testing.T) {
		h := newHarness(t, nil)
		id := h.addJob("default-tools", func(j *store.Job) {
			j.Prompt = "run the checks"
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		h.start(t.Context())

		h.waitForRun(id, store.RunOK)

		h.runner.mu.Lock()
		toolsSets := slices.Clone(h.runner.toolsSets)
		h.runner.mu.Unlock()
		assert.Empty(h.t, toolsSets) // session defaults stay untouched
	})

	t.Run("tools_failure_fails_run", func(t *testing.T) {
		h := newHarness(t, nil)
		h.runner.toolsSetErr = errors.New("no tool gate on this session") // not retriable
		id := h.fireWithTools("tooled-broken", "builtin:read")
		h.start(t.Context())

		run := h.waitForRun(id, store.RunFailed)
		assert.Contains(t, run.Error, "no tool gate")

		// the prompt never landed behind the failed reshape
		h.runner.mu.Lock()
		submits := slices.Clone(h.runner.submits)
		h.runner.mu.Unlock()
		assert.Empty(h.t, submits)
	})

	t.Run("titles_session_from_job_name", func(t *testing.T) {
		h := newHarness(t, nil)
		id := h.addJob("nightly sweep", func(j *store.Job) {
			j.Prompt = "run the checks"
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		h.start(t.Context())

		run := h.waitForRun(id, store.RunOK)

		h.runner.mu.Lock()
		title := h.runner.titles[run.SessionID]
		h.runner.mu.Unlock()
		assert.Equal(t, "nightly sweep", title)
	})

	t.Run("launcher_job_titled_without_prompt", func(t *testing.T) {
		h := newHarness(t, nil)
		id := h.addJob("serve workspace", func(j *store.Job) {
			j.Prompt = "" // a launcher job: serving is the whole deliverable
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		h.start(t.Context())

		run := h.waitForRun(id, store.RunOK)

		h.runner.mu.Lock()
		title := h.runner.titles[run.SessionID]
		h.runner.mu.Unlock()
		assert.Equal(t, "serve workspace", title)
	})

	// a resumed session already carries its own history, the job label may not
	// stomp whatever it is called today
	t.Run("resume_mode_keeps_session_title", func(t *testing.T) {
		h := newHarness(t, nil)
		id := h.addJob("resumed", func(j *store.Job) {
			j.Prompt = "run the checks"
			j.SpawnMode = string(fleet.LaunchResume)
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		h.start(t.Context())
		h.waitForRun(id, store.RunOK)

		h.runner.mu.Lock()
		titled := len(h.runner.titles)
		h.runner.mu.Unlock()
		assert.Empty(t, titled)
	})

	t.Run("empty_name_skips_title", func(t *testing.T) {
		h := newHarness(t, nil)
		id := h.addJob("", func(j *store.Job) {
			j.Prompt = "run the checks"
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		h.start(t.Context())
		h.waitForRun(id, store.RunOK)

		h.runner.mu.Lock()
		titled := len(h.runner.titles)
		h.runner.mu.Unlock()
		assert.Empty(t, titled)
	})

	t.Run("title_failure_keeps_run_ok", func(t *testing.T) {
		h := newHarness(t, nil)
		h.runner.titleErr = errors.New("no session title store configured")
		id := h.addJob("unlabelable", func(j *store.Job) {
			j.Prompt = "run the checks"
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		h.start(t.Context())

		run := h.waitForRun(id, store.RunOK)

		assert.Empty(t, run.Error) // the failed label write never gates the run
		assert.Equal(t, "run the checks", h.submittedPrompt())
	})

	t.Run("submit_retries_through_refusals", func(t *testing.T) {
		h := newHarness(t, nil)
		// a resumed session whose old dialog is still open refuses briefly
		h.runner.submitFailN = 2
		prevEvery := submitEvery
		submitEvery = 5 * time.Millisecond // retry cadence out of the way
		t.Cleanup(func() { submitEvery = prevEvery })
		id := h.addJob("resumed", func(j *store.Job) {
			j.Prompt = "run the checks"
			j.IntervalSeconds = 3600 // no second slot may race the attempt count
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		h.start(t.Context())

		got := h.waitForRun(id, store.RunOK)

		h.runner.mu.Lock()
		attempts := len(h.runner.submits)
		h.runner.mu.Unlock()
		assert.Equal(t, 3, attempts) // two refused, the third landed
		assert.NotEmpty(t, got.SessionID)
	})

	t.Run("lost_answer_never_resends", func(t *testing.T) {
		// the reply was lost with the link although the child took the prompt: the
		// landing settles the run, a resend could run the prompt twice
		h := newHarness(t, nil)
		h.runner.submitErr = errors.New("control connection closed")
		h.runner.submitErrLands = true
		id := h.addJob("lost reply", func(j *store.Job) {
			j.Prompt = "run the checks"
			j.IntervalSeconds = 3600 // no second slot may race the attempt count
			slot := time.Now().Add(10 * time.Millisecond)
			j.NextRunAt = &slot
		})
		h.start(t.Context())

		h.waitForRun(id, store.RunOK)

		h.runner.mu.Lock()
		attempts := len(h.runner.submits)
		h.runner.mu.Unlock()
		assert.Equal(t, 1, attempts)
	})

	t.Run("queued_run_keeps_session", func(t *testing.T) {
		h := newHarness(t, nil)
		id := h.addQueuedJob("queued sweep", "review the diff")
		h.start(t.Context())

		require.Eventually(t, func() bool {
			_, err := h.store.JobByID(h.t.Context(), id)
			return errors.Is(err, store.ErrNotFound)
		}, settleWindow, 10*time.Millisecond)

		// history survives unlinked: the prompt's row reads as an ad-hoc run
		rows, err := h.store.Runs(h.t.Context(), 0, 100)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Nil(t, rows[0].JobID)
		assert.Equal(t, store.RunOK, rows[0].Status)
		assert.Equal(t, "review the diff", rows[0].Prompt)
		assert.NotEmpty(t, rows[0].SessionID)

		// keep_alive won: the row was read before the delete, nothing was stopped
		h.runner.mu.Lock()
		stopped := slices.Clone(h.runner.stopped)
		h.runner.mu.Unlock()
		assert.Empty(t, stopped)
	})

	t.Run("queued_capacity_skip_deletes_job", func(t *testing.T) {
		gate := make(chan struct{})
		h := newHarness(t, func(o *Options) { o.MaxConcurrent = 1 })
		h.runner.blockLaunch = gate
		prev := queuedIdleWindow // the held second job retries past a shrunken window
		queuedIdleWindow = 20 * time.Millisecond
		t.Cleanup(func() {
			queuedIdleWindow = prev
			close(gate) // after start: closes before Stop unwinds
		})
		h.start(t.Context())

		// the lone live slot belongs to the first queued job's parked launch
		first := h.addQueuedJob("first", "first prompt")
		h.waitForRun(first, store.RunRunning)

		second := h.addQueuedJob("second", "second prompt")
		require.Eventually(t, func() bool {
			_, err := h.store.JobByID(h.t.Context(), second)
			return errors.Is(err, store.ErrNotFound)
		}, settleWindow, 10*time.Millisecond)

		rows, err := h.store.Runs(h.t.Context(), 0, 100)
		require.NoError(t, err)
		var skipped *store.Run
		for i := range rows {
			if rows[i].Prompt == "second prompt" {
				skipped = &rows[i]
			}
		}
		require.NotNil(t, skipped)
		assert.Equal(t, store.RunSkipped, skipped.Status)
		assert.Contains(t, skipped.Error, "global run limit")
		assert.Nil(t, skipped.JobID) // unlinked by the delete
	})

	t.Run("queued_run_keeps_stub", func(t *testing.T) {
		// the queued flow against a real manager and stub server: the run lands,
		// the row goes and the session is never told to exit, not parallel, since
		// it pins AJENT_HOME for the process-wide discovery default
		env, _ := newE2ESched(t, nil)

		env.onSubmit("review the diff", func(pendingID string) {
			env.stub.Broadcast(ctl.EventEntryAppend, ctl.EntryData{Entry: landingEntry(pendingID)})
			env.stub.Broadcast(ctl.EventIdle, ctl.IdleData{Idle: true})
		})

		id := env.h.addQueuedJob("queued sweep", "review the diff")
		env.h.sched.Start(t.Context())
		t.Cleanup(env.h.sched.Stop)

		require.Eventually(t, func() bool {
			_, err := env.h.store.JobByID(env.h.t.Context(), id)
			return errors.Is(err, store.ErrNotFound)
		}, settleWindow, 10*time.Millisecond)

		// the prompt landed, and no stop line ever followed it
		var submitted bool
		for _, req := range env.stub.Received() {
			if req.Method != ctl.MethodSubmit {
				continue
			}
			var p ctl.SubmitParams
			_ = json.Unmarshal(req.Params, &p)
			if p.Line == "review the diff" {
				submitted = true
			} else {
				assert.False(t, strings.HasPrefix(p.Line, "/exit"))
			}
		}
		assert.True(t, submitted)
	})

	t.Run("end_to_end_through_fleet", func(t *testing.T) {
		// one run against a real manager and stub server, so the watcher consumes
		// genuinely encoded frames from a live actor, not parallel, since it pins
		// AJENT_HOME for the process-wide discovery default
		env, _ := newE2ESched(t, nil)

		// the stub cannot run prompts, once our submit lands it plays the landing
		// sequence a real ajent would emit for that pendingId
		env.onSubmit("say hi", func(pendingID string) {
			env.stub.Broadcast(ctl.EventEntryAppend, ctl.EntryData{Entry: landingEntry(pendingID)})
			env.stub.Broadcast(ctl.EventIdle, ctl.IdleData{Idle: true})
		})

		id := env.addOnceJob(t, "say hi")
		env.h.sched.Start(t.Context())
		t.Cleanup(env.h.sched.Stop)

		run := env.h.waitForRun(id, store.RunOK)
		assert.Equal(t, env.stub.SessionID(), run.SessionID)

		// the prompt went out with its synthetic pendingId and teardown followed,
		// /exit trails the terminal row finish persists, so poll until it lands
		var submits []string
		require.Eventually(t, func() bool {
			submits = nil
			for _, req := range env.stub.Received() {
				if req.Method == ctl.MethodSubmit {
					var p ctl.SubmitParams
					_ = json.Unmarshal(req.Params, &p)
					submits = append(submits, p.Line+"|"+p.PendingID)
				}
			}
			return len(submits) >= 2
		}, settleWindow, 10*time.Millisecond)
		assert.Equal(t, fmt.Sprintf("say hi|run-%d", run.ID), submits[0])
		assert.True(t, strings.HasPrefix(submits[1], "/exit")) // swarm's stop line
	})

	t.Run("parks_at_dialog_through_fleet", func(t *testing.T) {
		// the awaiting_input transition against a stub holding a dialog open: the
		// row parks for the UI to see instead of failing, not parallel (AJENT_HOME)
		env, _ := newE2ESched(t, nil)

		// no landing ever commits: the permission barrier holds the editor
		env.onSubmit("deploy", func(string) {
			env.stub.Broadcast(ctl.EventInteractionPending,
				ctl.InteractionPendingData{ID: 9, Kind: "confirm",
					Prompt: "allow production deploy?", Options: []string{"yes", "no"}})
		})

		id := env.addOnceJob(t, "deploy")
		env.h.sched.Start(t.Context())
		t.Cleanup(env.h.sched.Stop)

		require.Eventually(t, func() bool {
			for _, r := range env.h.runRows(id) {
				if r.Status == store.RunAwaitingInput {
					return true
				}
			}
			return false
		}, settleWindow, 10*time.Millisecond)
	})

	t.Run("resyncs_after_redial_through_fleet", func(t *testing.T) {
		// the landing and the final idle commit while the control link is down: the
		// redial greets the held subscription with nothing, so only the watcher's
		// own resync lands the run. Not parallel, since it pins AJENT_HOME for the
		// process-wide discovery default
		env, _ := newE2ESched(t, nil)

		submitted := make(chan string, 1)
		env.onSubmit("say hi", func(pendingID string) { submitted <- pendingID })

		id := env.addOnceJob(t, "say hi")
		env.h.sched.Start(t.Context())
		t.Cleanup(env.h.sched.Stop)

		var pid string
		select {
		case pid = <-submitted:
		case <-time.After(settleWindow):
			t.Fatal("the prompt never reached the stub")
		}

		// the turn finished unseen: its facts live where the redial's backfill
		// reads them, never on the wire, then the link drops
		env.stub.SetSnapshot(ctl.State{Idle: true})
		env.stub.WriteTranscript(t,
			session.Entry{ID: "01SCHEDROOT000000000", Type: session.TypeSession,
				Data: json.RawMessage(`{"version":1}`)},
			session.Entry{ID: "01SCHEDLANDING0000000", ParentID: "01SCHEDROOT000000000",
				Type: session.TypeMessage, Data: mustJSON(session.MessageData{
					Message: llm.Text(llm.RoleUser, "say hi"), QueueIDs: []string{pid}})})
		env.stub.DropConns()

		run := env.h.waitForRun(id, store.RunOK)
		assert.Equal(t, env.stub.SessionID(), run.SessionID)
		assert.GreaterOrEqual(t, env.stub.DialCount(), 2) // the redial came back
	})
}

func TestPump(t *testing.T) {
	// startPump runs one pump over the harness fake, handing back its frame
	// sink and resync line.
	startPump := func(t *testing.T) (*testHarness, chan []byte, chan struct{}) {
		t.Helper()
		h := newHarness(t, nil)
		out := make(chan []byte, 8)
		resync := make(chan struct{}, 1)
		done := make(chan struct{})
		go h.sched.pump("01RUNFAKESESSION00", out, resync, done)
		t.Cleanup(func() { close(done) })
		return h, out, resync
	}

	t.Run("forwards_frames", func(t *testing.T) {
		h, out, _ := startPump(t)
		frame := idleFrame()
		h.subscription(1).deliver(frame)
		assert.Equal(t, frame, nextFrame(t, out))
	})

	t.Run("resync_repulls_init", func(t *testing.T) {
		h, _, resync := startPump(t)
		h.subscription(1)
		resync <- struct{}{}

		require.Eventually(t, func() bool {
			h.runner.mu.Lock()
			defer h.runner.mu.Unlock()
			return h.runner.resyncs == 1
		}, settleWindow, 10*time.Millisecond)
	})

	t.Run("drop_retires_stale_frames", func(t *testing.T) {
		h, out, _ := startPump(t)
		first := h.subscription(1)
		first.onDrop() // the queue overflowed: the pump rebuilds on a fresh subscription
		second := h.subscription(2)

		// a frame still in flight from the retired subscription never lands
		// behind its replacement's greeting
		first.deliver(idleFrame())
		second.deliver(initFrame())
		assert.Equal(t, initFrame(), nextFrame(t, out))
	})
}

func TestApply(t *testing.T) {
	t.Parallel()

	const pid = "run-7"
	landing := eventFrameSeq(1, ctl.EventEntryAppend, ctl.EntryData{Entry: landingEntry(pid)})
	cases := []struct {
		name        string
		frames      [][]byte
		wantResyncs int
		wantStatus  string // empty keeps watching
	}{
		{name: "first_online_never_resyncs",
			frames: [][]byte{initFrame(), childFrame(fleet.ChildOnline)}},
		{name: "online_after_gap_resyncs",
			frames:      [][]byte{initFrame(), childFrame(fleet.ChildReconnecting), childFrame(fleet.ChildOnline)},
			wantResyncs: 1},
		{name: "fresh_init_closes_gap",
			frames: [][]byte{initFrame(), childFrame(fleet.ChildReconnecting), initFrame(),
				childFrame(fleet.ChildOnline)}},
		{name: "exited_before_landing_fails",
			frames:     [][]byte{initFrame(), childFrame(fleet.ChildExited)},
			wantStatus: store.RunFailed},
		{name: "exited_after_landing_completes",
			frames:     [][]byte{initFrame(), landing, childFrame(fleet.ChildExited)},
			wantStatus: store.RunOK},
		{name: "gone_before_landing_fails",
			frames:     [][]byte{initFrame(), childFrame(fleet.ChildGone)},
			wantStatus: store.RunFailed},
		{name: "gone_after_landing_waits", // a replacement instance may still adopt the stream
			frames: [][]byte{initFrame(), landing, childFrame(fleet.ChildGone)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := &watchState{pid: pid}
			resyncs := 0
			var got outcome
			for _, f := range tc.frames {
				if got = w.apply(f, func(string) {}, func() { resyncs++ }); got.status != "" {
					break
				}
			}
			assert.Equal(t, tc.wantResyncs, resyncs)
			assert.Equal(t, tc.wantStatus, got.status)
		})
	}
}

// subscription hands back the fake's nth subscription, once the pump served it.
func (h *testHarness) subscription(n int) fakeSub {
	h.t.Helper()
	require.Eventually(h.t, func() bool {
		h.runner.mu.Lock()
		defer h.runner.mu.Unlock()
		return len(h.runner.subs) >= n
	}, settleWindow, 10*time.Millisecond)
	h.runner.mu.Lock()
	defer h.runner.mu.Unlock()
	return h.runner.subs[n-1]
}

// nextFrame reads one frame off a pump's sink, a stall fails through the window.
func nextFrame(t *testing.T, out <-chan []byte) []byte {
	t.Helper()
	var got []byte
	require.Eventually(t, func() bool {
		select {
		case got = <-out:
			return true
		default:
			return false
		}
	}, settleWindow, 10*time.Millisecond)
	return got
}

func (h *testHarness) fireWithTools(name, tools string) int64 {
	return h.addJob(name, func(j *store.Job) {
		j.Prompt = "run the checks"
		j.ToolsCustom = true
		j.Tools = tools
		slot := time.Now().Add(10 * time.Millisecond)
		j.NextRunAt = &slot
	})
}

type e2eEnv struct {
	stub *fleettest.Stub
	h    *testHarness
}

func e2ePID(t *testing.T) int {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
	require.NoError(t, cmd.Run())
	return cmd.Process.Pid
}

func newE2ESched(t *testing.T, mutate func(*Options)) (*e2eEnv, string) {
	t.Helper()
	prevGap, prevEvery := resubscribeGap, submitEvery
	resubscribeGap = 10 * time.Millisecond // e2e retry gaps stay out of the timings
	submitEvery = 10 * time.Millisecond
	t.Cleanup(func() { resubscribeGap, submitEvery = prevGap, prevEvery })
	home := testutil.IsolateHome(t)

	pid := e2ePID(t)
	stub := fleettest.New(t, home, fleettest.Options{SessionID: "01RUNE2ESession00", PID: pid})
	stub.WriteRegistry(t, pid, time.Now())

	mgr := newE2EFleet(t)
	fake := newFakeRunner()
	fake.sessionID = stub.SessionID() // the launch hands back the stub's session
	env := &e2eEnv{
		stub: stub,
		h:    newHarnessWithRunner(t, &launchStub{Manager: mgr, fake: fake}, mutate),
	}
	return env, home
}

// onSubmit reacts to the run's prompt submit the moment it lands, the stub
// invokes the hook synchronously from its request loop.
func (env *e2eEnv) onSubmit(line string, react func(pendingID string)) {
	env.stub.OnSubmit(func(p ctl.SubmitParams) {
		if p.Line == line && p.PendingID != "" {
			react(p.PendingID)
		}
	})
}

func (env *e2eEnv) addOnceJob(t *testing.T, prompt string) int64 {
	t.Helper()
	return env.h.addJob("e2e", func(j *store.Job) {
		j.ScheduleKind = store.ScheduleOnce
		j.Prompt = prompt
		slot := time.Now().Add(10 * time.Millisecond)
		j.NextRunAt = &slot
	})
}

func newE2EFleet(t *testing.T) *fleet.Manager {
	t.Helper()
	mgr := fleet.New(fleet.Options{
		Log:          testLogger(),
		PollInterval: 10 * time.Millisecond,
		BackoffBase:  5 * time.Millisecond,
		BackoffMax:   50 * time.Millisecond,
	})
	mgr.Start(t.Context())
	t.Cleanup(mgr.Stop)
	return mgr
}

type launchStub struct {
	*fleet.Manager
	fake *fakeRunner
}

func (l *launchStub) Launch(ctx context.Context, req fleet.LaunchRequest) (fleet.LaunchResult, error) {
	return l.fake.Launch(ctx, req)
}

package fleet

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fleettest "github.com/jentfoo/ajent-swarm/pkg/fleet/fleettest"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
	"github.com/jentfoo/ajent/pkg/ctl"
)

func TestMailboxCall(t *testing.T) {
	t.Parallel()

	newStoppedActor := func(t *testing.T) *sessionActor {
		t.Helper()
		m := New(Options{Log: testLogger(), Discover: func() ([]ctl.Instance, error) { return nil, nil }})
		m.Start(t.Context())
		t.Cleanup(m.Stop)
		return newSessionActor(m, ctl.Instance{SessionID: "01TESTACTOR00"})
	}

	t.Run("shutdown_unblocks_pending_call", func(t *testing.T) {
		t.Parallel()
		a := newStoppedActor(t)

		errCh := make(chan error, 1)
		go func() { // the send lands in the buffered mailbox, no run loop replies
			_, err := mailboxCall(t.Context(), a,
				func(reply chan error) actorMsg { return msgStop{reply: reply} })
			errCh <- err
		}()
		close(a.done) // an exit path can orphan accepted calls unreplied

		// close(a.done) deterministically unblocks the pending call
		err := <-errCh
		require.ErrorContains(t, err, "shutting down")
	})

	t.Run("cancelled_ctx_returns_promptly", func(t *testing.T) {
		t.Parallel()
		a := newStoppedActor(t)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := mailboxCall(ctx, a,
			func(reply chan error) actorMsg { return msgStop{reply: reply} })
		assert.ErrorIs(t, err, context.Canceled)
	})
}

// newDrivenActor builds an actor over a serving stub with no run loop: the
// test goroutine stands in as the actor, so actor-confined state is driven and
// read without a race. Discovery answers the stub alone, so a redial's follow()
// lands back on it.
func newDrivenActor(t *testing.T) (*sessionActor, *fleettest.Stub) {
	t.Helper()
	home := testutil.IsolateDir(t)
	f := fleettest.New(t, home, fleettest.Options{SessionID: "01TRYCONNECT00000", Token: "tok-driven"})
	first, second := stubEntries()
	f.WriteTranscript(t, first, second)
	inst := ctl.Instance{
		SessionID: f.SessionID(), Token: "tok-driven", PID: os.Getpid(), Socket: f.Path(),
	}
	m := New(Options{
		Log:          testLogger(),
		PollInterval: time.Hour, // the watch idles: nothing else dials the stub
		BackoffBase:  testBackoff,
		BackoffMax:   testBackoffHi,
		Discover:     func() ([]ctl.Instance, error) { return []ctl.Instance{inst}, nil },
	})
	m.Start(t.Context())
	t.Cleanup(m.Stop)
	a := newSessionActor(m, inst)
	t.Cleanup(a.closeConn)
	return a, f
}

// queuedEvent builds one queue event above the actor's watermark, so it would
// apply wherever the live-connection gate lets it through.
func queuedEvent(a *sessionActor) ctl.Event {
	return ctl.NewEvent(ctl.EventQueued, a.view.seq+1,
		ctl.QueuedData{Rows: []ctl.QueueRow{{ID: "c1", Text: "queued"}}})
}

func TestTryConnect(t *testing.T) {
	t.Parallel()
	// IsolateHome pins AJENT_HOME via t.Setenv, so no t.Parallel here

	t.Run("prepared_connection_goes_live", func(t *testing.T) {
		t.Parallel()
		a, _ := newDrivenActor(t)
		require.True(t, a.tryConnect())
		assert.True(t, a.ready())
		seq := a.view.seq

		// events of the prepared generation apply, a replaced generation's never
		a.handle(msgUpstream{gen: a.gen, ev: queuedEvent(a)})
		assert.Equal(t, seq+1, a.view.seq)
		assert.Len(t, a.view.queuedRows, 1)
		a.handle(msgUpstream{gen: a.gen - 1, ev: queuedEvent(a)})
		assert.Equal(t, seq+1, a.view.seq)
	})

	t.Run("failed_prepare_never_reads_live", func(t *testing.T) {
		t.Parallel()
		a, f := newDrivenActor(t)
		require.True(t, a.tryConnect())
		seq := a.view.seq

		// the connection is lost and the redial's backfill refuses: the view
		// keeps serving the last known facts, nothing of the failed dial does
		f.Refuse(ctl.MethodState, ctl.CodeUnavailable, "state wedged")
		a.closeConn() // the serve loop's done arm
		require.False(t, a.tryConnect())

		assert.Nil(t, a.conn)
		assert.False(t, a.ready())
		require.NotNil(t, a.view)
		assert.Equal(t, ChildReconnecting, a.state)
		assert.Contains(t, a.detail, "backfill")

		// an event the failed dial decoded before its close carries the newest
		// generation, yet never reaches the view
		a.handle(msgUpstream{gen: a.gen, ev: queuedEvent(a)})
		assert.Equal(t, seq, a.view.seq)
		assert.Empty(t, a.view.queuedRows)
	})

	t.Run("backoff_commands_refuse_not_connected", func(t *testing.T) {
		t.Parallel()
		m, home := newTestFleet(t, nil)
		f := fleettest.New(t, home, fleettest.Options{SessionID: "01PREPFAIL00000000"})
		first, second := stubEntries()
		f.WriteTranscript(t, first, second)
		f.WriteRegistry(t, os.Getpid(), time.Now())
		waitForState(t, m, f.SessionID(), ChildOnline)

		// every redial's backfill refuses: the actor loops through its backoff
		// on the view the first connection seeded
		f.Refuse(ctl.MethodState, ctl.CodeUnavailable, "state wedged")
		f.DropConns()
		require.Eventually(t, func() bool { // the first failed prepare landed
			st, ok := rowFor(m.Sessions(), f.SessionID())
			return ok && st.State == ChildReconnecting && strings.Contains(st.Detail, "backfill")
		}, 2*time.Second, testPoll)

		// the backoff loop answers every command with the coded refusal, never
		// a dead socket's transport error
		ctx := t.Context()
		commands := []struct {
			name string
			run  func() error
		}{
			{"submit", func() error {
				return m.Submit(ctx, f.SessionID(), ctl.SubmitParams{Line: "hi"})
			}},
			{"interrupt", func() error {
				_, err := m.Interrupt(ctx, f.SessionID())
				return err
			}},
			{"take_control", func() error { return m.TakeControl(ctx, f.SessionID()) }},
			{"queue_submit", func() error {
				return m.QueueSubmit(ctx, f.SessionID(), ctl.SubmitParams{Line: "later"})
			}},
			{"snapshot", func() error {
				_, err := m.Snapshot(ctx, f.SessionID())
				return err
			}},
		}
		for _, c := range commands {
			t.Run(c.name, func(t *testing.T) {
				var wire *ctl.Error
				require.ErrorAs(t, c.run(), &wire)
				assert.Equal(t, ctl.CodeUnavailable, wire.Code)
				assert.Equal(t, "session is not connected", wire.Message)
			})
		}
	})

	t.Run("failed_prepare_streams_nothing", func(t *testing.T) {
		t.Parallel()
		m, home := newTestFleet(t, nil)
		f := fleettest.New(t, home, fleettest.Options{SessionID: "01PREPSTREAM00000"})
		first, second := stubEntries()
		f.WriteTranscript(t, first, second)
		f.WriteRegistry(t, os.Getpid(), time.Now())

		_, out := subscribeTest(t, m, f.SessionID())
		waitForState(t, m, f.SessionID(), ChildOnline)
		expectRaw(t, out, FrameInit)

		// the redial's backfill parks before answering: its connection is live
		// and decoding events, yet never prepared. One refusal, then recovery.
		f.RefuseTimes(ctl.MethodState, ctl.CodeUnavailable, "state wedged", 1)
		parked := f.Hold(ctl.MethodState)
		f.DropConns()
		expectChildState(t, out, ChildReconnecting)
		select {
		case <-parked:
		case <-time.After(2 * time.Second):
			t.Fatal("the redial never reached its backfill")
		}
		f.Broadcast(ctl.EventQueued, ctl.QueuedData{Rows: []ctl.QueueRow{{ID: "stale", Text: "failed dial"}}})
		f.Release() // the refusal answers: prepare fails and the connection closes

		// frames up to the recovery's online cover the whole failure: its
		// backfill detail surfaced, the failed dial's event never streamed
		var frames []frame
		for {
			fr := readFrame(t, out)
			frames = append(frames, fr)
			if fr.env.Type == FrameChild && fr.env.childState() == ChildOnline {
				break
			}
		}
		assert.True(t, slices.ContainsFunc(frames, func(fr frame) bool {
			return fr.env.Type == FrameChild && strings.Contains(fr.env.Detail, "backfill")
		}))
		assert.False(t, slices.ContainsFunc(frames, func(fr frame) bool {
			return fr.env.Type == FrameEvent
		}))

		// the recovered stream carries the new connection's events alone
		live := f.Broadcast(ctl.EventQueued, ctl.QueuedData{Rows: []ctl.QueueRow{{ID: "fresh", Text: "live dial"}}})
		ev := expectFrame(t, out, FrameEvent)
		assert.Equal(t, live.Seq, ev.env.Event.Seq)
	})
}

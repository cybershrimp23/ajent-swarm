package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent-swarm/pkg/auth"
	"github.com/jentfoo/ajent-swarm/pkg/fleet"
	fleettest "github.com/jentfoo/ajent-swarm/pkg/fleet/fleettest"
	"github.com/jentfoo/ajent-swarm/pkg/store"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
	"github.com/jentfoo/ajent/pkg/ctl"
	"github.com/jentfoo/ajent/pkg/session"
)

func TestAgentEndToEnd(t *testing.T) {
	home := testutil.IsolateHome(t)
	entries := make([]session.Entry, 450)
	for i := range entries {
		entries[i] = session.Entry{ID: fmt.Sprintf("entry-%03d", i), Type: session.TypeNotice,
			TS: int64(i + 1), Data: json.RawMessage(fmt.Sprintf(`{"text":%q}`, fmt.Sprintf("entry-%03d", i)))}
		if i > 0 {
			entries[i].ParentID = entries[i-1].ID
		}
	}
	stub := fleettest.New(t, home, fleettest.Options{SessionID: "01AGENTENDTOEND0001", Token: "agent-token", Entries: entries})
	stub.WriteRegistry(t, os.Getpid(), time.Now())

	st, err := store.Open(filepath.Join(t.TempDir(), store.FileName))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	authSvc, err := auth.NewService(st)
	require.NoError(t, err)
	_, token, err := authSvc.CreateHost(t.Context(), "workstation")
	require.NoError(t, err)
	mgr := fleet.New(fleet.Options{Log: slog.New(slog.DiscardHandler),
		Discover: func() ([]ctl.Instance, error) { return nil, nil }, PollInterval: 10 * time.Millisecond})
	mgr.Start(t.Context())
	t.Cleanup(mgr.Stop)
	central := NewServer(authSvc, st, mgr, slog.New(slog.DiscardHandler))
	t.Cleanup(central.Close)
	httpServer := httptest.NewServer(central)
	t.Cleanup(httpServer.Close)

	agent, err := NewAgent(AgentOptions{
		Server: "ws" + strings.TrimPrefix(httpServer.URL, "http") + Path,
		Token:  token, Log: slog.New(slog.DiscardHandler), Poll: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = agent.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	var publicID string
	require.Eventually(t, func() bool {
		rows := mgr.Sessions()
		if len(rows) != 1 || rows[0].State != fleet.ChildOnline {
			return false
		}
		publicID = rows[0].SessionID
		return true
	}, 3*time.Second, 10*time.Millisecond)

	frames := make(chan []byte, 32)
	sub, err := mgr.Subscribe(publicID, func(frame []byte) { frames <- frame }, func() {})
	require.NoError(t, err)
	t.Cleanup(func() { mgr.Unsubscribe(sub) })

	// A real typed command crosses WSS and reaches the local ajent stub.
	require.NoError(t, mgr.Submit(t.Context(), publicID, ctl.SubmitParams{Line: "from central", PendingID: "central-1"}))
	require.Eventually(t, func() bool {
		for _, req := range stub.Received() {
			if req.Method == ctl.MethodSubmit {
				var params ctl.SubmitParams
				_ = json.Unmarshal(req.Params, &params)
				return params.Line == "from central" && params.PendingID == "central-1"
			}
		}
		return false
	}, 2*time.Second, 10*time.Millisecond)

	// Older history is fetched in bounded pages from the connector, oldest
	// first within each page, with full-fidelity entry payloads.
	var history []ctl.Entry
	before := ""
	for {
		page, cursor, err := mgr.Entries(t.Context(), publicID, before, 100)
		require.NoError(t, err)
		history = append(page, history...)
		if cursor == "" {
			break
		}
		before = cursor
	}
	require.Len(t, history, len(entries))
	assert.Equal(t, entries[0].ID, history[0].ID)
	assert.Equal(t, entries[len(entries)-1].ID, history[len(history)-1].ID)

	// Rewind's transcript tree is read by the connector, not central disk.
	candidates, err := mgr.Candidates(t.Context(), publicID)
	require.NoError(t, err)
	assert.NotNil(t, candidates.Candidates)

	// Upstream events flow through the actor to a normal fleet subscriber.
	stub.Broadcast(ctl.EventNotice, ctl.NoticeData{Text: "remote event", Level: "info"})
	require.Eventually(t, func() bool {
		select {
		case raw := <-frames:
			var frame fleet.EventFrame
			return json.Unmarshal(raw, &frame) == nil && frame.Event.Name == ctl.EventNotice
		default:
			return false
		}
	}, 2*time.Second, 10*time.Millisecond)

	// Native socket loss closes the central connector too. The agent then
	// redials, backfills again, and resumes event delivery on the same public ID.
	stub.DropConns()
	require.Eventually(t, func() bool {
		rows := mgr.Sessions()
		return len(rows) == 1 && rows[0].State == fleet.ChildReconnecting
	}, 3*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		rows := mgr.Sessions()
		return len(rows) == 1 && rows[0].SessionID == publicID && rows[0].State == fleet.ChildOnline
	}, 3*time.Second, 10*time.Millisecond)
	stub.Broadcast(ctl.EventNotice, ctl.NoticeData{Text: "after reconnect", Level: "info"})
	require.Eventually(t, func() bool {
		for {
			select {
			case raw := <-frames:
				var frame fleet.EventFrame
				if json.Unmarshal(raw, &frame) == nil && frame.Event.Name == ctl.EventNotice {
					var notice ctl.NoticeData
					_ = frame.Event.Decode(&notice)
					if notice.Text == "after reconnect" {
						return true
					}
				}
			default:
				return false
			}
		}
	}, 3*time.Second, 10*time.Millisecond)

	// A clean native exit is forwarded before socket teardown and removes the
	// remote registration rather than leaving it reconnecting forever.
	stub.Exit("done")
	require.Eventually(t, func() bool { return len(mgr.Sessions()) == 0 }, 3*time.Second, 10*time.Millisecond)
}

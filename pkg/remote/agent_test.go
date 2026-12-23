package remote

import (
	"context"
	"encoding/json"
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
)

func TestAgentEndToEnd(t *testing.T) {
	home := testutil.IsolateHome(t)
	stub := fleettest.New(t, home, fleettest.Options{SessionID: "01AGENTENDTOEND0001", Token: "agent-token"})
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
}

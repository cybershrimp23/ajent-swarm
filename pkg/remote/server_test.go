package remote

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/jentfoo/ajent-swarm/pkg/auth"
	"github.com/jentfoo/ajent-swarm/pkg/fleet"
	fleettest "github.com/jentfoo/ajent-swarm/pkg/fleet/fleettest"
	"github.com/jentfoo/ajent-swarm/pkg/store"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
	"github.com/jentfoo/ajent/pkg/client"
	"github.com/jentfoo/ajent/pkg/ctl"
)

func TestConnector(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), store.FileName))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	authSvc, err := auth.NewService(st, auth.WithBcryptCost(bcrypt.MinCost))
	require.NoError(t, err)
	host, token, err := authSvc.CreateHost(t.Context(), "laptop")
	require.NoError(t, err)

	mgr := fleet.New(fleet.Options{Log: slog.New(slog.DiscardHandler),
		Discover:     func() ([]ctl.Instance, error) { return nil, nil },
		PollInterval: 10 * time.Millisecond, BackoffBase: time.Millisecond, BackoffMax: 5 * time.Millisecond})
	mgr.Start(t.Context())
	t.Cleanup(mgr.Stop)
	server := NewServer(authSvc, st, mgr, slog.New(slog.DiscardHandler))
	require.NoError(t, server.Restore(t.Context()))
	t.Cleanup(server.Close)
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	t.Run("rejects_bad_credentials", func(t *testing.T) {
		url := "ws" + strings.TrimPrefix(httpServer.URL, "http") + Path
		_, response, err := websocket.DefaultDialer.DialContext(t.Context(), url, nil)
		if response != nil {
			_ = response.Body.Close()
		}
		require.Error(t, err)
		assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
	})

	t.Run("register_backfill_command_reconnect", func(t *testing.T) {
		home := testutil.IsolateHome(t)
		stub := fleettest.New(t, home, fleettest.Options{SessionID: "01REMOTE00000000001", Token: "remote-token"})
		stub.WriteRegistry(t, os.Getpid(), time.Now())
		instances, err := client.DiscoverLive()
		require.NoError(t, err)
		require.Len(t, instances, 1)

		url := "ws" + strings.TrimPrefix(httpServer.URL, "http") + Path
		header := http.Header{"Authorization": []string{"Bearer " + token}}
		dial := func() *websocket.Conn {
			ws, response, err := websocket.DefaultDialer.DialContext(t.Context(), url, header)
			if response != nil {
				_ = response.Body.Close()
			}
			require.NoError(t, err)
			t.Cleanup(func() { _ = ws.Close() })
			return ws
		}
		register := func(ws *websocket.Conn) string {
			conn, hello, err := client.Dial(instances[0].Socket)
			require.NoError(t, err)
			t.Cleanup(conn.Close)
			go conn.Serve(nil)
			snap, entries, watermark, err := conn.Backfill(t.Context())
			require.NoError(t, err)
			inst := instances[0]
			inst.Socket = "/must/not/be/used"
			hello.TranscriptPath = ""
			require.NoError(t, ws.WriteJSON(Frame{Type: TypeHello, Protocol: Protocol,
				Instance: &inst, Hello: &hello,
				Backfill: &Backfill{State: snap, Entries: entries, Watermark: watermark}}))
			var registered Frame
			require.NoError(t, ws.ReadJSON(&registered))
			require.Equal(t, TypeRegistered, registered.Type)
			return registered.SessionID
		}

		ws := dial()
		publicID := register(ws)
		assert.True(t, strings.HasPrefix(publicID, "rem_"))
		require.Eventually(t, func() bool {
			rows := mgr.Sessions()
			return len(rows) == 1 && rows[0].SessionID == publicID && rows[0].State == fleet.ChildOnline &&
				rows[0].HostID == host.ID && rows[0].SpawnedBy == fleet.SpawnedByRemote
		}, 2*time.Second, 10*time.Millisecond)

		// The central server sends a real control call to this connector.
		callDone := make(chan error, 1)
		go func() {
			callDone <- mgr.Submit(t.Context(), publicID, ctl.SubmitParams{Line: "hello", PendingID: "p1"})
		}()
		var call Frame
		require.NoError(t, ws.ReadJSON(&call))
		require.Equal(t, TypeCall, call.Type)
		assert.Equal(t, ctl.MethodAttach, call.Method) // external seat policy
		var attach ctl.AttachParams
		require.NoError(t, json.Unmarshal(call.Params, &attach))
		assert.Equal(t, "swarm", attach.Holder)
		require.NoError(t, ws.WriteJSON(Frame{Type: TypeReply, ID: call.ID,
			Result: json.RawMessage(`{"control":true}`)}))
		require.NoError(t, ws.ReadJSON(&call))
		assert.Equal(t, ctl.MethodSubmit, call.Method)
		require.NoError(t, ws.WriteJSON(Frame{Type: TypeReply, ID: call.ID, Result: json.RawMessage(`{}`)}))
		require.NoError(t, <-callDone)

		// Socket loss is reconnecting, not a local process exit.
		_ = ws.Close()
		require.Eventually(t, func() bool {
			rows := mgr.Sessions()
			return len(rows) == 1 && rows[0].State == fleet.ChildReconnecting
		}, 2*time.Second, 10*time.Millisecond)

		replacement := dial()
		assert.Equal(t, publicID, register(replacement))
		require.Eventually(t, func() bool {
			rows := mgr.Sessions()
			return len(rows) == 1 && rows[0].State == fleet.ChildOnline
		}, 2*time.Second, 10*time.Millisecond)

		// A third overlapping connection replaces the second. Teardown of the
		// second must neither disconnect nor unregister the third.
		third := dial()
		assert.Equal(t, publicID, register(third))
		_ = replacement.WriteJSON(Frame{Type: TypeUnregister})
		_ = replacement.Close()
		require.Eventually(t, func() bool {
			rows := mgr.Sessions()
			return len(rows) == 1 && rows[0].State == fleet.ChildOnline
		}, 2*time.Second, 10*time.Millisecond)
		_ = ws.Close()
		assert.Equal(t, fleet.ChildOnline, mgr.Sessions()[0].State)

		server.RevokeHost(host.ID)
		require.Eventually(t, func() bool { return len(mgr.Sessions()) == 0 }, 2*time.Second, 10*time.Millisecond)
	})
}

func TestAgentRejectsInsecureRemote(t *testing.T) {
	t.Parallel()
	_, err := NewAgent(AgentOptions{Server: "ws://example.com/api/agent", Token: "swa_secret"})
	require.ErrorContains(t, err, "plain ws")
	_, err = NewAgent(AgentOptions{Server: "wss://example.com/api/agent", Token: "swt_user"})
	require.ErrorContains(t, err, "host credential")
}

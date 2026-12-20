package api

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent-swarm/pkg/auth"
	"github.com/jentfoo/ajent-swarm/pkg/fleet"
	"github.com/jentfoo/ajent-swarm/pkg/store"
	"github.com/jentfoo/ajent-swarm/pkg/testutil"
)

// apiChildStore adapts the store to fleet's ChildStore for the test harness.
type apiChildStore struct{ st *store.Store }

func (a apiChildStore) CreateChild(ctx context.Context, rec fleet.ChildRecord) (int64, error) {
	return a.st.CreateChild(ctx, store.Child{
		PID: rec.PID, SessionID: rec.SessionID, SessionName: rec.SessionName, Workspace: rec.Workspace,
		Argv: rec.Argv, LogPath: rec.LogPath, StartedAt: rec.StartedAt, Origin: rec.Origin,
		Oneshot: rec.Oneshot, LaunchMode: rec.LaunchMode, LaunchTarget: rec.LaunchTarget,
		Model: rec.Model, CommandPrefix: rec.CommandPrefix,
	})
}

func (a apiChildStore) CreateChildIfAbsent(ctx context.Context, rec fleet.ChildRecord) (int64, bool, error) {
	_, err := a.st.CreateChild(ctx, store.Child{PID: rec.PID, StartedAt: rec.StartedAt})
	return 0, false, err
}

func (a apiChildStore) UpdateChild(ctx context.Context, rec fleet.ChildRecord) error {
	return a.st.UpdateChild(ctx, store.Child{
		ID: rec.ID, SessionID: rec.SessionID, LogPath: rec.LogPath, ExitedAt: rec.ExitedAt,
		ExitCode: rec.ExitCode, ExitNote: rec.ExitNote, LogTail: rec.LogTail, Oneshot: rec.Oneshot,
	})
}

func (a apiChildStore) DeleteChild(ctx context.Context, id int64) error {
	return a.st.DeleteChild(ctx, id)
}

func (a apiChildStore) Children(ctx context.Context) ([]fleet.ChildRecord, error) {
	rows, err := a.st.Children(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]fleet.ChildRecord, 0, len(rows))
	for _, ch := range rows {
		out = append(out, fleet.ChildRecord{
			ID: ch.ID, PID: ch.PID, SessionID: ch.SessionID, SessionName: ch.SessionName,
			Workspace: ch.Workspace, Argv: ch.Argv, LogPath: ch.LogPath, StartedAt: ch.StartedAt,
			ExitedAt: ch.ExitedAt, ExitCode: ch.ExitCode, ExitNote: ch.ExitNote, LogTail: ch.LogTail,
			Origin: ch.Origin, Oneshot: ch.Oneshot, LaunchMode: ch.LaunchMode,
			LaunchTarget: ch.LaunchTarget, Model: ch.Model, CommandPrefix: ch.CommandPrefix,
		})
	}
	return out, nil
}

// apiRecoveryStore adapts the store to fleet's RecoveryStore.
type apiRecoveryStore struct{ st *store.Store }

func (a apiRecoveryStore) LoadRecovery(ctx context.Context) (fleet.RecoveryRecord, bool, error) {
	rec, ok, err := a.st.LoadRecovery(ctx)
	return fleet.RecoveryRecord{
		State: rec.State, CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
		ResolvedAt: rec.ResolvedAt, Payload: rec.Payload,
	}, ok, err
}

func (a apiRecoveryStore) SaveRecovery(ctx context.Context, rec fleet.RecoveryRecord) error {
	return a.st.SaveRecovery(ctx, store.Recovery{
		State: rec.State, CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
		ResolvedAt: rec.ResolvedAt, Payload: rec.Payload,
	})
}

func (a apiRecoveryStore) RebindSession(ctx context.Context, oldID, newID string) error {
	return a.st.RebindSession(ctx, oldID, newID)
}

// newRecoveryAPI builds a harness whose fleet adopts the store's child rows
// at start, so a dead row seeds a pending recovery.
func newRecoveryAPI(t *testing.T, seed func(ctx context.Context, st *store.Store)) *sessionHarness {
	t.Helper()
	testutil.IsolateHome(t)

	st, err := store.Open(filepath.Join(t.TempDir(), store.FileName))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	if seed != nil {
		seed(t.Context(), st)
	}

	svc, err := auth.NewService(st, auth.WithBcryptCost(4))
	require.NoError(t, err)
	require.NoError(t, svc.EnsureUser(t.Context(), "jent"))

	mgr := fleet.New(fleet.Options{
		Log:           testLogger(),
		PollInterval:  10 * time.Millisecond,
		BackoffBase:   5 * time.Millisecond,
		BackoffMax:    50 * time.Millisecond,
		ChildStore:    apiChildStore{st: st},
		RecoveryStore: apiRecoveryStore{st: st},
	})
	mgr.Start(t.Context())
	t.Cleanup(mgr.Stop)

	server := httptest.NewServer(Handler(Config{Auth: svc, Fleet: mgr, Log: testLogger()}))
	t.Cleanup(server.Close)

	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{Jar: jar}
	bootstrapAndLogin(t, client, server.URL)
	return &sessionHarness{t: t, server: server, client: client, mgr: mgr, st: st}
}

func TestRecoveryEndpoints(t *testing.T) {
	t.Run("without_record", func(t *testing.T) {
		h := newRecoveryAPI(t, nil)
		code, reply := get[fleet.RecoveryReply](h, "/api/recovery")
		require.Equal(t, http.StatusOK, code)
		assert.Empty(t, reply.State)
		assert.Empty(t, reply.Entries)

		code, body := callJSON[errorBody](t, h.client, h.server.URL, http.MethodPost, "/api/recovery/resume", nil)
		requireCoded(h, http.StatusConflict, codeRecoveryNotPending, code, body)
		code, body = callJSON[errorBody](t, h.client, h.server.URL, http.MethodPost, "/api/recovery/skip", nil)
		requireCoded(h, http.StatusConflict, codeRecoveryNotPending, code, body)

		code, me := get[meReply](h, "/api/me")
		require.Equal(t, http.StatusOK, code)
		assert.Empty(t, me.Recovery)
	})

	t.Run("pending_record_gates_and_resumes", func(t *testing.T) {
		h := newRecoveryAPI(t, func(ctx context.Context, st *store.Store) {
			_, err := st.CreateChild(ctx, store.Child{
				PID: deadPIDForAPI(t, ctx), SessionID: "01PENDING00000000001", Workspace: t.TempDir(),
				StartedAt: time.Now().Add(-time.Hour), Model: "anthropic/claude-x",
			})
			require.NoError(t, err)
		})

		code, me := get[meReply](h, "/api/me")
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, fleet.RecoveryStatePending, me.Recovery)

		code, reply := get[fleet.RecoveryReply](h, "/api/recovery")
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, fleet.RecoveryStatePending, reply.State)
		require.Len(t, reply.Entries, 1)
		assert.Equal(t, "01PENDING00000000001", reply.Entries[0].SessionID)
		assert.Equal(t, fleet.RecoveryStatusLost, reply.Entries[0].Status)
		assert.False(t, reply.Entries[0].Resumable)
		assert.Empty(t, reply.Chains)
		assert.Empty(t, reply.Peers)

		// a bad selection refuses with its reason, the record still pending
		code, body := callJSON[errorBody](t, h.client, h.server.URL, http.MethodPost,
			"/api/recovery/resume", map[string]any{"sessionIds": []string{"01NOPE0000000000001"}})
		requireCoded(h, http.StatusBadRequest, codeInvalidRequest, code, body)
		assert.Contains(t, body.Message, "unknown session")

		// the resume answers at once, no ajent binary means the launch fails
		code, reply = post[fleet.RecoveryReply](h, "/api/recovery/resume", nil)
		require.Equal(t, http.StatusAccepted, code)
		assert.Equal(t, fleet.RecoveryStateResuming, reply.State)
		require.Eventually(t, func() bool {
			_, current := get[fleet.RecoveryReply](h, "/api/recovery")
			return current.State == fleet.RecoveryStateResumed
		}, 3*time.Second, 10*time.Millisecond)
		_, current := get[fleet.RecoveryReply](h, "/api/recovery")
		require.Len(t, current.Entries, 1)
		assert.Equal(t, fleet.RecoveryStatusFailed, current.Entries[0].Status)
		assert.NotEmpty(t, current.Entries[0].Detail)

		// a settled record refuses another resume or skip
		code, body = callJSON[errorBody](t, h.client, h.server.URL, http.MethodPost, "/api/recovery/resume", nil)
		requireCoded(h, http.StatusConflict, codeRecoveryNotPending, code, body)
	})

	t.Run("skip_keeps_sessions_lost", func(t *testing.T) {
		h := newRecoveryAPI(t, func(ctx context.Context, st *store.Store) {
			_, err := st.CreateChild(ctx, store.Child{
				PID: deadPIDForAPI(t, ctx), SessionID: "01SKIPPED00000000001", Workspace: t.TempDir(),
				StartedAt: time.Now().Add(-time.Hour),
			})
			require.NoError(t, err)
		})

		code, reply := post[fleet.RecoveryReply](h, "/api/recovery/skip", nil)
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, fleet.RecoveryStateSkipped, reply.State)
		assert.Equal(t, fleet.RecoveryStatusSkipped, reply.Entries[0].Status)

		code, me := get[meReply](h, "/api/me")
		require.Equal(t, http.StatusOK, code)
		assert.Empty(t, me.Recovery) // the gate opens

		code, body := callJSON[errorBody](t, h.client, h.server.URL, http.MethodPost, "/api/recovery/skip", nil)
		requireCoded(h, http.StatusConflict, codeRecoveryNotPending, code, body)
	})

	t.Run("unknown_body_fields_refuse", func(t *testing.T) {
		h := newRecoveryAPI(t, nil)
		code, body := callJSON[errorBody](t, h.client, h.server.URL, http.MethodPost,
			"/api/recovery/resume", map[string]any{"sessions": []string{"x"}})
		requireCoded(h, http.StatusBadRequest, codeInvalidRequest, code, body)
	})
}

// deadPIDForAPI answers a pid no process holds.
func deadPIDForAPI(t *testing.T, ctx context.Context) int {
	t.Helper()
	proc := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	require.NoError(t, proc.Run())
	return proc.Process.Pid
}

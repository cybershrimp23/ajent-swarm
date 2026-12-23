package auth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent-swarm/pkg/store"
)

func TestHosts(t *testing.T) {
	t.Parallel()

	t.Run("credential_is_scoped_and_hashed", func(t *testing.T) {
		svc, st, _ := newTestAuth(t)
		host, token, err := svc.CreateHost(t.Context(), "laptop")
		require.NoError(t, err)
		assert.Greater(t, len(token), 40)
		assert.NotEqual(t, token, host.TokenHash)

		authenticated, err := svc.AuthenticateHost(t.Context(), token)
		require.NoError(t, err)
		assert.Equal(t, host.ID, authenticated.ID)
		_, err = svc.Bearer(t.Context(), token)
		require.ErrorIs(t, err, ErrInvalidSession)

		stored, err := st.HostByID(t.Context(), host.ID)
		require.NoError(t, err)
		assert.NotContains(t, stored.TokenHash, token)
	})

	t.Run("rejects_invalid_credentials", func(t *testing.T) {
		svc, _, _ := newTestAuth(t)
		_, err := svc.AuthenticateHost(t.Context(), "swt_not-a-host")
		require.ErrorIs(t, err, ErrInvalidSession)
		_, err = svc.AuthenticateHost(t.Context(), "swa_not-valid")
		require.ErrorIs(t, err, ErrInvalidSession)
	})

	t.Run("revocation_removes_roster", func(t *testing.T) {
		svc, st, _ := newTestAuth(t)
		host, token, err := svc.CreateHost(t.Context(), "laptop")
		require.NoError(t, err)
		require.NoError(t, st.UpsertRemoteSession(t.Context(), store.RemoteSession{
			HostID: host.ID, NativeID: "native", InstanceToken: "instance", SessionID: "rem_public",
		}))
		removed, err := svc.DeleteHost(t.Context(), host.ID)
		require.NoError(t, err)
		assert.True(t, removed)
		_, err = svc.AuthenticateHost(t.Context(), token)
		require.ErrorIs(t, err, ErrInvalidSession)
		rows, err := st.RemoteSessions(t.Context(), host.ID)
		require.NoError(t, err)
		assert.Empty(t, rows)
	})

	t.Run("validates_names", func(t *testing.T) {
		svc, _, _ := newTestAuth(t)
		_, _, err := svc.CreateHost(t.Context(), " laptop ")
		require.Error(t, err)
		_, _, err = svc.CreateHost(t.Context(), "../laptop")
		require.Error(t, err)
	})
}

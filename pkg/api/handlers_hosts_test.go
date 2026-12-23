package api

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent-swarm/pkg/remote"
)

func TestHostHandlers(t *testing.T) {
	t.Parallel()

	t.Run("requires_user_login", func(t *testing.T) {
		server, client := newTestAPI(t)
		code, _ := callJSON[map[string]string](t, client, server.URL,
			http.MethodPost, "/api/hosts", map[string]string{"name": "laptop"})
		assert.Equal(t, http.StatusServiceUnavailable, code)
		code, _ = callJSON[map[string]string](t, client, server.URL, http.MethodGet, "/api/hosts", nil)
		assert.Equal(t, http.StatusServiceUnavailable, code)
	})

	t.Run("registration_enrolls_once", func(t *testing.T) {
		server, client := newTestAPI(t)
		bootstrapAndLogin(t, client, server.URL)
		code, created := callJSON[hostCreateBody](t, client, server.URL,
			http.MethodPost, "/api/hosts", map[string]string{"name": "laptop"})
		require.Equal(t, http.StatusCreated, code)
		assert.NotEmpty(t, created.Token)
		assert.NotEmpty(t, created.ExpiresAt)
		assert.Contains(t, created.Command, "~/.local/bin/ajent-swarm agent install")
		assert.Contains(t, created.Command, "--registration-token")
		assert.Contains(t, created.Command, created.Token)
		assert.NotContains(t, created.Command, "--registration-token-stdin")

		code, rows := callJSON[[]hostBody](t, client, server.URL, http.MethodGet, "/api/hosts", nil)
		require.Equal(t, http.StatusOK, code)
		assert.Empty(t, rows) // a grant is not an enrolled host until redeemed

		code, enrollment := callJSON[registrationBody](t, &http.Client{}, server.URL,
			http.MethodPost, remote.RegistrationPath, map[string]string{"token": created.Token})
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, "laptop", enrollment.Name)
		assert.NotEmpty(t, enrollment.HostID)
		assert.NotEqual(t, created.Token, enrollment.Token)

		code, _ = callJSON[map[string]string](t, &http.Client{}, server.URL,
			http.MethodPost, remote.RegistrationPath, map[string]string{"token": created.Token})
		assert.Equal(t, http.StatusUnauthorized, code)

		code, rows = callJSON[[]hostBody](t, client, server.URL, http.MethodGet, "/api/hosts", nil)
		require.Equal(t, http.StatusOK, code)
		require.Len(t, rows, 1)
		assert.Equal(t, "laptop", rows[0].Name)

		// A connector credential is not a user API credential.
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/hosts", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+enrollment.Token)
		resp, err := (&http.Client{}).Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

		resp = call(t, client, server.URL, http.MethodDelete, "/api/hosts/"+rows[0].ID, nil)
		t.Cleanup(func() { _ = resp.Body.Close() })
		assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	})
}

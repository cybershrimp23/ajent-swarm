package api

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

	t.Run("creates_lists_and_revokes", func(t *testing.T) {
		server, client := newTestAPI(t)
		bootstrapAndLogin(t, client, server.URL)
		code, created := callJSON[hostCreateBody](t, client, server.URL,
			http.MethodPost, "/api/hosts", map[string]string{"name": "laptop"})
		require.Equal(t, http.StatusCreated, code)
		assert.NotEmpty(t, created.Token)
		assert.Contains(t, created.Command, "--token-stdin")
		assert.NotContains(t, created.Command, created.Token)

		code, rows := callJSON[[]hostBody](t, client, server.URL, http.MethodGet, "/api/hosts", nil)
		require.Equal(t, http.StatusOK, code)
		require.Len(t, rows, 1)
		assert.Equal(t, "laptop", rows[0].Name)
		assert.False(t, rows[0].Connected)

		// A connector credential is not a user API credential.
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/hosts", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+created.Token)
		resp, err := (&http.Client{}).Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

		resp = call(t, client, server.URL, http.MethodDelete, "/api/hosts/"+rows[0].ID, nil)
		t.Cleanup(func() { _ = resp.Body.Close() })
		assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	})
}

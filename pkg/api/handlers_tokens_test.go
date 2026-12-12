package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent-swarm/pkg/auth"
	"github.com/jentfoo/ajent-swarm/pkg/store"
)

func TestTokenHandlers(t *testing.T) {
	t.Parallel()

	// each case runs against its own server so ordering cannot matter
	newAuthed := func(t *testing.T) (string, *http.Client) {
		t.Helper()
		server, client := newTestAPI(t)
		bootstrapAndLogin(t, client, server.URL)
		return server.URL, client
	}

	t.Run("create_returns_the_secret_once", func(t *testing.T) {
		base, client := newAuthed(t)

		code, body := callJSON[map[string]string](t, client, base,
			http.MethodPost, "/api/tokens", map[string]string{"name": "ci"})
		require.Equal(t, http.StatusCreated, code)
		assert.NotEmpty(t, body["token"])
		assert.True(t, strings.HasPrefix(body["token"], "swt_"))

		code, _ = callJSON[map[string]string](t, client, base,
			http.MethodPost, "/api/tokens", map[string]string{"name": "ci"})
		assert.Equal(t, http.StatusConflict, code)
	})

	t.Run("list_omits_secrets", func(t *testing.T) {
		base, client := newAuthed(t)
		code, _ := callJSON[map[string]string](t, client, base,
			http.MethodPost, "/api/tokens", map[string]string{"name": "ci"})
		require.Equal(t, http.StatusCreated, code)

		code, body := callJSON[[]map[string]any](t, client, base, http.MethodGet, "/api/tokens", nil)
		require.Equal(t, http.StatusOK, code)
		require.Len(t, body, 1)
		assert.Equal(t, "ci", body[0]["name"])
		assert.NotContains(t, body[0], "token")
	})

	t.Run("invalid_names_rejected", func(t *testing.T) {
		base, client := newAuthed(t)

		code, _ := callJSON[struct{}](t, client, base,
			http.MethodPost, "/api/tokens", map[string]string{"name": "has space"})
		assert.Equal(t, http.StatusBadRequest, code)
	})

	t.Run("server_fault_maps_to_500", func(t *testing.T) {
		// a store the test closes forces CreateToken down its failure path,
		// answering 400 would blame the client for a swarm-side fault
		st, err := store.Open(filepath.Join(t.TempDir(), store.FileName))
		require.NoError(t, err)
		svc, err := auth.NewService(st)
		require.NoError(t, err)
		require.NoError(t, st.Close())

		srv := &apiServer{auth: svc}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/tokens",
			strings.NewReader(`{"name":"ci"}`))
		rec := httptest.NewRecorder()
		srv.handleTokenCreate(rec, req)

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		var body struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, codeInternalError, body.Error)
		assert.NotContains(t, body.Message, "sql:") // internals stay out of the reply
	})

	t.Run("delete_revokes", func(t *testing.T) {
		base, client := newAuthed(t)
		code, _ := callJSON[map[string]string](t, client, base,
			http.MethodPost, "/api/tokens", map[string]string{"name": "ci"})
		require.Equal(t, http.StatusCreated, code)

		code, _ = callJSON[struct{}](t, client, base, http.MethodDelete, "/api/tokens/ci", nil)
		require.Equal(t, http.StatusNoContent, code)

		code, _ = callJSON[struct{}](t, client, base, http.MethodDelete, "/api/tokens/ci", nil)
		assert.Equal(t, http.StatusNotFound, code)
	})
}

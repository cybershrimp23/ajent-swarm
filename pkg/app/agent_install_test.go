package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent-swarm/pkg/remote"
)

func TestInstallAgent(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, remote.RegistrationPath, r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		assert.Equal(t, "swr_once", body["token"])
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hostId":"host_1","name":"laptop","token":"swa_shared"}`))
	}))
	t.Cleanup(server.Close)

	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	unitDir := filepath.Join(root, "units")
	var calls [][]string
	err := InstallAgent(t.Context(), AgentInstallOptions{
		Server:            "ws" + strings.TrimPrefix(server.URL, "http") + remote.Path,
		RegistrationToken: "swr_once", ConfigDir: configDir, UnitDir: unitDir,
		Systemctl: func(_ context.Context, args ...string) error {
			calls = append(calls, append([]string(nil), args...))
			return nil
		},
	})
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"--user", "daemon-reload"}, {"--user", "enable", "--now", agentUnitName}}, calls)

	configPath := filepath.Join(configDir, agentConfigName)
	info, err := os.Stat(configPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	enrollment, err := loadEnrollment(configPath)
	require.NoError(t, err)
	assert.Equal(t, "swa_shared", enrollment.Token)
	assert.Equal(t, "host_1", enrollment.HostID)
	unit, err := os.ReadFile(filepath.Join(unitDir, agentUnitName))
	require.NoError(t, err)
	assert.Contains(t, string(unit), "agent --config")
	assert.Contains(t, string(unit), "WantedBy=default.target")
	assert.NotContains(t, string(unit), "swa_shared")
}

func TestSystemdQuote(t *testing.T) {
	t.Parallel()
	assert.Equal(t, `"a b\\c\"d%%e$$f\ng"`, systemdQuote("a b\\c\"d%e$f\ng"))
}

func TestInstallAgentDoesNotReplaceConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, agentConfigName)
	require.NoError(t, os.WriteFile(path, []byte("keep"), 0o600))
	err := InstallAgent(t.Context(), AgentInstallOptions{ConfigDir: dir, Server: "wss://example.com", RegistrationToken: "swr_once"})
	require.ErrorContains(t, err, "already configured")
	data, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, "keep", string(data))
}

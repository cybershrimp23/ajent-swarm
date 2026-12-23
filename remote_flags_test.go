package main

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAgentInstallRequiresInlineToken(t *testing.T) {
	var stderr strings.Builder
	code := agentInstallRun([]string{"--server", "wss://swarm.internal/api/agent"}, strings.NewReader(""), io.Discard, &stderr)
	require.Equal(t, exitUsage, code)
	require.Contains(t, stderr.String(), "--registration-token TOKEN")

	stderr.Reset()
	code = agentInstallRun([]string{"--server", "wss://swarm.internal/api/agent", "--registration-token-stdin"}, strings.NewReader(""), io.Discard, &stderr)
	require.Equal(t, exitUsage, code)
}

func TestValidateAgentInvocation(t *testing.T) {
	t.Setenv("AJENT_SWARM_HOST_TOKEN", "")
	require.NoError(t, validateAgentInvocation("", "/tmp/agent.json", ""))
	require.NoError(t, validateAgentInvocation("wss://swarm.internal/api/agent", "", "swa_secret"))
}

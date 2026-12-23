package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateAgentInvocation(t *testing.T) {
	t.Setenv("AJENT_SWARM_HOST_TOKEN", "")
	require.NoError(t, validateAgentInvocation("", "/tmp/agent.json", ""))
	require.NoError(t, validateAgentInvocation("wss://swarm.internal/api/agent", "", "swa_secret"))
}

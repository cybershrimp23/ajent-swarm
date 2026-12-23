package remote

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegistrationURL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		server string
		want   string
	}{
		{name: "websocket", server: "wss://swarm.internal/api/agent", want: "https://swarm.internal/api/agent/register"},
		{name: "https", server: "https://swarm.internal", want: "https://swarm.internal/api/agent/register"},
		{name: "subpath", server: "wss://swarm.internal/swarm/api/agent", want: "https://swarm.internal/swarm/api/agent/register"},
		{name: "loopback", server: "ws://127.0.0.1:8282/api/agent", want: "http://127.0.0.1:8282/api/agent/register"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := registrationURL(test.server)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
	_, err := registrationURL("ws://swarm.internal/api/agent")
	require.ErrorContains(t, err, "loopback")
}

package auth

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jentfoo/ajent-swarm/pkg/store"
)

func TestRegistrationTokens(t *testing.T) {
	t.Parallel()

	t.Run("redeems_once", func(t *testing.T) {
		svc, _, clock := newTestAuth(t)
		grant, expires, err := svc.CreateRegistrationToken(t.Context(), "laptop")
		require.NoError(t, err)
		assert.Equal(t, clock.Now().Add(RegistrationTokenTTL), expires)
		host, secret, err := svc.RedeemRegistrationToken(t.Context(), grant)
		require.NoError(t, err)
		assert.Equal(t, "laptop", host.Name)
		_, err = svc.AuthenticateHost(t.Context(), secret)
		require.NoError(t, err)
		_, _, err = svc.RedeemRegistrationToken(t.Context(), grant)
		require.ErrorIs(t, err, ErrRegistrationInvalid)
		_, err = svc.AuthenticateHost(t.Context(), grant)
		require.ErrorIs(t, err, ErrInvalidSession)
		_, err = svc.Bearer(t.Context(), grant)
		require.ErrorIs(t, err, ErrInvalidSession)
	})

	t.Run("expires_after_one_hour", func(t *testing.T) {
		svc, _, clock := newTestAuth(t)
		grant, _, err := svc.CreateRegistrationToken(t.Context(), "laptop")
		require.NoError(t, err)
		clock.Advance(RegistrationTokenTTL)
		_, _, err = svc.RedeemRegistrationToken(t.Context(), grant)
		require.ErrorIs(t, err, ErrRegistrationInvalid)
	})

	t.Run("existing_host_conflict", func(t *testing.T) {
		svc, _, _ := newTestAuth(t)
		_, _, err := svc.CreateHost(t.Context(), "laptop")
		require.NoError(t, err)
		_, _, err = svc.CreateRegistrationToken(t.Context(), "laptop")
		require.ErrorIs(t, err, store.ErrConflict)
	})

	t.Run("expired_grant_name_can_be_reused", func(t *testing.T) {
		svc, _, clock := newTestAuth(t)
		_, _, err := svc.CreateRegistrationToken(t.Context(), "laptop")
		require.NoError(t, err)
		clock.Advance(RegistrationTokenTTL)
		_, _, err = svc.CreateRegistrationToken(t.Context(), "laptop")
		require.NoError(t, err)
	})

	t.Run("concurrent_redemption_has_one_winner", func(t *testing.T) {
		svc, _, _ := newTestAuth(t)
		grant, _, err := svc.CreateRegistrationToken(t.Context(), "laptop")
		require.NoError(t, err)
		const attempt = 2
		var wg sync.WaitGroup
		results := make(chan error, attempt)
		for range attempt {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, err := svc.RedeemRegistrationToken(t.Context(), grant)
				results <- err
			}()
		}
		wg.Wait()
		close(results)
		var succeeded, failed int
		for err := range results {
			if err == nil {
				succeeded++
			} else {
				failed++
				require.ErrorIs(t, err, ErrRegistrationInvalid)
			}
		}
		assert.Equal(t, 1, succeeded)
		assert.Equal(t, 1, failed)
	})
}

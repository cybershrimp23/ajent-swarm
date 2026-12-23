package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jentfoo/ajent-swarm/pkg/store"
)

const (
	HostTokenPrefix         = "swa_"
	RegistrationTokenPrefix = "swr_"
	RegistrationTokenTTL    = time.Hour
)

var hostNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,63}$`)

// ValidateHostName reports whether a connector display name is acceptable.
func ValidateHostName(name string) error {
	if !hostNamePattern.MatchString(name) || strings.TrimSpace(name) != name {
		return errors.New("host names are 1-64 characters and may contain letters, digits, dot, underscore, dash or space")
	}
	return nil
}

var ErrRegistrationInvalid = errors.New("registration token is invalid, expired, or already used")

// CreateRegistrationToken creates a one-hour, one-time enrollment grant.
func (s *Service) CreateRegistrationToken(ctx context.Context, name string) (string, time.Time, error) {
	if err := ValidateHostName(name); err != nil {
		return "", time.Time{}, err
	}
	raw, err := newSecret()
	if err != nil {
		return "", time.Time{}, err
	}
	secret := RegistrationTokenPrefix + raw
	now := s.now()
	expires := now.Add(RegistrationTokenTTL)
	token := store.RegistrationToken{TokenHash: hashSecret(secret), Name: name,
		CreatedAt: now, ExpiresAt: expires}
	if err := s.st.CreateRegistrationToken(ctx, token); err != nil {
		return "", time.Time{}, err
	}
	return secret, expires, nil
}

// RedeemRegistrationToken atomically consumes a grant and returns its host credential.
func (s *Service) RedeemRegistrationToken(ctx context.Context, secret string) (store.Host, string, error) {
	if !strings.HasPrefix(secret, RegistrationTokenPrefix) {
		return store.Host{}, "", ErrRegistrationInvalid
	}
	grant, err := s.st.RegistrationTokenByHash(ctx, hashSecret(secret))
	if errors.Is(err, store.ErrNotFound) {
		return store.Host{}, "", ErrRegistrationInvalid
	}
	if err != nil {
		return store.Host{}, "", err
	}
	host, hostSecret, err := s.newHostCredential(grant.Name)
	if err != nil {
		return store.Host{}, "", err
	}
	if err := s.st.RedeemRegistrationToken(ctx, hashSecret(secret), s.now(), host); err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) {
			return store.Host{}, "", ErrRegistrationInvalid
		}
		return store.Host{}, "", err
	}
	return host, hostSecret, nil
}

// CreateHost enrolls a connector and returns its plaintext token once.
func (s *Service) CreateHost(ctx context.Context, name string) (store.Host, string, error) {
	host, secret, err := s.newHostCredential(name)
	if err != nil {
		return store.Host{}, "", err
	}
	if err := s.st.CreateHost(ctx, host); err != nil {
		return store.Host{}, "", err
	}
	return host, secret, nil
}

func (s *Service) newHostCredential(name string) (store.Host, string, error) {
	if err := ValidateHostName(name); err != nil {
		return store.Host{}, "", err
	}
	raw := make([]byte, secretLen)
	if _, err := rand.Read(raw); err != nil {
		return store.Host{}, "", fmt.Errorf("read crypto/rand: %w", err)
	}
	id := make([]byte, 12)
	if _, err := rand.Read(id); err != nil {
		return store.Host{}, "", fmt.Errorf("read crypto/rand: %w", err)
	}
	secret := HostTokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	host := store.Host{
		ID: "host_" + hex.EncodeToString(id), Name: name,
		TokenHash: hashSecret(secret), CreatedAt: s.now(),
	}
	return host, secret, nil
}

// Hosts lists enrolled connectors without credentials.
func (s *Service) Hosts(ctx context.Context) ([]store.Host, error) { return s.st.Hosts(ctx) }

// DeleteHost revokes a connector and removes its roster.
func (s *Service) DeleteHost(ctx context.Context, id string) (bool, error) {
	return s.st.DeleteHost(ctx, id)
}

// AuthenticateHost validates a connector-only bearer credential.
func (s *Service) AuthenticateHost(ctx context.Context, raw string) (store.Host, error) {
	if !strings.HasPrefix(raw, HostTokenPrefix) {
		return store.Host{}, ErrInvalidSession
	}
	host, err := s.st.HostByHash(ctx, hashSecret(raw))
	if errors.Is(err, store.ErrNotFound) {
		return store.Host{}, ErrInvalidSession
	}
	if err != nil {
		return store.Host{}, err
	}
	now := s.now()
	if host.LastUsed.IsZero() || now.Sub(host.LastUsed) >= s.slideEvery {
		if err := s.st.TouchHost(ctx, host.ID, now); err != nil {
			return store.Host{}, err
		}
	}
	return host, nil
}

// TouchRemoteHost refreshes last-used on an authenticated long-lived socket.
func (s *Service) TouchRemoteHost(ctx context.Context, id string, at time.Time) error {
	return s.st.TouchHost(ctx, id, at)
}

// RemoteSessions loads a host's persisted roster.
func (s *Service) RemoteSessions(ctx context.Context, hostID string) ([]store.RemoteSession, error) {
	return s.st.RemoteSessions(ctx, hostID)
}

// SaveRemoteSession persists one connector roster update.
func (s *Service) SaveRemoteSession(ctx context.Context, row store.RemoteSession) error {
	return s.st.UpsertRemoteSession(ctx, row)
}

// DeleteRemoteSession removes an explicitly ended remote registration.
func (s *Service) DeleteRemoteSession(ctx context.Context, hostID, nativeID, token string) error {
	return s.st.DeleteRemoteSession(ctx, hostID, nativeID, token)
}

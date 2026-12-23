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

const HostTokenPrefix = "swa_"

var hostNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,63}$`)

// ValidateHostName reports whether a connector display name is acceptable.
func ValidateHostName(name string) error {
	if !hostNamePattern.MatchString(name) || strings.TrimSpace(name) != name {
		return errors.New("host names are 1-64 characters and may contain letters, digits, dot, underscore, dash or space")
	}
	return nil
}

// CreateHost enrolls a connector and returns its plaintext token once.
func (s *Service) CreateHost(ctx context.Context, name string) (store.Host, string, error) {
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
	if err := s.st.CreateHost(ctx, host); err != nil {
		return store.Host{}, "", err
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

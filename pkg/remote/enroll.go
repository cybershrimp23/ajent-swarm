package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
	schemeWS    = "ws"
	schemeWSS   = "wss"
)

// Enrollment is the credential and server identity saved by agent install.
type Enrollment struct {
	Server string `json:"server"`
	HostID string `json:"hostId"`
	Name   string `json:"name"`
	Token  string `json:"token"`
}

// Redeem exchanges a one-time registration token for a shared host secret.
func Redeem(ctx context.Context, client *http.Client, server, registrationToken string) (Enrollment, error) {
	server, err := normalizeAgentServer(server)
	if err != nil {
		return Enrollment{}, err
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			}}
	}
	endpoint, err := registrationURL(server)
	if err != nil {
		return Enrollment{}, err
	}
	body, err := json.Marshal(map[string]string{"token": strings.TrimSpace(registrationToken)})
	if err != nil {
		return Enrollment{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return Enrollment{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return Enrollment{}, fmt.Errorf("redeem registration token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode == http.StatusUnauthorized {
			return Enrollment{}, errors.New("registration token is invalid, expired, or already used; ask the central user for a new one")
		}
		return Enrollment{}, fmt.Errorf("registration endpoint answered HTTP %d", resp.StatusCode)
	}
	var reply struct {
		HostID string `json:"hostId"`
		Name   string `json:"name"`
		Token  string `json:"token"`
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&reply); err != nil {
		return Enrollment{}, fmt.Errorf("decode registration reply: %w", err)
	}
	if reply.HostID == "" || reply.Name == "" || !strings.HasPrefix(reply.Token, "swa_") {
		return Enrollment{}, errors.New("central server returned an invalid enrollment")
	}
	return Enrollment{Server: server, HostID: reply.HostID, Name: reply.Name, Token: reply.Token}, nil
}

func normalizeAgentServer(server string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(server))
	if err != nil || u.Host == "" {
		return "", errors.New("invalid central server URL")
	}
	switch u.Scheme {
	case schemeHTTPS:
		u.Scheme = schemeWSS
	case schemeHTTP:
		u.Scheme = schemeWS
	case schemeWSS, schemeWS:
	default:
		return "", errors.New("central server URL must use wss:// or https://")
	}
	if u.Scheme == schemeWS && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
		return "", errors.New("plain ws:// is only allowed for loopback development")
	}
	if u.Path == "" {
		u.Path = Path
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func registrationURL(server string) (string, error) {
	u, err := url.Parse(server)
	if err != nil || u.Host == "" {
		return "", errors.New("invalid central server URL")
	}
	switch u.Scheme {
	case schemeWSS:
		u.Scheme = schemeHTTPS
	case schemeWS:
		u.Scheme = schemeHTTP
	case schemeHTTPS, schemeHTTP:
	default:
		return "", errors.New("central server URL must use wss:// or https://")
	}
	if (u.Scheme == schemeHTTP) && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
		return "", errors.New("plain http:// registration is only allowed for loopback development")
	}
	if strings.HasSuffix(u.Path, Path) {
		u.Path = strings.TrimSuffix(u.Path, Path) + RegistrationPath
	} else {
		u.Path = strings.TrimSuffix(u.Path, "/") + RegistrationPath
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

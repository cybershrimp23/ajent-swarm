package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jentfoo/ajent-swarm/pkg/auth"
	"github.com/jentfoo/ajent-swarm/pkg/remote"
	"github.com/jentfoo/ajent-swarm/pkg/store"
)

// AgentOptions configures the outbound-only connector process.
type AgentOptions struct {
	Server     string
	Token      string
	ConfigPath string
}

// RunAgent connects local ajent sessions to a central swarm until signaled.
func RunAgent(opts AgentOptions, stderr io.Writer) int {
	explicitConfig := opts.ConfigPath != ""
	if opts.Token == "" {
		opts.Token = os.Getenv("AJENT_SWARM_HOST_TOKEN")
	}
	if explicitConfig || (opts.Server == "" && opts.Token == "") {
		if opts.ConfigPath == "" {
			if dir, err := agentConfigDir(""); err == nil {
				opts.ConfigPath = filepath.Join(dir, agentConfigName)
			}
		}
		if opts.ConfigPath != "" {
			enrollment, err := loadEnrollment(opts.ConfigPath)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "ajent-swarm: %v\n", err)
				return 2
			}
			opts.Server, opts.Token = enrollment.Server, enrollment.Token
		}
	}
	opts.Token = strings.TrimSpace(opts.Token)
	log := slog.New(slog.NewTextHandler(stderr, nil))
	agent, err := remote.NewAgent(remote.AgentOptions{Server: opts.Server, Token: opts.Token, Log: log})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ajent-swarm: %v\n", err)
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := agent.Run(ctx); err != nil {
		_, _ = fmt.Fprintf(stderr, "ajent-swarm agent: %v\n", err)
		return 1
	}
	return 0
}

// AddHost enrolls a connector using the central state database directly.
// Normal remote administration should use the authenticated Add host UI/API.
func AddHost(stateDir, name string, stdout, stderr io.Writer) int {
	if name == "" {
		_, _ = fmt.Fprintln(stderr, "ajent-swarm: host name is required")
		return 2
	}
	dir, _, err := ensureStateDir(stateDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ajent-swarm: %v\n", err)
		return 1
	}
	lock, err := acquireInstanceLock(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ajent-swarm: add-host requires the central service to be stopped: %v\n", err)
		return 1
	}
	defer func() { _ = lock.Close() }()
	st, err := store.Open(filepath.Join(dir, store.FileName))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ajent-swarm: %v\n", err)
		return 1
	}
	defer func() { _ = st.Close() }()
	svc, err := auth.NewService(st)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ajent-swarm: %v\n", err)
		return 1
	}
	token, expires, err := svc.CreateRegistrationToken(context.Background(), name)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ajent-swarm: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Registration for %s created. One-time token (shown once): %s\nExpires: %s\n", name, token, expires.Format(time.RFC3339))
	return 0
}

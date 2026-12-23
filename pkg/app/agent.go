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

	"github.com/jentfoo/ajent-swarm/pkg/auth"
	"github.com/jentfoo/ajent-swarm/pkg/remote"
	"github.com/jentfoo/ajent-swarm/pkg/store"
)

// AgentOptions configures the outbound-only connector process.
type AgentOptions struct {
	Server string
	Token  string
}

// RunAgent connects local ajent sessions to a central swarm until signaled.
func RunAgent(opts AgentOptions, stderr io.Writer) int {
	if opts.Token == "" {
		opts.Token = os.Getenv("AJENT_SWARM_HOST_TOKEN")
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
	host, token, err := svc.CreateHost(context.Background(), name)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ajent-swarm: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Host %s (%s) enrolled.\nToken (shown once): %s\n", host.Name, host.ID, token)
	return 0
}

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/pflag"

	"github.com/jentfoo/ajent-swarm/pkg/app"
)

func agentRun(argv []string, stdin io.Reader, stderr io.Writer) int {
	var server, token, configPath string
	var tokenStdin bool
	fs := pflag.NewFlagSet("agent", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&server, "server", "", "central connector URL (wss://host/api/agent)")
	fs.StringVar(&token, "token", "", "host credential (or AJENT_SWARM_HOST_TOKEN)")
	fs.StringVar(&configPath, "config", "", "saved agent credential (default ~/.config/ajent-swarm/agent.json)")
	fs.BoolVar(&tokenStdin, "token-stdin", false, "read the host credential from stdin")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return 0
		}
		return exitUsage
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "ajent-swarm: unexpected argument %q\n", fs.Arg(0))
		return exitUsage
	}
	if err := validateAgentInvocation(server, configPath, token); err != nil {
		_, _ = fmt.Fprintln(stderr, "ajent-swarm:", err)
		return exitUsage
	}
	if tokenStdin {
		if token != "" {
			_, _ = fmt.Fprintln(stderr, "ajent-swarm: use only one of --token and --token-stdin")
			return exitUsage
		}
		_, _ = fmt.Fprint(stderr, "Host token: ")
		raw, err := bufio.NewReader(io.LimitReader(stdin, 4096)).ReadString('\n')
		if err != nil && len(raw) == 0 {
			_, _ = fmt.Fprintf(stderr, "ajent-swarm: read token: %v\n", err)
			return exitUsage
		}
		token = raw
	}
	return app.RunAgent(app.AgentOptions{Server: server, Token: token, ConfigPath: configPath}, stderr)
}

func validateAgentInvocation(server, configPath, token string) error {
	if server != "" || configPath != "" || token != "" || os.Getenv("AJENT_SWARM_HOST_TOKEN") != "" {
		return nil
	}
	if _, err := os.Stat(app.DefaultAgentConfigPath()); err != nil {
		return errors.New("--server is required without a saved config")
	}
	return nil
}

func agentInstallRun(argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var server, token, configDir, unitDir string
	var tokenStdin bool
	fs := pflag.NewFlagSet("agent install", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&server, "server", "", "central connector URL (wss://host/api/agent)")
	fs.StringVar(&token, "registration-token", "", "one-time registration token")
	fs.BoolVar(&tokenStdin, "registration-token-stdin", false, "read the one-time registration token from stdin")
	fs.StringVar(&configDir, "config-dir", "", "credential directory override")
	fs.StringVar(&unitDir, "unit-dir", "", "systemd user unit directory override")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return 0
		}
		return exitUsage
	}
	if fs.NArg() != 0 || server == "" {
		_, _ = fmt.Fprintln(stderr, "ajent-swarm: usage: agent install --server URL [--registration-token TOKEN | --registration-token-stdin]")
		return exitUsage
	}
	if tokenStdin {
		if token != "" {
			_, _ = fmt.Fprintln(stderr, "ajent-swarm: use only one registration token input")
			return exitUsage
		}
		_, _ = fmt.Fprint(stderr, "Registration token: ")
		raw, err := bufio.NewReader(io.LimitReader(stdin, 4096)).ReadString('\n')
		if err != nil && len(raw) == 0 {
			_, _ = fmt.Fprintf(stderr, "ajent-swarm: read registration token: %v\n", err)
			return exitUsage
		}
		token = raw
	}
	err := app.InstallAgent(context.Background(), app.AgentInstallOptions{
		Server: server, RegistrationToken: token, ConfigDir: configDir, UnitDir: unitDir, Stdout: stdout,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ajent-swarm: %v\n", err)
		return 1
	}
	return 0
}

func addHostRun(argv []string, stdout, stderr io.Writer) int {
	var state, name string
	fs := pflag.NewFlagSet("add-host", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&state, "state", "", "central state directory")
	fs.StringVar(&name, "name", "", "remote host display name")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return 0
		}
		return exitUsage
	}
	if fs.NArg() > 1 || (fs.NArg() == 1 && name != "") {
		_, _ = fmt.Fprintln(stderr, "ajent-swarm: usage: add-host [--state dir] --name host")
		return exitUsage
	}
	if fs.NArg() == 1 {
		name = fs.Arg(0)
	}
	return app.AddHost(state, name, stdout, stderr)
}

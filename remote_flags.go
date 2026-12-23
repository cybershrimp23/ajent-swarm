package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/pflag"

	"github.com/jentfoo/ajent-swarm/pkg/app"
)

func agentRun(argv []string, stdin io.Reader, stderr io.Writer) int {
	var server, token string
	var tokenStdin bool
	fs := pflag.NewFlagSet("agent", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&server, "server", "", "central connector URL (wss://host/api/agent)")
	fs.StringVar(&token, "token", "", "host credential (or AJENT_SWARM_HOST_TOKEN)")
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
	if server == "" {
		_, _ = fmt.Fprintln(stderr, "ajent-swarm: --server is required")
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
	return app.RunAgent(app.AgentOptions{Server: server, Token: token}, stderr)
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

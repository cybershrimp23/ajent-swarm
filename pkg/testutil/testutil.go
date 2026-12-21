// Package testutil keeps tests off the developer's real ajent home. Fleet
// attach and saved-session review resolve AJENT_HOME, so leaving it unset
// points default discovery and transcript listing at ~/.ajent.
package testutil

import (
	"os"
	"testing"

	"github.com/jentfoo/ajent/pkg/paths"
)

// IsolateHome pins AJENT_HOME to a fresh short temp directory and returns
// it, so discovery and saved-session reads stay off the real home. The dir
// name stays short because control socket paths cap at ~108 bytes. Tests
// needing a specific home call t.Setenv again with their own.
func IsolateHome(t *testing.T) string {
	t.Helper()
	home := IsolateDir(t)
	t.Setenv(paths.EnvHome, home)
	return home
}

// IsolateDir returns a fresh short temp directory without pinning any
// environment variable, so tests that inject their home explicitly can run
// in parallel. The name stays short because control socket paths cap at
// ~108 bytes.
func IsolateDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "swarm-t")
	if err != nil {
		t.Fatalf("create isolated temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

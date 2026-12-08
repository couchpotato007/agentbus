// Package daemontest starts throwaway daemons for tests.
package daemontest

import (
	"os"
	"path/filepath"
	"testing"

	"agentbus/internal/config"
	"agentbus/internal/daemon"
)

// Config returns a valid config rooted in a short temp dir (Unix socket
// paths are limited to 108 bytes).
func Config(t testing.TB) config.Config {
	t.Helper()
	root, err := os.MkdirTemp("", "ab")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	return config.Config{
		SocketRoot: filepath.Join(root, "bus"),
		WorkRoot:   filepath.Join(root, "work"),
		Limits:     config.DefaultLimits,
	}
}

// New starts a daemon with cfg (or Config(t) if nil) and closes it on cleanup.
func New(t testing.TB, cfg *config.Config) *daemon.Daemon {
	t.Helper()
	if cfg == nil {
		c := Config(t)
		cfg = &c
	}
	d, err := daemon.New(*cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

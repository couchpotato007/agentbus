// Package config loads the daemon's JSON config. It is the only source of
// executables the daemon runs: API calls name a profile, never a path.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// StorePrefix is where profile executables must live. Tests may change it.
var StorePrefix = "/nix/store/"

type Limits struct {
	MaxWorkers     int `json:"max_workers"`
	MaxQueue       int `json:"max_queue"`        // per mailbox and for the event queue
	MaxWaitS       int `json:"max_wait_s"`       // cap for long-polls
	AnswerTimeoutS int `json:"answer_timeout_s"` // unanswered question → timeout event
	CheckTimeoutS  int `json:"check_timeout_s"`  // per check command
}

var DefaultLimits = Limits{MaxWorkers: 8, MaxQueue: 256, MaxWaitS: 600, AnswerTimeoutS: 1800, CheckTimeoutS: 1800}

type Profile struct {
	Wrapper string `json:"wrapper"`        // jailed worker, started with cwd = checkout
	Repo    string `json:"repo,omitempty"` // source repo cloned per worker; default: daemon's cwd
	// Checks run on done, each as argv (no shell) through CheckWrapper, a
	// jail with cwd = checkout. The daemon also runs git diff through it:
	// the checkout's git config is worker-controlled and must not run on the host.
	Checks       [][]string `json:"checks,omitempty"`
	CheckWrapper string     `json:"check_wrapper"`
	// Attach, if set, is a jailed TUI client that `agentbus attach` starts on
	// the host with --server URL --session ID of a running worker.
	Attach string `json:"attach,omitempty"`
}

type Config struct {
	SocketRoot string             `json:"socket_root,omitempty"` // default $XDG_RUNTIME_DIR/agentbus
	WorkRoot   string             `json:"work_root,omitempty"`   // default $XDG_DATA_HOME/agentbus/work
	Limits     Limits             `json:"limits"`
	Profiles   map[string]Profile `json:"profiles"`
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// Load reads path (if non-empty) strictly; call Finish before use.
func Load(path string) (Config, error) {
	c := Config{Limits: DefaultLimits}
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return c, err
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return c, fmt.Errorf("%s: %w", path, err)
		}
	}
	return c, nil
}

// Finish fills unset paths from the XDG environment and validates.
func (c *Config) Finish() error {
	if c.SocketRoot == "" {
		rt := os.Getenv("XDG_RUNTIME_DIR")
		if rt == "" {
			return fmt.Errorf("XDG_RUNTIME_DIR unset; set socket_root")
		}
		c.SocketRoot = filepath.Join(rt, "agentbus")
	}
	if c.WorkRoot == "" {
		data := os.Getenv("XDG_DATA_HOME")
		if data == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			data = filepath.Join(home, ".local", "share")
		}
		c.WorkRoot = filepath.Join(data, "agentbus", "work")
	}
	// A profile without repo works on the project the daemon was started in.
	for name, p := range c.Profiles {
		if p.Repo == "" {
			wd, err := os.Getwd()
			if err != nil {
				return err
			}
			p.Repo = wd
			c.Profiles[name] = p
		}
	}
	return c.Validate()
}

func (c *Config) Validate() error {
	l := c.Limits
	if l.MaxWorkers < 1 || l.MaxQueue < 1 || l.MaxWaitS < 1 || l.AnswerTimeoutS < 1 || l.CheckTimeoutS < 1 {
		return fmt.Errorf("limits must all be >= 1: %+v", l)
	}
	for _, p := range []string{c.SocketRoot, c.WorkRoot} {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("path %q must be absolute", p)
		}
	}
	for name, p := range c.Profiles {
		if !nameRE.MatchString(name) {
			return fmt.Errorf("invalid profile name %q", name)
		}
		if err := storePath(p.Wrapper); err != nil {
			return fmt.Errorf("profile %s: wrapper: %w", name, err)
		}
		if !filepath.IsAbs(p.Repo) {
			return fmt.Errorf("profile %s: repo must be an absolute path", name)
		}
		if err := storePath(p.CheckWrapper); err != nil {
			return fmt.Errorf("profile %s: check_wrapper: %w", name, err)
		}
		if p.Attach != "" {
			if err := storePath(p.Attach); err != nil {
				return fmt.Errorf("profile %s: attach: %w", name, err)
			}
		}
		for _, argv := range p.Checks {
			if len(argv) == 0 || argv[0] == "" {
				return fmt.Errorf("profile %s: empty check command", name)
			}
		}
	}
	return nil
}

func storePath(p string) error {
	if filepath.Clean(p) != p || !strings.HasPrefix(p, StorePrefix) {
		return fmt.Errorf("%q is not a clean path under %s", p, StorePrefix)
	}
	return nil
}

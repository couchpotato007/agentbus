// Package panes opens a terminal pane per running worker and closes it when
// the worker is gone. The terminal is whatever the config's commands talk to
// (rex, tmux, wezterm, …): open runs "agentbus attach <id>" in a new pane and
// prints the pane's id, close takes that id.
//
// It runs on the host in the user's terminal session (`agentbus panes`), not
// in the daemon: the daemon has no terminal, and panes are only a view.
package panes

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"agentbus/internal/config"
)

const (
	WorkerVar = "{worker}" // replaced by the worker id in open and close
	PaneVar   = "{pane}"   // replaced by the pane id in close
)

var (
	workerRE = regexp.MustCompile(`^w-[0-9]{1,9}$`)
	paneRE   = regexp.MustCompile(`^[A-Za-z0-9:%@._-]{1,128}$`)
)

// Presets are the built-in terminals. Their executables are looked up in
// PATH, like when you type them: whoever runs `agentbus panes` in rex has rex.
var Presets = map[string]config.Panes{
	"rex": { // a tab (rex window) per worker
		Open:     []string{"rex", "run", "--json", "--focus=false", "--label", WorkerVar, "--"},
		PaneJSON: "window_id",
		Close:    []string{"rex", "window", "close", PaneVar},
	},
	"rex-split": { // a split next to the focused block
		Open:     []string{"rex", "run", "--json", "--split=right", "--focus=false", "--label", WorkerVar, "--"},
		PaneJSON: "block_ids.0",
		Close:    []string{"rex", "block", "close", PaneVar},
	},
	"tmux": {
		Open:  []string{"tmux", "split-window", "-d", "-P", "-F", "#{pane_id}", "--"},
		Close: []string{"tmux", "kill-pane", "-t", PaneVar},
	},
}

// Detect names the preset for the terminal the environment is in
// ($REX_BLOCK inside rex, $TMUX inside tmux), or "".
func Detect(getenv func(string) string) string {
	switch {
	case getenv("REX_BLOCK") != "":
		return "rex"
	case getenv("TMUX") != "":
		return "tmux"
	}
	return ""
}

// Manager tracks one pane per worker. Not safe for concurrent use.
type Manager struct {
	Cfg config.Panes
	// Attach is the command a pane runs, the worker id is appended,
	// e.g. {"/nix/store/…/bin/agentbus", "attach"}.
	Attach []string
	// Run executes argv and returns its stdout; nil means exec.
	Run func(argv []string) ([]byte, error)

	panes map[string]string // worker id → pane id ("" if open failed)
}

// Sync opens panes for ready workers that have none yet and closes the panes
// of workers that are no longer alive. A worker gets one attempt: a pane the
// user closed, or an open that failed, is not retried. It returns the errors
// of this round (the caller logs them).
func (m *Manager) Sync(alive []string, ready func(id string) bool) []error {
	if m.panes == nil {
		m.panes = map[string]string{}
	}
	var errs []error
	live := map[string]bool{}
	for _, id := range alive {
		live[id] = true
		if _, ok := m.panes[id]; ok || !workerRE.MatchString(id) || !ready(id) {
			continue
		}
		pane, err := m.open(id)
		m.panes[id] = pane
		if err != nil {
			errs = append(errs, fmt.Errorf("open pane for %s: %w", id, err))
		}
	}
	for id, pane := range m.panes {
		if !live[id] {
			delete(m.panes, id)
			if err := m.close(id, pane); err != nil {
				errs = append(errs, fmt.Errorf("close pane of %s: %w", id, err))
			}
		}
	}
	return errs
}

// CloseAll closes every pane, e.g. when `agentbus panes` stops: a restarted
// one would otherwise open a second pane per worker.
func (m *Manager) CloseAll() []error {
	return m.Sync(nil, nil)
}

func (m *Manager) open(id string) (string, error) {
	argv := subst(m.Cfg.Open, id, "")
	argv = append(append(argv, m.Attach...), id)
	out, err := m.run(argv)
	if err != nil {
		return "", err
	}
	pane, err := paneID(out, m.Cfg.PaneJSON)
	if err != nil {
		return "", err
	}
	if !paneRE.MatchString(pane) {
		return "", fmt.Errorf("unexpected pane id %q", pane)
	}
	return pane, nil
}

func (m *Manager) close(id, pane string) error {
	if len(m.Cfg.Close) == 0 {
		return nil
	}
	usesPane := false
	for _, a := range m.Cfg.Close {
		usesPane = usesPane || strings.Contains(a, PaneVar)
	}
	if pane == "" && usesPane { // open failed: nothing to close
		return nil
	}
	_, err := m.run(subst(m.Cfg.Close, id, pane))
	return err
}

func (m *Manager) run(argv []string) ([]byte, error) {
	if m.Run != nil {
		return m.Run(argv)
	}
	out, err := exec.Command(argv[0], argv[1:]...).Output()
	if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
	}
	return out, err
}

func subst(args []string, worker, pane string) []string {
	r := strings.NewReplacer(WorkerVar, worker, PaneVar, pane)
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = r.Replace(a)
	}
	return out
}

// paneID takes the pane id from open's stdout: the trimmed text, or, with
// path set, the string at that dotted path in its JSON (e.g. "block_ids.0").
func paneID(out []byte, path string) (string, error) {
	if path == "" {
		return strings.TrimSpace(string(out)), nil
	}
	var v any
	if err := json.Unmarshal(out, &v); err != nil {
		return "", fmt.Errorf("open output is not JSON: %w", err)
	}
	for key := range strings.SplitSeq(path, ".") {
		switch x := v.(type) {
		case map[string]any:
			v = x[key]
		case []any:
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(x) {
				return "", fmt.Errorf("pane_json %q: no element %q", path, key)
			}
			v = x[i]
		default:
			return "", fmt.Errorf("pane_json %q: %q not found", path, key)
		}
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("pane_json %q: not a string", path)
	}
	return s, nil
}

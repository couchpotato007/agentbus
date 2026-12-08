package panes

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"agentbus/internal/config"
)

type fakeTerm struct {
	calls [][]string
	out   string
	err   error
}

func (f *fakeTerm) run(argv []string) ([]byte, error) {
	f.calls = append(f.calls, argv)
	if argv[0] == "/bin/close" || (len(argv) > 2 && argv[2] == "close") {
		return nil, nil
	}
	return []byte(f.out), f.err
}

func TestLifecycle(t *testing.T) {
	f := &fakeTerm{out: "%7\n"}
	m := &Manager{
		Cfg:    config.Panes{Open: []string{"/bin/open", "-n", "ab-{worker}", "--"}, Close: []string{"/bin/close", "-t", "{pane}"}},
		Attach: []string{"/ab", "attach"},
		Run:    f.run,
	}
	ready := map[string]bool{"w-1": true}
	isReady := func(id string) bool { return ready[id] }

	if errs := m.Sync([]string{"w-1", "w-2", "../x"}, isReady); errs != nil {
		t.Fatal(errs)
	}
	want := [][]string{{"/bin/open", "-n", "ab-w-1", "--", "/ab", "attach", "w-1"}}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}

	// w-2 becomes ready; w-1 is not opened twice
	ready["w-2"] = true
	m.Sync([]string{"w-1", "w-2"}, isReady)
	if len(f.calls) != 2 || f.calls[1][6] != "w-2" {
		t.Fatalf("calls = %q", f.calls)
	}

	// w-1 exits: its pane is closed by id
	f.calls = nil
	m.Sync([]string{"w-2"}, isReady)
	if want := [][]string{{"/bin/close", "-t", "%7"}}; !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}

	f.calls = nil
	m.CloseAll()
	if len(f.calls) != 1 || f.calls[0][0] != "/bin/close" {
		t.Fatalf("CloseAll calls = %q", f.calls)
	}
}

func TestFailedOpenNotRetried(t *testing.T) {
	f := &fakeTerm{err: errors.New("no server")}
	m := &Manager{Cfg: config.Panes{Open: []string{"/bin/open"}, Close: []string{"/bin/close", "{pane}"}}, Run: f.run}
	all := func(string) bool { return true }
	if errs := m.Sync([]string{"w-1"}, all); len(errs) != 1 {
		t.Fatalf("errs = %v", errs)
	}
	m.Sync([]string{"w-1"}, all)
	m.Sync(nil, all) // gone: no pane id, so no close
	if len(f.calls) != 1 {
		t.Fatalf("calls = %q", f.calls)
	}
}

func TestPaneJSON(t *testing.T) {
	rex := `{"anchor_block_id":"block:a","block_ids":["block:01a1-b2"],"revision":2}`
	cases := []struct {
		out, path, want string
		ok              bool
	}{
		{"%3\n", "", "%3", true},
		{rex, "block_ids.0", "block:01a1-b2", true},
		{rex, "block_ids.1", "", false},
		{rex, "revision", "", false},
		{rex, "missing.x", "", false},
		{"not json", "a", "", false},
	}
	for _, c := range cases {
		got, err := paneID([]byte(c.out), c.path)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("paneID(%q, %q) = %q, %v", c.out, c.path, got, err)
		}
	}
}

func TestPresets(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if got := Detect(env(map[string]string{"REX_BLOCK": "block:1", "TMUX": "x"})); got != "rex" {
		t.Errorf("Detect = %q, want rex", got)
	}
	if got := Detect(env(map[string]string{"TMUX": "x"})); got != "tmux" {
		t.Errorf("Detect = %q, want tmux", got)
	}
	if got := Detect(env(nil)); got != "" {
		t.Errorf("Detect = %q, want none", got)
	}
	for name, p := range Presets {
		c := config.Config{SocketRoot: "/s", WorkRoot: "/w", Limits: config.DefaultLimits, Panes: p}
		if err := c.Validate(); err != nil {
			t.Errorf("preset %s: %v", name, err)
		}
	}
	// rex: the window (tab) or block id comes from the JSON, close gets it back
	out := `{"window_id":"window:01b2","block_ids":["block:01a1"]}`
	for preset, want := range map[string][][]string{
		"rex": {
			{"rex", "run", "--json", "--focus=false", "--label", "w-4", "--", "/ab", "attach", "w-4"},
			{"rex", "window", "close", "window:01b2"},
		},
		"rex-split": {
			{"rex", "run", "--json", "--split=right", "--focus=false", "--label", "w-4", "--", "/ab", "attach", "w-4"},
			{"rex", "block", "close", "block:01a1"},
		},
	} {
		f := &fakeTerm{out: out}
		m := &Manager{Cfg: Presets[preset], Attach: []string{"/ab", "attach"}, Run: f.run}
		m.Sync([]string{"w-4"}, func(string) bool { return true })
		m.CloseAll()
		if !reflect.DeepEqual(f.calls, want) {
			t.Errorf("%s: calls = %q, want %q", preset, f.calls, want)
		}
	}
}

func TestBadPaneIDRejected(t *testing.T) {
	f := &fakeTerm{out: "a b\nrm -rf"}
	m := &Manager{Cfg: config.Panes{Open: []string{"/bin/open"}, Close: []string{"/bin/close", "{pane}"}}, Run: f.run}
	errs := m.Sync([]string{"w-1"}, func(string) bool { return true })
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "unexpected pane id") {
		t.Fatalf("errs = %v", errs)
	}
}

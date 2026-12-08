package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAndValidate(t *testing.T) {
	ok := `{"socket_root":"/run/ab","work_root":"/w","limits":{"max_workers":2},
	  "profiles":{"oc":{"wrapper":"/nix/store/abc-w/bin/w","repo":"/src",
	  "checks":[["nix","flake","check"]],"check_wrapper":"/nix/store/abc-c/bin/c"}}}`
	cases := map[string]string{
		"ok":                 ok,
		"unknown field":      strings.Replace(ok, `"repo"`, `"cmd":"sh","repo"`, 1),
		"wrapper not store":  strings.Replace(ok, "/nix/store/abc-w/bin/w", "/usr/bin/sh", 1),
		"wrapper escapes":    strings.Replace(ok, "/nix/store/abc-w/bin/w", "/nix/store/../../bin/sh", 1),
		"relative repo":      strings.Replace(ok, `"/src"`, `"src"`, 1),
		"repo defaults cwd":  strings.Replace(ok, `"repo":"/src",`, ``, 1),
		"no check wrapper":   strings.Replace(ok, `"/nix/store/abc-c/bin/c"`, `""`, 1),
		"check wrapper only": strings.Replace(ok, `["nix","flake","check"]`, ``, 1),
		"empty check":        strings.Replace(ok, `["nix","flake","check"]`, `[]`, 1),
		"bad profile name":   strings.Replace(ok, `"oc"`, `"a/b"`, 1),
		"zero limit":         strings.Replace(ok, `"max_workers":2`, `"max_workers":0`, 1),
		"panes":              strings.Replace(ok, `"limits"`, `"panes":{"open":["/usr/local/bin/rex","run","--json","--"],"close":["/usr/local/bin/rex","block","close","{pane}"],"pane_json":"block_ids.0"},"limits"`, 1),
		"panes relative":     strings.Replace(ok, `"limits"`, `"panes":{"open":["bin/rex","run"]},"limits"`, 1),
		"panes in PATH":      strings.Replace(ok, `"limits"`, `"panes":{"open":["rex","run"]},"limits"`, 1),
		"panes close only":   strings.Replace(ok, `"limits"`, `"panes":{"close":["/bin/x"]},"limits"`, 1),
	}
	for name, js := range cases {
		p := filepath.Join(t.TempDir(), "c.json")
		if err := os.WriteFile(p, []byte(js), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err == nil {
			err = c.Finish()
		}
		if valid := name == "ok" || name == "check wrapper only" || name == "repo defaults cwd" || name == "panes" || name == "panes in PATH"; (err == nil) != valid {
			t.Errorf("%s: err = %v", name, err)
		}
		if wd, _ := os.Getwd(); name == "repo defaults cwd" && c.Profiles["oc"].Repo != wd {
			t.Errorf("repo = %q, want cwd %q", c.Profiles["oc"].Repo, wd)
		}
		if name == "ok" && (c.Limits.MaxWorkers != 2 || c.Limits.MaxQueue != DefaultLimits.MaxQueue) {
			t.Errorf("limits not merged with defaults: %+v", c.Limits)
		}
	}
}

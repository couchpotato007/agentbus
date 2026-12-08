package attach

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentbus/internal/runner"
)

const pw = "abcdefghijklmnopqrstuvwxyz012345"

func TestCommand(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, runner.AttachName), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := Command("/w", dir); err == nil || !strings.Contains(err.Error(), "no attachable") {
		t.Fatalf("missing file: %v", err)
	}
	write(`{"url":"http://127.0.0.1:4242","password":"` + pw + `","session":"ses_0abc"}`)
	argv, env, err := Command("/w", dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(argv, " ") != "/w --server http://127.0.0.1:4242 --session ses_0abc" || strings.Join(env, " ") != FileEnv+"="+filepath.Join(dir, runner.AttachName) {
		t.Fatalf("argv %q env %q", argv, env)
	}
	// the file is worker-controlled: anything but a loopback server is refused
	for _, bad := range []string{
		`{"url":"http://example.com:80","password":"` + pw + `"}`,
		`{"url":"http://10.0.0.1:80","password":"` + pw + `"}`,
		`{"url":"https://127.0.0.1:1","password":"` + pw + `"}`,
		`{"url":"http://u:p@127.0.0.1:1","password":"` + pw + `"}`,
		`{"url":"http://127.0.0.1:1/x","password":"` + pw + `"}`,
		`{"url":"http://127.0.0.1:1","password":"--model x"}`,
		`{"url":"http://127.0.0.1:1","password":"` + pw + `","session":"--dangerously"}`,
		`{"url":"http://127.0.0.1:1","password":"` + pw + `","extra":1}`,
	} {
		write(bad)
		if _, _, err := Command("/w", dir); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestReady(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, runner.AttachName), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if Ready(dir) {
		t.Fatal("ready without attach file")
	}
	write(`{"url":"http://127.0.0.1:4242","password":"` + pw + `"}`)
	if Ready(dir) {
		t.Fatal("ready before the first turn (no session): the TUI would open an empty session")
	}
	write(`{"url":"http://127.0.0.1:4242","password":"` + pw + `","session":"x; rm"}`)
	if Ready(dir) {
		t.Fatal("ready with a bad session id")
	}
	write(`{"url":"http://127.0.0.1:4242","password":"` + pw + `","session":"ses_0abc"}`)
	if !Ready(dir) {
		t.Fatal("not ready with a session")
	}
}

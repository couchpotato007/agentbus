package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentbus/internal/config"
	"agentbus/internal/proto"
)

// The fake wrapper records how it was started, then exits (quick), waits
// (sleepy), commits and exits (commit) or leaves an untracked file (dirty).
const fakeWrapper = `#!/bin/sh
printf '%s\n%s\n%s\n%s\n%s\n' "$PWD" "$AGENTBUS_HOST_DIR" "$#" "${AGENTBUS_SOCK:-unset}" "$(git branch --show-current)" > "$PWD.info"
case "$MODE" in
  sleepy) exec sleep 60 ;;
  commit) echo f > feature.txt; git add feature.txt; git -c user.name=w -c user.email=w@w commit -q -m feature; exit 0 ;;
  dirty) echo x > scratch.txt; exit 0 ;;
esac
exit 3
`

func spawnConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := testConfig(t)
	base := filepath.Dir(cfg.SocketRoot)
	old := config.StorePrefix
	config.StorePrefix = base + "/"
	t.Cleanup(func() { config.StorePrefix = old })

	repo := filepath.Join(base, "repo")
	for _, args := range [][]string{
		{"init", "-q", repo},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	must(t, os.WriteFile(filepath.Join(repo, "README"), []byte("hello\n"), 0o644))
	for _, args := range [][]string{
		{"-C", repo, "add", "README"},
		{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	for _, mode := range []string{"quick", "sleepy", "commit", "dirty"} {
		w := filepath.Join(base, "store", mode)
		must(t, os.MkdirAll(filepath.Dir(w), 0o755))
		script := strings.Replace(fakeWrapper, "#!/bin/sh\n", "#!/bin/sh\nMODE="+mode+"\n", 1)
		must(t, os.WriteFile(w, []byte(script), 0o755))
	}
	// the check wrapper logs its argv (one line per call) and runs it
	cw := filepath.Join(base, "store", "check")
	must(t, os.WriteFile(cw, []byte("#!/bin/sh\necho \"$*\" >> \"$PWD.checklog\"\nexec \"$@\"\n"), 0o755))
	cfg.Profiles = map[string]config.Profile{
		"quick":  {Wrapper: filepath.Join(base, "store", "quick"), Repo: repo, CheckWrapper: cw},
		"sleepy": {Wrapper: filepath.Join(base, "store", "sleepy"), Repo: repo, CheckWrapper: cw},
		"commit": {Wrapper: filepath.Join(base, "store", "commit"), Repo: repo, CheckWrapper: cw},
		"dirty":  {Wrapper: filepath.Join(base, "store", "dirty"), Repo: repo, CheckWrapper: cw},
		"checked": {Wrapper: filepath.Join(base, "store", "sleepy"), Repo: repo, CheckWrapper: cw, Checks: [][]string{
			{"sh", "-c", "pwd; echo ok"},
			{"sh", "-c", "echo failing; exit 1"},
			{"sleep", "30"},
		}},
	}
	return cfg
}

func waitFor(t *testing.T, orch, typ string) proto.Event {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var evs proto.EventsResult
		must(t, call(t, orch, proto.OpWaitEvents, proto.WaitArgs{TimeoutS: 1}, &evs))
		for _, e := range evs.Events {
			if e.Type == typ {
				return e
			}
		}
	}
	t.Fatalf("no %s event", typ)
	return proto.Event{}
}

func TestSpawnRejects(t *testing.T) {
	d := startDaemon(t, spawnConfig(t))
	orch := d.SocketPath(OrchestratorID)
	for name, args := range map[string]any{
		"unknown profile": proto.SpawnArgs{Profile: "sh", Ticket: "T-1"},
		"path ticket":     proto.SpawnArgs{Profile: "quick", Ticket: "../etc"},
		"dotdot ticket":   proto.SpawnArgs{Profile: "quick", Ticket: "a..b"},
		"flag ticket":     proto.SpawnArgs{Profile: "quick", Ticket: "-x"},
		"wrapper field":   map[string]string{"profile": "quick", "ticket": "T-1", "wrapper": "/bin/sh"},
		"repo field":      map[string]string{"profile": "quick", "ticket": "T-1", "repo": "/"},
	} {
		if err := call(t, orch, proto.OpSpawnWorker, args, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if entries, _ := os.ReadDir(d.cfg.WorkRoot); len(entries) != 0 {
		t.Errorf("rejected spawns left checkouts: %v", entries)
	}
}

func TestSpawnLifecycle(t *testing.T) {
	cfg := spawnConfig(t)
	d := startDaemon(t, cfg)
	orch := d.SocketPath(OrchestratorID)
	// a checkout left by an earlier run is never reused
	must(t, os.MkdirAll(filepath.Join(cfg.WorkRoot, "T-1-w-1"), 0o700))

	var res proto.SpawnResult
	must(t, call(t, orch, proto.OpSpawnWorker, proto.SpawnArgs{Profile: "quick", Ticket: "T-1", Task: "do it"}, &res))
	wantDir := filepath.Join(cfg.WorkRoot, "T-1-w-2")
	if res.WorkerID != "w-2" || res.Worktree != wantDir || res.Branch != "agentbus/T-1-w-2" {
		t.Fatalf("spawn = %+v", res)
	}
	e := waitFor(t, orch, proto.EvExited)
	if e.From != "w-2" || e.Status != "exit status 3" {
		t.Fatalf("exited = %+v", e)
	}

	info, err := os.ReadFile(wantDir + ".info")
	must(t, err)
	got := strings.Split(strings.TrimSpace(string(info)), "\n")
	want := []string{wantDir, d.AgentDir("w-2"), "0", "unset", res.Branch}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("wrapper saw %q, want %q (cwd, host dir, argc, AGENTBUS_SOCK, branch)", got, want)
	}
	// no commits: the checkout is removed and no branch is imported
	if !strings.Contains(e.Text, "no commits; checkout removed") {
		t.Fatalf("exited text = %q", e.Text)
	}
	if _, err := os.Stat(wantDir); !os.IsNotExist(err) {
		t.Fatalf("checkout of exited worker still exists: %v", err)
	}
	if out, err := exec.Command("git", "-C", cfg.Profiles["quick"].Repo, "branch", "--list", "agentbus/*").Output(); err != nil || len(out) != 0 {
		t.Fatalf("branches in source repo: %q %v", out, err)
	}
	if _, err := os.Stat(d.AgentDir("w-2")); !os.IsNotExist(err) {
		t.Fatalf("socket dir of exited worker still exists: %v", err)
	}
	var ws proto.WorkersResult
	must(t, call(t, orch, proto.OpListWorkers, nil, &ws))
	if len(ws.Workers) != 0 {
		t.Fatalf("workers = %+v", ws)
	}
}

func TestStopWorker(t *testing.T) {
	d := startDaemon(t, spawnConfig(t))
	orch := d.SocketPath(OrchestratorID)
	var res proto.SpawnResult
	must(t, call(t, orch, proto.OpSpawnWorker, proto.SpawnArgs{Profile: "sleepy", Ticket: "T-2"}, &res))

	var ws proto.WorkersResult
	must(t, call(t, orch, proto.OpListWorkers, nil, &ws))
	if len(ws.Workers) != 1 || ws.Workers[0].Profile != "sleepy" || ws.Workers[0].Ticket != "T-2" || ws.Workers[0].Worktree != res.Worktree {
		t.Fatalf("workers = %+v", ws)
	}
	// a worker cannot stop itself or others
	if err := call(t, d.SocketPath(res.WorkerID), proto.OpStopWorker, proto.StopArgs{WorkerID: res.WorkerID}, nil); err == nil {
		t.Fatal("worker stop_worker accepted")
	}
	must(t, call(t, orch, proto.OpStopWorker, proto.StopArgs{WorkerID: res.WorkerID}, nil))
	e := waitFor(t, orch, proto.EvExited)
	if e.From != res.WorkerID || !strings.Contains(e.Status, "terminated") {
		t.Fatalf("exited = %+v", e)
	}
}

func TestCloseStopsWorkers(t *testing.T) {
	d := startDaemon(t, spawnConfig(t))
	var res proto.SpawnResult
	must(t, call(t, d.SocketPath(OrchestratorID), proto.OpSpawnWorker, proto.SpawnArgs{Profile: "sleepy", Ticket: "T-3"}, &res))
	done := make(chan struct{})
	go func() { d.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not stop the worker")
	}
}

// After exit, commits are imported and the checkout removed; uncommitted
// work keeps the checkout. Ids whose branch is in the source repo are skipped.
func TestRetire(t *testing.T) {
	cfg := spawnConfig(t)
	repo := cfg.Profiles["commit"].Repo
	if out, err := exec.Command("git", "-C", repo, "branch", "agentbus/T-3-w-1").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	d := startDaemon(t, cfg)
	orch := d.SocketPath(OrchestratorID)

	var res proto.SpawnResult
	must(t, call(t, orch, proto.OpSpawnWorker, proto.SpawnArgs{Profile: "commit", Ticket: "T-3"}, &res))
	if res.WorkerID != "w-2" {
		t.Fatalf("spawn reused an id whose branch exists: %+v", res)
	}
	e := waitFor(t, orch, proto.EvExited)
	if !strings.Contains(e.Text, "in the source repo; checkout removed") {
		t.Fatalf("exited text = %q", e.Text)
	}
	if _, err := os.Stat(res.Worktree); !os.IsNotExist(err) {
		t.Fatalf("checkout still exists: %v", err)
	}
	if out, err := exec.Command("git", "-C", repo, "show", res.Branch+":feature.txt").Output(); err != nil || string(out) != "f\n" {
		t.Fatalf("imported branch: %q %v", out, err)
	}

	must(t, call(t, orch, proto.OpSpawnWorker, proto.SpawnArgs{Profile: "dirty", Ticket: "T-4"}, &res))
	e = waitFor(t, orch, proto.EvExited)
	if !strings.Contains(e.Text, "checkout kept") || !strings.Contains(e.Text, "uncommitted") {
		t.Fatalf("exited text = %q", e.Text)
	}
	if _, err := os.Stat(filepath.Join(res.Worktree, "scratch.txt")); err != nil {
		t.Fatalf("dirty checkout was removed: %v", err)
	}
}

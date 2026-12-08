package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentbus/internal/proto"
)

// done makes the daemon run the profile's checks itself; the worker's claims
// are only passed through as text.
func TestDoneRunsChecks(t *testing.T) {
	cfg := spawnConfig(t)
	cfg.Limits.CheckTimeoutS = 1
	d := startDaemon(t, cfg)
	orch := d.SocketPath(OrchestratorID)
	var res proto.SpawnResult
	must(t, call(t, orch, proto.OpSpawnWorker, proto.SpawnArgs{Profile: "checked", Ticket: "T-5"}, &res))
	wsock := d.SocketPath(res.WorkerID)

	// the "worker" edits a tracked file and adds an untracked one
	must(t, os.WriteFile(filepath.Join(res.Worktree, "README"), []byte("hello\nworld\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(res.Worktree, "new.txt"), []byte("x"), 0o644))
	// ...and commits a new file on its branch
	must(t, os.WriteFile(filepath.Join(res.Worktree, "feature.txt"), []byte("f\n"), 0o644))
	for _, args := range [][]string{{"add", "feature.txt"}, {"-c", "user.name=w", "-c", "user.email=w@w", "commit", "-q", "-m", "feature"}} {
		if out, err := exec.Command("git", append([]string{"-C", res.Worktree}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}

	var note proto.NoteResult
	must(t, call(t, wsock, proto.OpDone, proto.DoneArgs{Summary: "all tests pass"}, &note))
	if note.Note != DoneNote {
		t.Fatalf("note = %q", note.Note)
	}
	if err := call(t, wsock, proto.OpDone, proto.DoneArgs{Summary: "again"}, nil); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("second done: %v", err)
	}

	e := waitFor(t, orch, proto.EvDone)
	if e.From != res.WorkerID || e.Text != "all tests pass" || e.Status != "checks_failed" || e.Report == nil {
		t.Fatalf("done = %+v", e)
	}
	r := e.Report
	if r.Passed || len(r.Checks) != 3 {
		t.Fatalf("report = %+v", r)
	}
	if c := r.Checks[0]; c.Exit != 0 || !strings.HasPrefix(c.Output, res.Worktree+"\nok") {
		t.Errorf("check 0 = %+v (must run in the checkout)", c)
	}
	if c := r.Checks[1]; c.Exit != 1 || c.Output != "failing\n" {
		t.Errorf("check 1 = %+v", c)
	}
	if c := r.Checks[2]; !c.TimedOut {
		t.Errorf("check 2 = %+v, want timeout", c)
	}
	if !strings.Contains(r.DiffStat, "feature.txt | 1 +") || !strings.Contains(r.DiffStat, " README ") || !strings.Contains(r.DiffStat, "2 files changed") {
		t.Errorf("diff stat = %q", r.DiffStat)
	}
	if strings.Join(r.Untracked, ",") != "new.txt" {
		t.Errorf("untracked = %q", r.Untracked)
	}
	// every command, git included, went through the jailed check wrapper
	log, err := os.ReadFile(res.Worktree + ".checklog")
	must(t, err)
	lines := strings.Split(strings.TrimSpace(string(log)), "\n")
	if len(lines) != 8 || !strings.Contains(lines[3], " diff ") || !strings.Contains(lines[4], " ls-files ") ||
		!strings.Contains(lines[5], " rev-parse ") || !strings.Contains(lines[6], " status ") || !strings.Contains(lines[7], " bundle ") {
		t.Errorf("check wrapper calls:\n%s", log)
	}
	// the worker's branch was imported into the source repo, commit for commit
	if r.ImportError != "" || r.Imported != res.Branch {
		t.Fatalf("import: %q %q", r.Imported, r.ImportError)
	}
	head, err := exec.Command("git", "-C", res.Worktree, "rev-parse", "HEAD").Output()
	must(t, err)
	imported, err := exec.Command("git", "-C", cfg.Profiles["checked"].Repo, "rev-parse", "refs/heads/"+res.Branch).Output()
	must(t, err)
	if string(head) != string(imported) {
		t.Fatalf("imported %s, worker HEAD %s", imported, head)
	}
	// done may be called again once the checks are finished
	must(t, call(t, wsock, proto.OpDone, proto.DoneArgs{Summary: "again"}, nil))
}

func TestAnswerTimeout(t *testing.T) {
	old := sweepEvery
	sweepEvery = 50 * time.Millisecond
	t.Cleanup(func() { sweepEvery = old })
	cfg := testConfig(t)
	cfg.Limits.AnswerTimeoutS = 1
	d := startDaemon(t, cfg)
	_, err := d.addAgent("w-1", RoleWorker)
	must(t, err)
	orch, w1 := d.SocketPath(OrchestratorID), d.SocketPath("w-1")

	var ask proto.AskResult
	must(t, call(t, w1, proto.OpAsk, proto.AskArgs{Question: "which db?"}, &ask))
	e := waitFor(t, orch, proto.EvTimeout)
	if e.From != "w-1" || e.ID != ask.QuestionID || e.Text != "which db?" {
		t.Fatalf("timeout = %+v", e)
	}
	var next proto.NextResult
	must(t, call(t, w1, proto.OpNextMessage, proto.WaitArgs{TimeoutS: 1}, &next))
	if next.Text != TimeoutNote(ask.QuestionID) {
		t.Fatalf("worker got %q", next.Text)
	}
	if err := call(t, orch, proto.OpAnswer, proto.AnswerArgs{QuestionID: ask.QuestionID, Text: "late"}, nil); err == nil {
		t.Fatal("answer to expired question accepted")
	}
}

func TestSizeLimits(t *testing.T) {
	d := newTestDaemon(t, testConfig(t).Limits)
	_, err := d.addAgent("w-1", RoleWorker)
	must(t, err)
	orch, w1 := d.SocketPath(OrchestratorID), d.SocketPath("w-1")

	big := strings.Repeat("x", proto.MaxText)
	if err := call(t, w1, proto.OpReport, proto.ReportArgs{Text: big}, nil); err == nil {
		t.Fatal("oversized text accepted")
	}
	// three near-limit events do not fit in one reply; none is lost
	text := strings.Repeat("y", 400<<10)
	for i := 0; i < 3; i++ {
		must(t, call(t, w1, proto.OpReport, proto.ReportArgs{Text: text}, nil))
	}
	var first, second proto.EventsResult
	must(t, call(t, orch, proto.OpWaitEvents, proto.WaitArgs{TimeoutS: 1}, &first))
	must(t, call(t, orch, proto.OpWaitEvents, proto.WaitArgs{TimeoutS: 1}, &second))
	if len(first.Events) != 2 || len(second.Events) != 1 || second.Events[0].Seq != first.Events[1].Seq+1 {
		t.Fatalf("got %d then %d events", len(first.Events), len(second.Events))
	}
}

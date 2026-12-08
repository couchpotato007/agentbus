// Package checks runs a profile's deterministic checks for a finished worker.
// Everything runs through the profile's jailed check wrapper with cwd = the
// checkout: the checkout (including .git) is worker-controlled, so neither
// its tests nor its git config may run on the host.
package checks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"agentbus/internal/proto"
)

// MaxOutput is how much of each command's output is kept (the tail).
const MaxOutput = 8 << 10

type Runner struct {
	Wrapper string        // jailed check wrapper; runs its arguments as a command
	Dir     string        // checkout
	Timeout time.Duration // per command
}

// Report runs all checks and the diff stat against base.
func (r Runner) Report(ctx context.Context, checks [][]string, base string) proto.CheckReport {
	rep := proto.CheckReport{Passed: true}
	for _, argv := range checks {
		res := r.run(ctx, argv)
		rep.Checks = append(rep.Checks, res)
		rep.Passed = rep.Passed && res.Exit == 0 && !res.TimedOut
	}
	// diff against the spawn commit (includes the worker's commits and
	// uncommitted changes to tracked files), then untracked files
	git := []string{"git", "-c", "core.fsmonitor=false", "-c", "core.pager=cat", "--no-pager"}
	stat := r.run(ctx, append(git, "diff", "--no-ext-diff", "--no-textconv", "--stat", base))
	untracked := r.run(ctx, append(git, "ls-files", "--others", "--exclude-standard"))
	rep.DiffStat = strings.TrimRight(stat.Output, "\n")
	if stat.Exit != 0 || stat.TimedOut {
		rep.DiffStat = "git diff failed: " + rep.DiffStat
	}
	if u := strings.TrimSpace(untracked.Output); u != "" && untracked.Exit == 0 {
		rep.Untracked = strings.Split(u, "\n")
	}
	return rep
}

func (r Runner) run(ctx context.Context, argv []string) proto.CheckResult {
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.Wrapper, argv...)
	cmd.Dir = r.Dir
	cmd.Env = Env()
	var out tail
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()

	res := proto.CheckResult{Cmd: argv, Output: out.String()}
	var ee *exec.ExitError
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		res.TimedOut, res.Exit = true, -1
	case errors.As(err, &ee):
		res.Exit = ee.ExitCode()
	case err != nil:
		res.Exit = -1
		res.Output += err.Error()
	}
	return res
}

// Env is the environment for jailed commands: the daemon's, minus AGENTBUS_*.
func Env() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "AGENTBUS_") {
			env = append(env, kv)
		}
	}
	return env
}

// tail keeps the last MaxOutput bytes written to it.
type tail struct {
	buf       bytes.Buffer
	truncated bool
}

func (t *tail) Write(p []byte) (int, error) {
	t.buf.Write(p)
	if over := t.buf.Len() - MaxOutput; over > 0 {
		t.buf.Next(over)
		t.truncated = true
	}
	return len(p), nil
}

func (t *tail) String() string {
	if t.truncated {
		return "…" + t.buf.String()
	}
	return t.buf.String()
}

// Bundle writes a git bundle of branch, created in the check jail, to out.
// A bundle is plain data: importing it on the host runs nothing from the checkout.
func (r Runner) Bundle(ctx context.Context, branch string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.Wrapper, "git", "-c", "core.fsmonitor=false", "bundle", "create", "-", "refs/heads/"+branch)
	cmd.Dir = r.Dir
	cmd.Env = Env()
	var stderr tail
	cmd.Stdout, cmd.Stderr = out, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git bundle: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// State reports, from the check jail, the commit branch points to and
// whether the checkout has uncommitted changes or untracked files.
func (r Runner) State(ctx context.Context, branch string) (head string, dirty bool, err error) {
	git := []string{"git", "-c", "core.fsmonitor=false"}
	h := r.run(ctx, append(git, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch))
	if h.Exit != 0 || h.TimedOut {
		return "", false, fmt.Errorf("git rev-parse %s: exit %d: %s", branch, h.Exit, strings.TrimSpace(h.Output))
	}
	s := r.run(ctx, append(git, "status", "--porcelain", "--untracked-files=normal"))
	if s.Exit != 0 || s.TimedOut {
		return "", false, fmt.Errorf("git status: exit %d: %s", s.Exit, strings.TrimSpace(s.Output))
	}
	return strings.TrimSpace(h.Output), strings.TrimSpace(s.Output) != "", nil
}

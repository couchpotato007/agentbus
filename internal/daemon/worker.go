package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"agentbus/internal/checks"
	"agentbus/internal/proto"
	"agentbus/internal/workspace"
)

// stopGrace is how long stop_worker waits after SIGTERM before SIGKILL.
var stopGrace = 10 * time.Second

// retireTimeout bounds the cleanup after a worker exits (git in the check
// jail, import into the source repo). It does not use the daemon's context,
// so workers stopped on shutdown are still cleaned up.
var retireTimeout = 2 * time.Minute

type workerProc struct {
	profile, ticket, worktree, branch, base string
	cmd                                     *exec.Cmd
	done                                    chan struct{}  // closed when the process has exited
	checking                                bool           // checks running (guarded by Daemon.mu)
	imported                                string         // commit last imported into the source repo (Daemon.mu)
	checks                                  sync.WaitGroup // running done checks; cleanup waits for them
}

// opSpawn starts the profile's jail wrapper with cwd = a fresh checkout.
// The executable comes only from the config; the request names a profile.
func opSpawn(d *Daemon, _ *agent, raw json.RawMessage) (any, func(), error) {
	args, err := decode[proto.SpawnArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	prof, ok := d.cfg.Profiles[args.Profile]
	if !ok {
		return nil, nil, fmt.Errorf("unknown profile %q", args.Profile)
	}
	if err := workspace.ValidTicket(args.Ticket); err != nil {
		return nil, nil, err
	}

	d.mu.Lock()
	var id string
	for { // skip ids whose checkout survives from an earlier daemon run
		d.wseq++
		id = fmt.Sprintf("w-%d", d.wseq)
		// a kept checkout, or a branch imported earlier and not yet deleted,
		// must not be reused: the import would overwrite that branch
		_, err := os.Lstat(workspace.Dir(d.cfg.WorkRoot, args.Ticket, id))
		if os.IsNotExist(err) && !workspace.BranchExists(d.ctx, prof.Repo, workspace.Branch(args.Ticket, id)) {
			break
		}
	}
	d.mu.Unlock()

	a, err := d.addAgent(id, RoleWorker)
	if err != nil {
		return nil, nil, err
	}
	fail := func(err error) (any, func(), error) {
		d.mu.Lock()
		d.removeAgentLocked(id)
		d.mu.Unlock()
		return nil, nil, err
	}
	co, err := workspace.Create(d.ctx, prof.Repo, d.cfg.WorkRoot, args.Ticket, id)
	if err != nil {
		return fail(err)
	}
	if args.Task != "" {
		if err := a.inbox.push(args.Task); err != nil {
			return fail(err)
		}
	}
	logf, err := os.OpenFile(co.Dir+".log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fail(err)
	}
	defer logf.Close()

	cmd := exec.Command(prof.Wrapper) // no arguments from the request
	cmd.Dir = co.Dir                  // jailed-agents binds the cwd (mount-cwd)
	cmd.Env = append(checks.Env(), "AGENTBUS_HOST_DIR="+a.dir)
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fail(err)
	}
	p := &workerProc{profile: args.Profile, ticket: args.Ticket, worktree: co.Dir, branch: co.Branch, base: co.Base, cmd: cmd, done: make(chan struct{})}
	d.mu.Lock()
	a.proc = p
	d.mu.Unlock()
	d.wg.Add(1)
	go d.supervise(a, p)
	return proto.SpawnResult{WorkerID: id, Worktree: co.Dir, Branch: co.Branch}, nil, nil
}

// supervise waits for the worker process, then unregisters it and emits exited.
func (d *Daemon) supervise(a *agent, p *workerProc) {
	defer d.wg.Done()
	err := p.cmd.Wait()
	close(p.done)
	status := "exit 0"
	if err != nil {
		status = err.Error()
	}
	p.checks.Wait()
	note := d.retire(p)
	d.mu.Lock()
	d.removeAgentLocked(a.id)
	for qid, q := range d.questions {
		if q.worker == a.id {
			delete(d.questions, qid)
		}
	}
	d.mu.Unlock()
	d.emitAlways(proto.Event{From: a.id, Type: proto.EvExited, Status: status,
		Text: fmt.Sprintf("branch %s: %s; log %s.log", p.branch, note, p.worktree)})
}

// kill sends SIGTERM to the worker's process group, then SIGKILL after grace.
func (p *workerProc) kill(grace time.Duration) {
	pgid := -p.cmd.Process.Pid
	syscall.Kill(pgid, syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(grace):
		syscall.Kill(pgid, syscall.SIGKILL)
	}
}

func opStop(d *Daemon, _ *agent, raw json.RawMessage) (any, func(), error) {
	args, err := decode[proto.StopArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	w, err := d.worker(args.WorkerID)
	if err != nil {
		return nil, nil, err
	}
	d.mu.Lock()
	p := w.proc
	d.mu.Unlock()
	if p == nil {
		return nil, nil, fmt.Errorf("worker %s has no process", w.id)
	}
	go p.kill(stopGrace) // the exited event reports the outcome
	return struct{}{}, nil, nil
}

// stopAll is used on shutdown.
func (d *Daemon) stopAll() {
	d.mu.Lock()
	var ps []*workerProc
	for _, a := range d.agents {
		if a.proc != nil {
			ps = append(ps, a.proc)
		}
	}
	d.mu.Unlock()
	for _, p := range ps {
		go p.kill(stopGrace)
	}
	for _, p := range ps {
		<-p.done
	}
	if len(ps) > 0 {
		log.Printf("stopped %d workers", len(ps))
	}
}

// DoneNote is returned to the worker by done.
const DoneNote = "Done recorded. The daemon now runs the checks itself; end your turn."

// opDone records completion. For spawned workers the daemon runs the
// profile's checks and the diff stat, then emits the done event with its
// own report; the worker's summary is passed along as text only.
func opDone(d *Daemon, a *agent, raw json.RawMessage) (any, func(), error) {
	args, err := decode[proto.DoneArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	d.mu.Lock()
	p := a.proc
	if p != nil && p.checking {
		d.mu.Unlock()
		return nil, nil, fmt.Errorf("checks for the previous done are still running")
	}
	if p != nil {
		p.checking = true
	}
	d.mu.Unlock()
	if p == nil { // not spawned (tests): nothing to check
		err := d.emit(proto.Event{From: a.id, Type: proto.EvDone, Status: "unchecked", Text: args.Summary})
		return proto.NoteResult{Note: DoneNote}, nil, err
	}
	prof := d.cfg.Profiles[p.profile]
	r := checks.Runner{Wrapper: prof.CheckWrapper, Dir: p.worktree, Timeout: time.Duration(d.lim.CheckTimeoutS) * time.Second}
	d.wg.Add(1)
	p.checks.Add(1)
	go func() {
		defer d.wg.Done()
		defer p.checks.Done()
		rep := r.Report(d.ctx, prof.Checks, p.base)
		dirty, err := d.importBranch(d.ctx, r, prof.Repo, p)
		d.mu.Lock()
		imported := p.imported != ""
		d.mu.Unlock()
		switch {
		case err != nil:
			rep.ImportError = err.Error()
		case imported:
			rep.Imported = p.branch
		}
		if dirty {
			rep.Uncommitted = true
		}
		status := "checks_failed"
		if rep.Passed {
			status = "checks_passed"
		}
		d.emitAlways(proto.Event{From: a.id, Type: proto.EvDone, Status: status, Text: args.Summary, Report: &rep})
		d.mu.Lock()
		p.checking = false
		d.mu.Unlock()
	}()
	return proto.NoteResult{Note: DoneNote}, nil, nil
}

// importBranch brings the worker's branch into the source repo, so nobody
// has to enter the worker-controlled checkout on the host to get it. It
// returns whether the checkout has uncommitted changes (which are not imported).
func (d *Daemon) importBranch(ctx context.Context, r checks.Runner, repo string, p *workerProc) (dirty bool, err error) {
	head, dirty, err := r.State(ctx, p.branch)
	if err != nil {
		return false, err
	}
	d.mu.Lock()
	done := head == p.imported
	d.mu.Unlock()
	if head == p.base || done { // nothing new to import
		return dirty, nil
	}
	f, err := os.CreateTemp(d.cfg.WorkRoot, ".bundle-*")
	if err != nil {
		return dirty, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := r.Bundle(ctx, p.branch, f); err != nil {
		return dirty, err
	}
	if err := workspace.Import(ctx, repo, f.Name(), p.branch); err != nil {
		return dirty, err
	}
	d.mu.Lock()
	p.imported = head
	d.mu.Unlock()
	return dirty, nil
}

// retire runs after the worker exited: it imports commits made since the
// last done and removes the checkout. The checkout is kept if that fails or
// if it has uncommitted changes, which would otherwise be lost.
func (d *Daemon) retire(p *workerProc) string {
	prof, ok := d.cfg.Profiles[p.profile]
	if !ok {
		return "checkout kept at " + p.worktree
	}
	ctx, cancel := context.WithTimeout(context.Background(), retireTimeout)
	defer cancel()
	r := checks.Runner{Wrapper: prof.CheckWrapper, Dir: p.worktree, Timeout: retireTimeout}
	dirty, err := d.importBranch(ctx, r, prof.Repo, p)
	switch {
	case err != nil:
		return fmt.Sprintf("checkout kept at %s (import failed: %v)", p.worktree, err)
	case dirty:
		return fmt.Sprintf("checkout kept at %s (uncommitted changes)", p.worktree)
	}
	if err := os.RemoveAll(p.worktree); err != nil {
		return fmt.Sprintf("checkout %s not removed: %v", p.worktree, err)
	}
	d.mu.Lock()
	imported := p.imported != ""
	d.mu.Unlock()
	if !imported {
		return "no commits; checkout removed"
	}
	return "in the source repo; checkout removed"
}

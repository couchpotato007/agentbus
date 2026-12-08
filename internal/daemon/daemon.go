// Package daemon is the host side of agentbus: one Unix listener per agent,
// mailboxes, the orchestrator's event queue and the role policy.
//
// Identity is the listener: a connection's agent id and role are fixed by
// the socket it arrived on. Requests never carry an id or token.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"agentbus/internal/config"
	"agentbus/internal/proto"
)

type Role string

const (
	RoleOrchestrator Role = "orchestrator"
	RoleWorker       Role = "worker"
)

// OrchestratorID is the agent id (and socket directory) of the orchestrator.
const OrchestratorID = "orchestrator"

// SocketName is the socket file inside each agent's directory.
const SocketName = "bus.sock"

type Daemon struct {
	cfg    config.Config
	root   string
	lim    config.Limits
	events *queue[proto.Event]
	seq    atomic.Int64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu        sync.Mutex
	agents    map[string]*agent
	questions map[int64]question // open questions by id
	qseq      int64
	wseq      int // last worker number
}

type agent struct {
	id    string
	role  Role
	dir   string
	ln    net.Listener
	inbox *queue[string]
	proc  *workerProc // nil for the orchestrator and for test workers
}

var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// New creates the socket root (mode 0700) and the orchestrator's listener.
func New(cfg config.Config) (*Daemon, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	root := cfg.SocketRoot
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &Daemon{
		cfg:       cfg,
		root:      root,
		lim:       cfg.Limits,
		events:    newQueue[proto.Event](cfg.Limits.MaxQueue),
		ctx:       ctx,
		cancel:    cancel,
		agents:    map[string]*agent{},
		questions: map[int64]question{},
	}
	if _, err := d.addAgent(OrchestratorID, RoleOrchestrator); err != nil {
		cancel()
		return nil, err
	}
	d.wg.Add(1)
	go d.sweepQuestions()
	return d, nil
}

// SocketPath returns the host path of an agent's socket.
func (d *Daemon) SocketPath(id string) string { return filepath.Join(d.root, id, SocketName) }

// AgentDir returns the host directory that is bound into the agent's sandbox.
func (d *Daemon) AgentDir(id string) string { return filepath.Join(d.root, id) }

func (d *Daemon) Close() error {
	d.cancel()
	d.stopAll()
	d.mu.Lock()
	for id := range d.agents {
		d.removeAgentLocked(id)
	}
	d.mu.Unlock()
	d.wg.Wait()
	return nil
}

// addAgent creates <root>/<id>/ (0700) with a fresh listener in it.
func (d *Daemon) addAgent(id string, role Role) (*agent, error) {
	if !idRE.MatchString(id) {
		return nil, fmt.Errorf("invalid agent id %q", id)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.agents[id]; ok {
		return nil, fmt.Errorf("agent %q exists", id)
	}
	if role == RoleWorker && d.workerCountLocked() >= d.lim.MaxWorkers {
		return nil, fmt.Errorf("worker limit reached (%d)", d.lim.MaxWorkers)
	}
	dir := d.AgentDir(id)
	// Reuse an existing directory instead of recreating it: a running sandbox
	// may have it bind-mounted, and a new inode would leave that mount
	// pointing at a deleted directory (the orchestrator's survives daemon
	// restarts). Only the socket inside is replaced.
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return nil, err
	}
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Remove(filepath.Join(dir, SocketName)); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	sock := filepath.Join(dir, SocketName)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	a := &agent{id: id, role: role, dir: dir, ln: ln, inbox: newQueue[string](d.lim.MaxQueue)}
	d.agents[id] = a
	d.wg.Add(1)
	go d.acceptLoop(a)
	return a, nil
}

// AddWorker registers a worker and creates its socket directory.
func (d *Daemon) AddWorker(id string) error {
	_, err := d.addAgent(id, RoleWorker)
	return err
}

func (d *Daemon) removeAgentLocked(id string) {
	a, ok := d.agents[id]
	if !ok {
		return
	}
	delete(d.agents, id)
	a.ln.Close()
	// The listener removes its socket on Close. A worker's directory goes
	// with the worker; the orchestrator's stays for its next run.
	if a.role == RoleWorker {
		os.RemoveAll(a.dir)
	}
}

func (d *Daemon) workerCountLocked() int {
	n := 0
	for _, a := range d.agents {
		if a.role == RoleWorker {
			n++
		}
	}
	return n
}

func (d *Daemon) worker(id string) (*agent, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a, ok := d.agents[id]
	if !ok || a.role != RoleWorker {
		return nil, fmt.Errorf("unknown worker %q", id)
	}
	return a, nil
}

// emit appends an event for the orchestrator.
func (d *Daemon) emit(e proto.Event) error {
	e.Seq = d.seq.Add(1)
	if err := d.events.push(e); err != nil {
		return fmt.Errorf("orchestrator event queue: %w", err)
	}
	return nil
}

func (d *Daemon) acceptLoop(a *agent) {
	defer d.wg.Done()
	for {
		c, err := a.ln.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				log.Printf("%s: accept: %v", a.id, err)
			}
			return
		}
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.serveConn(a, c)
		}()
	}
}

func (d *Daemon) serveConn(a *agent, c net.Conn) {
	defer c.Close()
	stop := context.AfterFunc(d.ctx, func() { c.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	var resp proto.Response
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	var req proto.Request
	err := proto.ReadJSON(c, &req)
	c.SetReadDeadline(time.Time{})
	var undo func()
	if err == nil {
		var res any
		res, undo, err = d.dispatch(a, req)
		if err == nil {
			resp.OK = true
			if res != nil {
				resp.Result, err = json.Marshal(res)
			}
		}
	}
	if err != nil {
		resp = proto.Response{Error: err.Error()}
	}
	b, _ := json.Marshal(resp)
	if len(b) > proto.MaxMessage {
		b, _ = json.Marshal(proto.Response{Error: proto.ErrTooLarge.Error()})
	}
	c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, werr := c.Write(b); werr != nil && undo != nil {
		undo() // client went away: do not lose dequeued items
	}
	if errors.Is(err, proto.ErrTooLarge) {
		// Closing with unread input resets the connection and would drop
		// the error reply; drain a bounded amount first.
		c.SetReadDeadline(time.Now().Add(time.Second))
		io.Copy(io.Discard, io.LimitReader(c, 8*proto.MaxMessage))
	}
}

func (d *Daemon) listWorkers() proto.WorkersResult {
	d.mu.Lock()
	defer d.mu.Unlock()
	res := proto.WorkersResult{Workers: []proto.WorkerInfo{}}
	for _, a := range d.agents {
		if a.role == RoleWorker {
			w := proto.WorkerInfo{ID: a.id, Inbox: a.inbox.len()}
			if p := a.proc; p != nil {
				w.Profile, w.Ticket, w.Worktree, w.Branch = p.profile, p.ticket, p.worktree, p.branch
			}
			res.Workers = append(res.Workers, w)
		}
	}
	sort.Slice(res.Workers, func(i, j int) bool { return res.Workers[i].ID < res.Workers[j].ID })
	return res
}

type question struct {
	worker string
	text   string
	asked  time.Time
}

// emitAlways is emit for events that must not be dropped (e.g. exited).
func (d *Daemon) emitAlways(e proto.Event) {
	e.Seq = d.seq.Add(1)
	d.events.pushAlways(e)
}

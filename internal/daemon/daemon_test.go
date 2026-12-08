package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"agentbus/internal/config"
	"agentbus/internal/proto"
)

// testConfig uses a short root: Unix socket paths are limited to 108 bytes.
func testConfig(t *testing.T) config.Config {
	t.Helper()
	root, err := os.MkdirTemp("", "ab")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	return config.Config{SocketRoot: root + "/bus", WorkRoot: root + "/work", Limits: config.DefaultLimits}
}

func newTestDaemon(t *testing.T, lim config.Limits) *Daemon {
	t.Helper()
	cfg := testConfig(t)
	cfg.Limits = lim
	return startDaemon(t, cfg)
}

func startDaemon(t *testing.T, cfg config.Config) *Daemon {
	t.Helper()
	d, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func call(t *testing.T, sock, op string, args, res any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // spawn clones; slow in some sandboxes
	defer cancel()
	return proto.Call(ctx, sock, op, args, res)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestRoundTrip(t *testing.T) {
	d := newTestDaemon(t, config.DefaultLimits)
	_, err := d.addAgent("w-1", RoleWorker)
	must(t, err)
	orch, w1 := d.SocketPath(OrchestratorID), d.SocketPath("w-1")

	must(t, call(t, orch, proto.OpSend, proto.SendArgs{WorkerID: "w-1", Text: "implement X"}, nil))
	var next proto.NextResult
	must(t, call(t, w1, proto.OpNextMessage, proto.WaitArgs{TimeoutS: 1}, &next))
	if !next.Got || next.Text != "implement X" {
		t.Fatalf("next = %+v", next)
	}

	must(t, call(t, w1, proto.OpReport, proto.ReportArgs{Status: "working", Text: "tests green"}, nil))
	var pend proto.PendingResult
	must(t, call(t, orch, proto.OpPending, nil, &pend))
	if pend.Count != 1 || !strings.Contains(pend.Summary[0], "w-1 progress") {
		t.Fatalf("pending = %+v", pend)
	}
	// pending does not consume
	must(t, call(t, orch, proto.OpPending, nil, &pend))
	if pend.Count != 1 {
		t.Fatalf("pending consumed events: %+v", pend)
	}

	var evs proto.EventsResult
	must(t, call(t, orch, proto.OpWaitEvents, proto.WaitArgs{TimeoutS: 1}, &evs))
	if len(evs.Events) != 1 {
		t.Fatalf("events = %+v", evs)
	}
	e := evs.Events[0]
	if e.From != "w-1" || e.Type != proto.EvProgress || e.Status != "working" || e.Text != "tests green" {
		t.Fatalf("event = %+v", e)
	}
	must(t, call(t, orch, proto.OpPending, nil, &pend))
	if pend.Count != 0 {
		t.Fatalf("wait_events did not consume: %+v", pend)
	}
}

func TestWaitEventsBlocksUntilEvent(t *testing.T) {
	d := newTestDaemon(t, config.DefaultLimits)
	_, err := d.addAgent("w-1", RoleWorker)
	must(t, err)
	go func() {
		time.Sleep(100 * time.Millisecond)
		call(t, d.SocketPath("w-1"), proto.OpDone, proto.DoneArgs{Summary: "ok"}, nil)
	}()
	var evs proto.EventsResult
	must(t, call(t, d.SocketPath(OrchestratorID), proto.OpWaitEvents, proto.WaitArgs{TimeoutS: 3}, &evs))
	if len(evs.Events) != 1 || evs.Events[0].Type != proto.EvDone {
		t.Fatalf("events = %+v", evs)
	}
}

// pending with timeout_s (agentbus watch) blocks until an event is queued
// and consumes nothing.
func TestPendingWaits(t *testing.T) {
	d := newTestDaemon(t, config.DefaultLimits)
	_, err := d.addAgent("w-1", RoleWorker)
	must(t, err)
	orch := d.SocketPath(OrchestratorID)
	start := time.Now()
	go func() {
		time.Sleep(300 * time.Millisecond)
		call(t, d.SocketPath("w-1"), proto.OpAsk, proto.AskArgs{Question: "q?"}, nil)
	}()
	var pend proto.PendingResult
	must(t, call(t, orch, proto.OpPending, proto.WaitArgs{TimeoutS: 5}, &pend))
	if el := time.Since(start); pend.Count != 1 || el < 250*time.Millisecond || el > 4*time.Second {
		t.Fatalf("pending = %+v after %v", pend, el)
	}
	var evs proto.EventsResult
	must(t, call(t, orch, proto.OpWaitEvents, proto.WaitArgs{TimeoutS: 1}, &evs))
	if len(evs.Events) != 1 || evs.Events[0].Type != proto.EvQuestion {
		t.Fatalf("watch consumed the event: %+v", evs)
	}
}

func TestWaitEventsTimeout(t *testing.T) {
	d := newTestDaemon(t, config.DefaultLimits)
	start := time.Now()
	var evs proto.EventsResult
	must(t, call(t, d.SocketPath(OrchestratorID), proto.OpWaitEvents, proto.WaitArgs{TimeoutS: 1}, &evs))
	if len(evs.Events) != 0 || time.Since(start) < 900*time.Millisecond {
		t.Fatalf("events = %+v after %v", evs, time.Since(start))
	}
}

// Identity comes only from the listener: a worker cannot claim another id.
func TestIdentityFromListener(t *testing.T) {
	d := newTestDaemon(t, config.DefaultLimits)
	for _, id := range []string{"w-1", "w-2"} {
		_, err := d.addAgent(id, RoleWorker)
		must(t, err)
	}
	must(t, call(t, d.SocketPath("w-2"), proto.OpReport, proto.ReportArgs{Text: "hi"}, nil))
	var evs proto.EventsResult
	must(t, call(t, d.SocketPath(OrchestratorID), proto.OpWaitEvents, proto.WaitArgs{TimeoutS: 1}, &evs))
	if evs.Events[0].From != "w-2" {
		t.Fatalf("from = %q", evs.Events[0].From)
	}

	// spoofing fields in args is rejected outright
	spoof := map[string]any{"status": "x", "text": "y", "from": "w-1"}
	err := call(t, d.SocketPath("w-2"), proto.OpReport, spoof, nil)
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("spoof err = %v", err)
	}
	// worker-only mailbox: w-2 cannot read w-1's messages
	must(t, call(t, d.SocketPath(OrchestratorID), proto.OpSend, proto.SendArgs{WorkerID: "w-1", Text: "for w-1"}, nil))
	var next proto.NextResult
	must(t, call(t, d.SocketPath("w-2"), proto.OpNextMessage, proto.WaitArgs{TimeoutS: 0}, &next))
	if next.Got {
		t.Fatalf("w-2 got w-1's message")
	}
}

func TestPolicy(t *testing.T) {
	d := newTestDaemon(t, config.DefaultLimits)
	_, err := d.addAgent("w-1", RoleWorker)
	must(t, err)
	orch, w1 := d.SocketPath(OrchestratorID), d.SocketPath("w-1")

	denied := []struct{ sock, op string }{
		{w1, proto.OpSpawnWorker}, {w1, proto.OpSend}, {w1, proto.OpStopWorker},
		{w1, proto.OpWaitEvents}, {w1, proto.OpPending}, {w1, proto.OpListWorkers},
		{w1, proto.OpAnswer},
		{orch, proto.OpReport}, {orch, proto.OpDone}, {orch, proto.OpNextMessage},
		{orch, proto.OpAsk},
	}
	for _, c := range denied {
		err := call(t, c.sock, c.op, nil, nil)
		var re *proto.RemoteError
		if !errors.As(err, &re) {
			t.Errorf("%s via %s: err = %v, want denial", c.op, c.sock, err)
		}
	}
	if err := call(t, orch, "exec", map[string]string{"cmd": "sh"}, nil); err == nil || !strings.Contains(err.Error(), "unknown op") {
		t.Fatalf("exec err = %v", err)
	}
	// send to a non-worker (the orchestrator itself) fails
	if err := call(t, orch, proto.OpSend, proto.SendArgs{WorkerID: OrchestratorID, Text: "x"}, nil); err == nil {
		t.Fatal("send to orchestrator succeeded")
	}
}

func TestPermissions(t *testing.T) {
	d := newTestDaemon(t, config.DefaultLimits)
	_, err := d.addAgent("w-1", RoleWorker)
	must(t, err)
	for _, p := range []string{d.root, d.AgentDir(OrchestratorID), d.AgentDir("w-1")} {
		st, err := os.Stat(p)
		must(t, err)
		if st.Mode().Perm() != 0o700 {
			t.Errorf("%s mode %v", p, st.Mode().Perm())
		}
	}
	st, err := os.Stat(d.SocketPath("w-1"))
	must(t, err)
	if st.Mode().Perm() != 0o600 {
		t.Errorf("socket mode %v", st.Mode().Perm())
	}
}

func TestLimits(t *testing.T) {
	d := newTestDaemon(t, config.Limits{MaxWorkers: 1, MaxQueue: 2, MaxWaitS: 1, AnswerTimeoutS: 60, CheckTimeoutS: 60})
	_, err := d.addAgent("w-1", RoleWorker)
	must(t, err)
	if _, err := d.addAgent("w-2", RoleWorker); err == nil {
		t.Fatal("worker limit not enforced")
	}
	if _, err := d.addAgent("../x", RoleWorker); err == nil {
		t.Fatal("bad id accepted")
	}
	orch := d.SocketPath(OrchestratorID)
	for i := 0; i < 2; i++ {
		must(t, call(t, orch, proto.OpSend, proto.SendArgs{WorkerID: "w-1", Text: "m"}, nil))
	}
	if err := call(t, orch, proto.OpSend, proto.SendArgs{WorkerID: "w-1", Text: "m"}, nil); err == nil {
		t.Fatal("mailbox limit not enforced")
	}
	// long-polls are capped by MaxWait
	start := time.Now()
	must(t, call(t, orch, proto.OpWaitEvents, proto.WaitArgs{TimeoutS: 60}, nil))
	if time.Since(start) > 3*time.Second {
		t.Fatal("MaxWait not enforced")
	}
}

func TestOversizeRequest(t *testing.T) {
	d := newTestDaemon(t, config.DefaultLimits)
	c, err := net.Dial("unix", d.SocketPath(OrchestratorID))
	must(t, err)
	defer c.Close()
	go func() {
		big := `{"op":"pending","args":{"x":"` + strings.Repeat("a", proto.MaxMessage) + `"}}`
		c.Write([]byte(big))
		c.(*net.UnixConn).CloseWrite()
	}()
	var resp proto.Response
	must(t, proto.ReadJSON(c, &resp))
	if resp.OK || !strings.Contains(resp.Error, "exceeds") {
		t.Fatalf("resp = %+v", resp)
	}
	// client side refuses too
	err = call(t, d.SocketPath(OrchestratorID), proto.OpPending, json.RawMessage(`"`+strings.Repeat("a", proto.MaxMessage)+`"`), nil)
	if !errors.Is(err, proto.ErrTooLarge) {
		t.Fatalf("client err = %v", err)
	}
}

// A dequeued message is not lost if the client disconnects before the reply.
func TestRequeueOnDisconnect(t *testing.T) {
	d := newTestDaemon(t, config.DefaultLimits)
	_, err := d.addAgent("w-1", RoleWorker)
	must(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	go func() { // runner gives up before anything arrives
		proto.Call(ctx, d.SocketPath("w-1"), proto.OpNextMessage, proto.WaitArgs{TimeoutS: 1}, nil)
	}()
	<-ctx.Done()
	time.Sleep(50 * time.Millisecond)
	must(t, call(t, d.SocketPath(OrchestratorID), proto.OpSend, proto.SendArgs{WorkerID: "w-1", Text: "m"}, nil))
	time.Sleep(1200 * time.Millisecond) // abandoned poll consumes "m", fails to write, requeues
	var next proto.NextResult
	must(t, call(t, d.SocketPath("w-1"), proto.OpNextMessage, proto.WaitArgs{TimeoutS: 1}, &next))
	if !next.Got || next.Text != "m" {
		t.Fatalf("message lost: %+v", next)
	}
}

// Restarting the daemon keeps the orchestrator's directory (same inode), so
// a sandbox that has it bind-mounted reaches the new daemon.
func TestRestartKeepsOrchestratorDir(t *testing.T) {
	cfg := testConfig(t)
	d1, err := New(cfg)
	must(t, err)
	dir := d1.AgentDir(OrchestratorID)
	before, err := os.Stat(dir)
	must(t, err)
	d1.Close()
	if _, err := os.Stat(d1.SocketPath(OrchestratorID)); !os.IsNotExist(err) {
		t.Fatalf("socket left after Close: %v", err)
	}
	d2 := startDaemon(t, cfg)
	after, err := os.Stat(dir)
	must(t, err)
	if !os.SameFile(before, after) {
		t.Fatal("orchestrator dir was recreated")
	}
	must(t, call(t, d2.SocketPath(OrchestratorID), proto.OpPending, nil, nil))
}

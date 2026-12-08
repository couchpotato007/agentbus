package mcp

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"agentbus/internal/daemon"
	"agentbus/internal/daemontest"
)

func setup(t *testing.T) *daemon.Daemon {
	t.Helper()
	d := daemontest.New(t, nil)
	if err := d.AddWorker("w-1"); err != nil {
		t.Fatal(err)
	}
	return d
}

func connect(t *testing.T, sock, role string) *mcp.ClientSession {
	t.Helper()
	s, err := NewServer(sock, role)
	if err != nil {
		t.Fatal(err)
	}
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

func TestToolsPerRole(t *testing.T) {
	d := setup(t)
	for role, want := range map[string][]string{
		"orchestrator": {"answer", "list_workers", "pending", "send", "spawn_worker", "stop_worker", "wait_events"},
		"worker":       {"ask_orchestrator", "done", "report"},
	} {
		cs := connect(t, d.SocketPath(daemon.OrchestratorID), role)
		lt, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tl := range lt.Tools {
			got = append(got, tl.Name)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s tools = %v, want %v", role, got, want)
		}
	}
	if _, err := NewServer("x", "admin"); err == nil {
		t.Error("unknown role accepted")
	}
}

func TestForwarding(t *testing.T) {
	d := setup(t)
	orch := connect(t, d.SocketPath(daemon.OrchestratorID), "orchestrator")
	work := connect(t, d.SocketPath("w-1"), "worker")

	if out, isErr := callTool(t, work, "report", map[string]any{"status": "working", "text": "step 1"}); isErr {
		t.Fatalf("report: %s", out)
	}
	out, _ := callTool(t, orch, "pending", nil)
	if !strings.Contains(out, `"count":1`) {
		t.Fatalf("pending: %s", out)
	}
	out, _ = callTool(t, orch, "wait_events", map[string]any{"timeout_s": 1})
	if !strings.Contains(out, `"from":"w-1"`) || !strings.Contains(out, `"text":"step 1"`) {
		t.Fatalf("wait_events: %s", out)
	}
	// daemon errors become tool errors visible to the model
	out, isErr := callTool(t, orch, "send", map[string]any{"worker_id": "w-404", "text": "x"})
	if !isErr || !strings.Contains(out, "unknown worker") {
		t.Fatalf("send: %v %s", isErr, out)
	}
}

// The role only filters the tool list; the daemon still enforces policy.
func TestPolicyEnforcedByDaemon(t *testing.T) {
	d := setup(t)
	cs := connect(t, d.SocketPath("w-1"), "orchestrator") // worker socket, wrong role
	out, isErr := callTool(t, cs, "send", map[string]any{"worker_id": "w-1", "text": "x"})
	if !isErr || !strings.Contains(out, "not permitted") {
		t.Fatalf("send via worker socket: %v %s", isErr, out)
	}
}

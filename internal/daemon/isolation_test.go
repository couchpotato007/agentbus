package daemon_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"agentbus/internal/daemon"
	"agentbus/internal/daemontest"
	"agentbus/internal/proto"
)

// TestMain doubles as the probe that runs inside the sandbox: it tries to
// use every socket path given in AB_PROBE and prints one result per path.
func TestMain(m *testing.M) {
	if paths := os.Getenv("AB_PROBE"); paths != "" {
		for _, p := range strings.Split(paths, ",") {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			err := proto.Call(ctx, p, proto.OpReport, proto.ReportArgs{Status: "probe", Text: p}, nil)
			cancel()
			fmt.Printf("%s=%v\n", p, err == nil)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// A worker sandbox binds only its own agent directory (as the jail wrappers
// do), so other agents' sockets are unreachable from inside.
func TestSandboxSeesOnlyOwnSocket(t *testing.T) {
	if err := exec.Command("bwrap", "--ro-bind", "/", "/", "true").Run(); err != nil {
		t.Skipf("bwrap unavailable: %v", err)
	}
	d := daemontest.New(t, nil)
	for _, id := range []string{"w-1", "w-2"} {
		if err := d.AddWorker(id); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	probe := []string{
		"/run/agentbus/bus.sock",
		"/run/agentbus/../orchestrator/bus.sock",
		"/run/agentbus/../w-2/bus.sock",
		d.SocketPath(daemon.OrchestratorID),
		d.SocketPath("w-2"),
		d.SocketPath("w-1"),
	}
	cmd := exec.Command("bwrap",
		"--ro-bind", "/nix/store", "/nix/store",
		"--ro-bind", self, "/probe",
		"--bind", d.AgentDir("w-1"), "/run/agentbus",
		"--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp",
		"--unshare-all", "--die-with-parent", "--clearenv",
		"--setenv", "AB_PROBE", strings.Join(probe, ","),
		"/probe")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bwrap: %v\n%s", err, out)
	}
	want := fmt.Sprintf("%s=true\n%s=false\n%s=false\n%s=false\n%s=false\n%s=false\n",
		probe[0], probe[1], probe[2], probe[3], probe[4], probe[5])
	if string(out) != want {
		t.Fatalf("probe results:\n%s\nwant:\n%s", out, want)
	}
	// the one reachable socket identified the caller as w-1
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var evs proto.EventsResult
	if err := proto.Call(ctx, d.SocketPath(daemon.OrchestratorID), proto.OpWaitEvents, proto.WaitArgs{TimeoutS: 1}, &evs); err != nil {
		t.Fatal(err)
	}
	if len(evs.Events) != 1 || evs.Events[0].From != "w-1" {
		t.Fatalf("events = %+v", evs.Events)
	}
}

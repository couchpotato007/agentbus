package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agentbus/internal/daemon"
	"agentbus/internal/daemontest"
	"agentbus/internal/proto"
)

func TestStop(t *testing.T) {
	d := daemontest.New(t, nil)
	orch := d.SocketPath(daemon.OrchestratorID)
	ctx := context.Background()

	var out bytes.Buffer
	if err := Stop(ctx, orch, &out); err != nil || out.Len() != 0 {
		t.Fatalf("no events: err=%v out=%q", err, out.String())
	}

	if err := d.AddWorker("w-1"); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for i := 0; i < 12; i++ {
		if err := proto.Call(cctx, d.SocketPath("w-1"), proto.OpReport, proto.ReportArgs{Text: "x"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := Stop(ctx, orch, &out); err != nil {
		t.Fatal(err)
	}
	var got struct{ Decision, Reason string }
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("%v: %q", err, out.String())
	}
	if got.Decision != "block" || !strings.HasPrefix(got.Reason, "12 new agentbus events") || !strings.Contains(got.Reason, "… 2 more") {
		t.Fatalf("got %+v", got)
	}

	// daemon down: never block
	out.Reset()
	if err := Stop(ctx, t.TempDir()+"/nope.sock", &out); err != nil || out.Len() != 0 {
		t.Fatalf("daemon down: err=%v out=%q", err, out.String())
	}
}

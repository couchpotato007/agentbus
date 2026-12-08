package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentbus/internal/daemon"
	"agentbus/internal/daemontest"
	"agentbus/internal/proto"
)

func newDaemon(t *testing.T) *daemon.Daemon {
	t.Helper()
	d := daemontest.New(t, nil)
	if err := d.AddWorker("w-1"); err != nil {
		t.Fatal(err)
	}
	return d
}

// fakeAgent asks a question on its first turn and reports done once answered.
type fakeAgent struct {
	tb     *testing.T
	sock   string
	events chan Event
}

func (f *fakeAgent) Start(context.Context) error { return nil }
func (f *fakeAgent) Events() <-chan Event        { return f.events }
func (f *fakeAgent) Stop() error                 { return nil }
func (f *fakeAgent) Send(ctx context.Context, text string) error {
	go func() {
		var err error
		if strings.HasPrefix(text, "[agentbus] Answer") {
			err = proto.Call(ctx, f.sock, proto.OpDone, proto.DoneArgs{Summary: "got: " + text}, nil)
		} else {
			var res proto.AskResult
			err = proto.Call(ctx, f.sock, proto.OpAsk, proto.AskArgs{Question: "which db?"}, &res)
			if err == nil && res.Note != daemon.AskNote {
				f.tb.Errorf("note = %q", res.Note)
			}
		}
		f.events <- Event{Kind: TurnEnd, Text: "turn over", Err: err}
	}()
	return nil
}

func waitEvent(tb *testing.T, orch, typ string) proto.Event {
	tb.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var evs proto.EventsResult
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := proto.Call(ctx, orch, proto.OpWaitEvents, proto.WaitArgs{TimeoutS: 1}, &evs)
		cancel()
		if err != nil {
			tb.Fatal(err)
		}
		for _, e := range evs.Events {
			if e.Type == typ {
				return e
			}
		}
	}
	tb.Fatalf("no %s event", typ)
	return proto.Event{}
}

func TestAskAnswerRoundTrip(tt *testing.T) {
	d := newDaemon(tt)
	orch, wsock := d.SocketPath(daemon.OrchestratorID), d.SocketPath("w-1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, wsock, &fakeAgent{tb: tt, sock: wsock, events: make(chan Event, 1)}) }()

	cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
	defer ccancel()
	if err := proto.Call(cctx, orch, proto.OpSend, proto.SendArgs{WorkerID: "w-1", Text: "task"}, nil); err != nil {
		tt.Fatal(err)
	}
	q := waitEvent(tt, orch, proto.EvQuestion)
	if q.From != "w-1" || q.ID == 0 || q.Text != "which db?" {
		tt.Fatalf("question = %+v", q)
	}
	if err := proto.Call(cctx, orch, proto.OpAnswer, proto.AnswerArgs{QuestionID: q.ID, Text: "sqlite"}, nil); err != nil {
		tt.Fatal(err)
	}
	// answering twice fails: the question is closed
	if err := proto.Call(cctx, orch, proto.OpAnswer, proto.AnswerArgs{QuestionID: q.ID, Text: "again"}, nil); err == nil {
		tt.Fatal("second answer accepted")
	}
	e := waitEvent(tt, orch, proto.EvDone)
	if !strings.Contains(e.Text, "#1:\nsqlite") {
		tt.Fatalf("done = %+v", e)
	}
	cancel()
	if err := <-done; err != nil {
		tt.Fatal(err)
	}
}

const fakeOpencode = `#!/bin/sh
if [ "$1" = serve ]; then
  echo "$@ pw=$OPENCODE_PASSWORD" >> "$LOG.serve"
  echo '{"url":"http://127.0.0.1:4242"}'
  cat >/dev/null  # runs until stdin closes
  echo stopped >> "$LOG.serve"
  exit 0
fi
echo "$@ pw=$OPENCODE_PASSWORD" >> "$LOG"
msg=$(cat)
case "$msg" in
  fail) echo '{"type":"error","error":{"message":"boom"}}'; exit 1 ;;
esac
echo 'not json'
echo '{"type":"step_start","sessionID":"ses_0fake"}'
# the session must be published while the turn still runs
if [ -n "$HOLD" ] && [ ! -e "$HOLD" ]; then
  while [ ! -e "$HOLD" ]; do sleep 0.02; done
fi
echo '{"type":"text","sessionID":"ses_0fake","part":{"messageID":"m1","text":"thinking"}}'
echo '{"type":"text","part":{"messageID":"m2","text":"echo: "}}'
printf '{"type":"text","part":{"messageID":"m2","text":"%s"}}\n' "$msg"
`

func TestOpencodeAdapter(tt *testing.T) {
	dir := tt.TempDir()
	bin := filepath.Join(dir, "opencode")
	if err := os.WriteFile(bin, []byte(fakeOpencode), 0o755); err != nil {
		tt.Fatal(err)
	}
	log := filepath.Join(dir, "log")
	tt.Setenv("LOG", log)
	o := NewOpencode([]string{bin, "run", "--auto"})
	o.AttachFile = filepath.Join(dir, AttachName)
	ctx := context.Background()
	if err := o.Start(ctx); err != nil {
		tt.Fatal(err)
	}
	readAttach := func() Attach {
		var a Attach
		b, err := os.ReadFile(o.AttachFile)
		if err != nil {
			tt.Fatal(err)
		}
		if err := json.Unmarshal(b, &a); err != nil {
			tt.Fatal(err)
		}
		if fi, _ := os.Stat(o.AttachFile); fi.Mode().Perm() != 0o600 {
			tt.Fatalf("attach file mode %v", fi.Mode())
		}
		return a
	}
	a := readAttach()
	if a.URL != "http://127.0.0.1:4242" || len(a.Password) < 40 || a.Session != "" {
		tt.Fatalf("attach after start = %+v", a)
	}
	turn := func(msg string) Event {
		if err := o.Send(ctx, msg); err != nil {
			tt.Fatal(err)
		}
		select {
		case ev := <-o.Events():
			return ev
		case <-time.After(5 * time.Second):
			tt.Fatal("no turn end")
		}
		return Event{}
	}
	// turn 1 is held after opencode reported the session: the attach file
	// must already carry it, so a pane can follow the running turn
	hold := filepath.Join(dir, "hold")
	tt.Setenv("HOLD", hold)
	if err := o.Send(ctx, "--model evil"); err != nil {
		tt.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); readAttach().Session != "ses_0fake"; {
		if time.Now().After(deadline) {
			tt.Fatal("session not published during the first turn")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		tt.Fatal(err)
	}
	var ev Event
	select {
	case ev = <-o.Events():
	case <-time.After(5 * time.Second):
		tt.Fatal("no turn end")
	}
	if ev.Kind != TurnEnd || ev.Err != nil || ev.Text != "echo: --model evil" {
		tt.Fatalf("turn 1 = %+v", ev)
	}
	if ev := turn("fail"); ev.Err == nil || !strings.Contains(ev.Err.Error(), "boom") {
		tt.Fatalf("turn 2 = %+v", ev)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		tt.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	// every turn goes to the worker's server; opencode creates the session on
	// the first turn, later turns continue it
	srv, pw := " --server http://127.0.0.1:4242", " pw="+a.Password
	want := []string{"run --auto" + srv + " --format json" + pw, "run --auto" + srv + " --session ses_0fake --format json" + pw}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		tt.Fatalf("args per turn = %q, want %q (message must not be an argument)", lines, want)
	}
	if a := readAttach(); a.Session != "ses_0fake" {
		tt.Fatalf("attach after turn = %+v", a)
	}
	o.Stop()
	if _, err := os.Stat(o.AttachFile); !os.IsNotExist(err) {
		tt.Fatal("attach file left after Stop")
	}
	sv, _ := os.ReadFile(log + ".serve")
	if got := string(sv); got != "serve --stdio --hostname 127.0.0.1 --port 0"+pw+"\nstopped\n" {
		tt.Fatalf("server log = %q", got)
	}
}

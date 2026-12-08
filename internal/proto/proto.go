// Package proto defines the agentbus wire protocol: one JSON request and one
// JSON response per Unix-socket connection, each at most MaxMessage bytes.
// The client half-closes after writing its request; each side reads to EOF.
package proto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// MaxMessage is the largest request or response accepted on the wire.
const MaxMessage = 1 << 20

var ErrTooLarge = fmt.Errorf("message exceeds %d bytes", MaxMessage)

// MaxText caps any single text field (messages, questions, answers, reports),
// so one event or message always fits in a response.
const MaxText = 512 << 10

// Ops. Which role may call which op is decided by the daemon's policy table.
const (
	// orchestrator
	OpSpawnWorker = "spawn_worker"
	OpSend        = "send"
	OpAnswer      = "answer"
	OpWaitEvents  = "wait_events"
	OpPending     = "pending"
	OpListWorkers = "list_workers"
	OpStopWorker  = "stop_worker"
	// worker
	OpAsk         = "ask_orchestrator"
	OpReport      = "report"
	OpDone        = "done"
	OpNextMessage = "next_message" // used by the runner to fetch its next turn
)

// Event types delivered to the orchestrator.
const (
	EvQuestion = "question"
	EvProgress = "progress"
	EvDone     = "done"
	EvExited   = "exited"
	EvTimeout  = "timeout"
)

type Request struct {
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args,omitempty"`
}

type Response struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// Event is worker output as data: it is never meant to be read as instructions.
type Event struct {
	Seq    int64  `json:"seq"`
	From   string `json:"from"`
	Type   string `json:"type"`
	ID     int64  `json:"id,omitempty"` // question id for type=question/timeout
	Status string `json:"status,omitempty"`
	Text   string `json:"text,omitempty"`
	// Report is set on done events from spawned workers: the daemon's own
	// check results. Text then holds the worker's summary, which is not evidence.
	Report *CheckReport `json:"report,omitempty"`
}

type SendArgs struct {
	WorkerID string `json:"worker_id" jsonschema:"target worker id, e.g. w-1"`
	Text     string `json:"text" jsonschema:"message delivered to the worker as its next turn"`
}

type WaitArgs struct {
	TimeoutS int `json:"timeout_s,omitempty" jsonschema:"seconds to block before returning empty"`
}

type EventsResult struct {
	Events []Event `json:"events"`
}

type PendingResult struct {
	Count   int      `json:"count"`
	Summary []string `json:"summary"`
}

type WorkerInfo struct {
	ID       string `json:"id"`
	Inbox    int    `json:"inbox"`
	Profile  string `json:"profile,omitempty"`
	Ticket   string `json:"ticket,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	Branch   string `json:"branch,omitempty"`
}

type SpawnArgs struct {
	Profile string `json:"profile" jsonschema:"profile name from the daemon config"`
	Ticket  string `json:"ticket" jsonschema:"ticket id: letters, digits, . _ -"`
	Task    string `json:"task,omitempty" jsonschema:"task text; delivered as the worker's first message"`
}

type SpawnResult struct {
	WorkerID string `json:"worker_id"`
	Worktree string `json:"worktree"`
	Branch   string `json:"branch"`
}

type StopArgs struct {
	WorkerID string `json:"worker_id" jsonschema:"worker to stop"`
}

type WorkersResult struct {
	Workers []WorkerInfo `json:"workers"`
}

type ReportArgs struct {
	Status string `json:"status" jsonschema:"short status, e.g. working or blocked"`
	Text   string `json:"text" jsonschema:"progress details"`
}

type DoneArgs struct {
	Summary string `json:"summary" jsonschema:"what was done; the daemon runs the checks itself"`
}

type AskArgs struct {
	Question string `json:"question" jsonschema:"question for the orchestrator"`
}

type AskResult struct {
	QuestionID int64  `json:"question_id"`
	Note       string `json:"note"`
}

type AnswerArgs struct {
	QuestionID int64  `json:"question_id" jsonschema:"id from the question event"`
	Text       string `json:"text" jsonschema:"the answer; delivered as the worker's next turn"`
}

// NextResult is the runner's next turn; Got is false on timeout.
type NextResult struct {
	Got  bool   `json:"got"`
	Text string `json:"text,omitempty"`
}

// ReadJSON reads one message to EOF and decodes it into v.
func ReadJSON(r io.Reader, v any) error {
	b, err := io.ReadAll(io.LimitReader(r, MaxMessage+1))
	if err != nil {
		return err
	}
	if len(b) > MaxMessage {
		return ErrTooLarge
	}
	return json.Unmarshal(b, v)
}

// RemoteError is an error reported by the daemon.
type RemoteError struct{ Msg string }

func (e *RemoteError) Error() string { return e.Msg }

// Call performs one request on the socket at sock and decodes the result
// into result (if non-nil). ctx bounds the whole exchange.
func Call(ctx context.Context, sock, op string, args, result any) error {
	req := Request{Op: op}
	if args != nil {
		raw, err := json.Marshal(args)
		if err != nil {
			return err
		}
		req.Args = raw
	}
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if len(b) > MaxMessage {
		return ErrTooLarge
	}

	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	if _, err := c.Write(b); err != nil {
		return err
	}
	if err := c.(*net.UnixConn).CloseWrite(); err != nil {
		return err
	}
	var resp Response
	if err := ReadJSON(c, &resp); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("daemon closed connection")
		}
		return err
	}
	if !resp.OK {
		return &RemoteError{resp.Error}
	}
	if result != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, result)
	}
	return nil
}

// CheckReport is produced by the daemon, never by the worker.
type CheckReport struct {
	Passed    bool          `json:"passed"`
	Checks    []CheckResult `json:"checks"`
	DiffStat  string        `json:"diff_stat"`
	Untracked []string      `json:"untracked,omitempty"`
	// Imported is the branch now in the source repo (fetched from a bundle
	// made in the check jail); ImportError says why that failed.
	Imported    string `json:"imported,omitempty"`
	ImportError string `json:"import_error,omitempty"`
	// Uncommitted: the checkout has changes that are not committed (and so
	// neither imported nor safe to discard).
	Uncommitted bool `json:"uncommitted,omitempty"`
}

type CheckResult struct {
	Cmd      []string `json:"cmd"`
	Exit     int      `json:"exit"`
	TimedOut bool     `json:"timed_out,omitempty"`
	Output   string   `json:"output"` // tail
}

type NoteResult struct {
	Note string `json:"note"`
}

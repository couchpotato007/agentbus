package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"agentbus/internal/proto"
)

// handler returns a result, and optionally an undo func that re-queues
// anything it dequeued in case the response cannot be delivered.
type handler func(d *Daemon, a *agent, args json.RawMessage) (any, func(), error)

type opSpec struct {
	roles []Role
	fn    handler
}

// policy is the complete list of ops and the roles allowed to call them.
// (Filled in init to break the policy→handler→dispatch initialization cycle.)
var policy map[string]opSpec

func init() {
	policy = map[string]opSpec{
		proto.OpSend:        {[]Role{RoleOrchestrator}, opSend},
		proto.OpWaitEvents:  {[]Role{RoleOrchestrator}, opWaitEvents},
		proto.OpPending:     {[]Role{RoleOrchestrator}, opPending},
		proto.OpListWorkers: {[]Role{RoleOrchestrator}, opListWorkers},
		proto.OpAnswer:      {[]Role{RoleOrchestrator}, opAnswer},
		proto.OpSpawnWorker: {[]Role{RoleOrchestrator}, opSpawn},
		proto.OpStopWorker:  {[]Role{RoleOrchestrator}, opStop},
		proto.OpAsk:         {[]Role{RoleWorker}, opAsk},
		proto.OpReport:      {[]Role{RoleWorker}, opReport},
		proto.OpDone:        {[]Role{RoleWorker}, opDone},
		proto.OpNextMessage: {[]Role{RoleWorker}, opNextMessage},
	}
}

func (d *Daemon) dispatch(a *agent, req proto.Request) (any, func(), error) {
	spec, ok := policy[req.Op]
	if !ok {
		return nil, nil, fmt.Errorf("unknown op %q", req.Op)
	}
	for _, r := range spec.roles {
		if r == a.role {
			return spec.fn(d, a, req.Args)
		}
	}
	return nil, nil, fmt.Errorf("op %q not permitted for role %s", req.Op, a.role)
}

// decode parses args strictly: unknown fields (e.g. a spoofed "from") are errors.
// replyBudget leaves headroom below the wire limit for the response envelope.
const replyBudget = proto.MaxMessage - 64<<10

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) > proto.MaxText {
		return v, fmt.Errorf("args exceed %d bytes", proto.MaxText)
	}
	if len(raw) == 0 {
		return v, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, fmt.Errorf("bad args: %w", err)
	}
	return v, nil
}

func (d *Daemon) waitCtx(timeoutS int) (context.Context, context.CancelFunc) {
	t := time.Duration(max(timeoutS, 0)) * time.Second
	return context.WithTimeout(d.ctx, min(t, time.Duration(d.lim.MaxWaitS)*time.Second))
}

func opSend(d *Daemon, _ *agent, raw json.RawMessage) (any, func(), error) {
	args, err := decode[proto.SendArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	w, err := d.worker(args.WorkerID)
	if err != nil {
		return nil, nil, err
	}
	if err := w.inbox.push(args.Text); err != nil {
		return nil, nil, fmt.Errorf("mailbox of %s: %w", w.id, err)
	}
	return struct{}{}, nil, nil
}

func opWaitEvents(d *Daemon, _ *agent, raw json.RawMessage) (any, func(), error) {
	args, err := decode[proto.WaitArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := d.waitCtx(args.TimeoutS)
	defer cancel()
	evs := d.events.wait(ctx, 0)
	// Keep the reply under the wire limit; the rest stays queued. Every
	// event fits on its own because args (and so texts) are capped at MaxText.
	size := 0
	for i, e := range evs {
		b, _ := json.Marshal(e)
		if size += len(b) + 1; size > replyBudget && i > 0 {
			d.events.requeue(evs[i:])
			evs = evs[:i]
			break
		}
	}
	if evs == nil {
		evs = []proto.Event{}
	}
	return proto.EventsResult{Events: evs}, func() { d.events.requeue(evs) }, nil
}

// opPending summarizes queued events without consuming them. With
// timeout_s it first blocks until at least one is queued (agentbus watch).
func opPending(d *Daemon, _ *agent, raw json.RawMessage) (any, func(), error) {
	args, err := decode[proto.WaitArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	if args.TimeoutS > 0 {
		ctx, cancel := d.waitCtx(args.TimeoutS)
		defer cancel()
		d.events.waitAny(ctx)
	}
	evs := d.events.peek()
	res := proto.PendingResult{Count: len(evs), Summary: []string{}}
	for _, e := range evs {
		res.Summary = append(res.Summary, summarize(e))
	}
	return res, nil, nil
}

func summarize(e proto.Event) string {
	s := e.From + " " + e.Type
	if e.ID != 0 {
		s += fmt.Sprintf(" #%d", e.ID)
	}
	if e.Status != "" {
		s += " [" + e.Status + "]"
	}
	if t := []rune(e.Text); len(t) > 80 {
		s += ": " + string(t[:80]) + "…"
	} else if len(t) > 0 {
		s += ": " + e.Text
	}
	return s
}

func opListWorkers(d *Daemon, _ *agent, raw json.RawMessage) (any, func(), error) {
	if _, err := decode[struct{}](raw); err != nil {
		return nil, nil, err
	}
	return d.listWorkers(), nil, nil
}

func opReport(d *Daemon, a *agent, raw json.RawMessage) (any, func(), error) {
	args, err := decode[proto.ReportArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	err = d.emit(proto.Event{From: a.id, Type: proto.EvProgress, Status: args.Status, Text: args.Text})
	return struct{}{}, nil, err
}

func opNextMessage(d *Daemon, a *agent, raw json.RawMessage) (any, func(), error) {
	args, err := decode[proto.WaitArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := d.waitCtx(args.TimeoutS)
	defer cancel()
	msgs := a.inbox.wait(ctx, 1)
	if len(msgs) == 0 {
		return proto.NextResult{}, nil, nil
	}
	return proto.NextResult{Got: true, Text: msgs[0]}, func() { a.inbox.requeue(msgs) }, nil
}

// AskNote tells the worker how the answer will reach it.
const AskNote = "Question sent. End your turn now; the answer arrives as your next message."

func opAsk(d *Daemon, a *agent, raw json.RawMessage) (any, func(), error) {
	args, err := decode[proto.AskArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	d.mu.Lock()
	d.qseq++
	id := d.qseq
	d.questions[id] = question{worker: a.id, text: args.Question, asked: time.Now()}
	d.mu.Unlock()
	if err := d.emit(proto.Event{From: a.id, Type: proto.EvQuestion, ID: id, Text: args.Question}); err != nil {
		d.mu.Lock()
		delete(d.questions, id)
		d.mu.Unlock()
		return nil, nil, err
	}
	return proto.AskResult{QuestionID: id, Note: AskNote}, nil, nil
}

// FormatAnswer is how an answer appears as the worker's next message.
func FormatAnswer(id int64, text string) string {
	return fmt.Sprintf("[agentbus] Answer to your question #%d:\n%s", id, text)
}

func opAnswer(d *Daemon, _ *agent, raw json.RawMessage) (any, func(), error) {
	args, err := decode[proto.AnswerArgs](raw)
	if err != nil {
		return nil, nil, err
	}
	d.mu.Lock()
	q, ok := d.questions[args.QuestionID]
	delete(d.questions, args.QuestionID) // claim it: answered at most once
	d.mu.Unlock()
	if !ok {
		return nil, nil, fmt.Errorf("no open question #%d", args.QuestionID)
	}
	w, err := d.worker(q.worker)
	if err == nil {
		if err = w.inbox.push(FormatAnswer(args.QuestionID, args.Text)); err != nil {
			err = fmt.Errorf("mailbox of %s: %w", w.id, err)
			d.mu.Lock()
			d.questions[args.QuestionID] = q // still open; caller may retry
			d.mu.Unlock()
		}
	}
	if err != nil {
		return nil, nil, err
	}
	return struct{}{}, nil, nil
}

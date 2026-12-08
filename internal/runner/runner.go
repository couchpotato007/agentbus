// Package runner drives a worker agent from inside its sandbox: it pulls the
// next message from the bus and hands it to an Adapter as one turn.
package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"agentbus/internal/proto"
)

// EventKind is what an adapter reports.
type EventKind string

const (
	TurnEnd EventKind = "turn_end" // the agent finished handling a message
	Exited  EventKind = "exited"   // the agent is gone; the runner stops
)

type Event struct {
	Kind EventKind
	Text string // final assistant text of the turn, if known
	Err  error
}

// Adapter controls one agent. Send starts a turn; its end (or the agent's
// exit) is reported on Events. Send is never called while a turn is running.
type Adapter interface {
	Start(ctx context.Context) error
	Send(ctx context.Context, text string) error
	Events() <-chan Event
	Stop() error
}

const (
	pollTimeoutS = 60
	maxTurnText  = 4000
)

// Run loops until ctx is done, the adapter exits or the bus is unreachable.
func Run(ctx context.Context, sock string, a Adapter) error {
	if err := a.Start(ctx); err != nil {
		return err
	}
	defer a.Stop()
	for {
		var next proto.NextResult
		cctx, cancel := context.WithTimeout(ctx, (pollTimeoutS+15)*time.Second)
		err := proto.Call(cctx, sock, proto.OpNextMessage, proto.WaitArgs{TimeoutS: pollTimeoutS}, &next)
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return fmt.Errorf("next_message: %w", err)
		}
		if !next.Got {
			continue
		}
		if err := a.Send(ctx, next.Text); err != nil {
			return fmt.Errorf("send turn: %w", err)
		}
		var ev Event
		select {
		case ev = <-a.Events():
		case <-ctx.Done():
			return nil
		}
		if ev.Kind == Exited {
			return ev.Err
		}
		status, text := "turn_end", ev.Text
		if ev.Err != nil {
			status, text = "turn_error", ev.Err.Error()+"\n"+text
		}
		if r := []rune(text); len(r) > maxTurnText {
			text = "…" + string(r[len(r)-maxTurnText:])
		}
		if err := call(ctx, sock, proto.OpReport, proto.ReportArgs{Status: status, Text: text}); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var re *proto.RemoteError
			if !errors.As(err, &re) {
				return fmt.Errorf("report: %w", err)
			}
			log.Printf("report: %v", err) // e.g. event queue full: keep going
		}
	}
}

func call(ctx context.Context, sock, op string, args any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return proto.Call(ctx, sock, op, args, nil)
}

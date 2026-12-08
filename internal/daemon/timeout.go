package daemon

import (
	"fmt"
	"sort"
	"time"

	"agentbus/internal/proto"
)

// sweepEvery is how often unanswered questions are checked. Tests lower it.
var sweepEvery = time.Second

// TimeoutNote is delivered to a worker whose question expired.
func TimeoutNote(id int64) string {
	return fmt.Sprintf("[agentbus] Your question #%d was not answered in time. Continue with your best judgement, or ask again.", id)
}

// sweepQuestions expires questions older than AnswerTimeoutS: the orchestrator
// gets a timeout event and the worker a note as its next message.
func (d *Daemon) sweepQuestions() {
	defer d.wg.Done()
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	limit := time.Duration(d.lim.AnswerTimeoutS) * time.Second
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-t.C:
		}
		type expired struct {
			id int64
			q  question
		}
		var exp []expired
		d.mu.Lock()
		for id, q := range d.questions {
			if time.Since(q.asked) >= limit {
				delete(d.questions, id)
				exp = append(exp, expired{id, q})
			}
		}
		d.mu.Unlock()
		sort.Slice(exp, func(i, j int) bool { return exp[i].id < exp[j].id })
		for _, e := range exp {
			d.emitAlways(proto.Event{From: e.q.worker, Type: proto.EvTimeout, ID: e.id, Text: e.q.text})
			if w, err := d.worker(e.q.worker); err == nil {
				w.inbox.pushAlways(TimeoutNote(e.id))
			}
		}
	}
}

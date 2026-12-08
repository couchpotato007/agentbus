package daemon

import (
	"context"
	"errors"
	"sync"
)

var errQueueFull = errors.New("queue full")

// queue is a bounded FIFO whose consumers can block until it is non-empty.
type queue[T any] struct {
	mu     sync.Mutex
	items  []T
	max    int
	notify chan struct{} // closed and replaced on every push
}

func newQueue[T any](max int) *queue[T] {
	return &queue[T]{max: max, notify: make(chan struct{})}
}

// waitAny blocks until the queue is non-empty or ctx is done, consuming nothing.
func (q *queue[T]) waitAny(ctx context.Context) {
	for {
		q.mu.Lock()
		n, ch := len(q.items), q.notify
		q.mu.Unlock()
		if n > 0 {
			return
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return
		}
	}
}

func (q *queue[T]) push(v T) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) >= q.max {
		return errQueueFull
	}
	q.items = append(q.items, v)
	close(q.notify)
	q.notify = make(chan struct{})
	return nil
}

// requeue puts undelivered items back at the front, ignoring the bound.
func (q *queue[T]) requeue(vs []T) {
	if len(vs) == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(append([]T(nil), vs...), q.items...)
	close(q.notify)
	q.notify = make(chan struct{})
}

func (q *queue[T]) peek() []T {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]T(nil), q.items...)
}

func (q *queue[T]) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// wait blocks until the queue is non-empty or ctx is done, then removes and
// returns up to n items (all if n <= 0). Returns nil on ctx done.
func (q *queue[T]) wait(ctx context.Context, n int) []T {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			if n <= 0 || n > len(q.items) {
				n = len(q.items)
			}
			out := q.items[:n:n]
			q.items = append([]T(nil), q.items[n:]...)
			q.mu.Unlock()
			return out
		}
		ch := q.notify
		q.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil
		}
	}
}

// pushAlways appends v even if the queue is full (for events that must not be lost).
func (q *queue[T]) pushAlways(v T) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, v)
	close(q.notify)
	q.notify = make(chan struct{})
}

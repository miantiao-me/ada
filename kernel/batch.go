package kernel

import (
	"context"
	"sync"
)

type status uint8

const (
	waiting status = iota
	running
	complete
)

// Batch schedules tool calls in request order. The host defines which calls
// conflict and owns the results. Drive Ready and Complete on one goroutine.
type Batch struct {
	states    []status
	pending   int
	conflicts func(int, int) bool
}

func NewBatch(count int, conflicts func(int, int) bool) *Batch {
	return &Batch{states: make([]status, count), pending: count, conflicts: conflicts}
}

// Ready claims every runnable index once. Waiting calls also block conflicting
// successors, so an earlier write cannot be overtaken while it waits for a read.
func (b *Batch) Ready(yield func(int) bool) {
next:
	for i, state := range b.states {
		if state != waiting {
			continue
		}
		if b.conflicts != nil {
			for prior, s := range b.states[:i] {
				if s != complete && b.conflicts(prior, i) {
					continue next
				}
			}
		}
		b.states[i] = running
		if !yield(i) {
			return
		}
	}
}

// Complete also accepts rejected calls that never started.
func (b *Batch) Complete(index int) {
	if b.states[index] != complete {
		b.states[index] = complete
		b.pending--
	}
}

func (b *Batch) Pending() int { return b.pending }

// Claims serializes conflicting accesses after hooks rewrite tool arguments.
// Acquire and Release may be called concurrently by workers in a single batch.
type Claims[T any] struct {
	mu        sync.Mutex
	active    map[int]T
	changed   chan struct{}
	conflicts func(T, T) bool
}

func NewClaims[T any](conflicts func(T, T) bool) *Claims[T] {
	return &Claims[T]{active: make(map[int]T), changed: make(chan struct{}), conflicts: conflicts}
}

func (c *Claims[T]) Acquire(ctx context.Context, index int, access T, waiting func()) bool {
retry:
	for {
		c.mu.Lock()
		for _, other := range c.active {
			if !c.conflicts(access, other) {
				continue
			}
			changed := c.changed
			c.mu.Unlock()
			waiting()
			select {
			case <-changed:
				if ctx.Err() != nil {
					return false
				}
				continue retry
			case <-ctx.Done():
				return false
			}
		}
		c.active[index] = access
		c.mu.Unlock()
		return true
	}
}

func (c *Claims[T]) Release(index int) {
	c.mu.Lock()
	delete(c.active, index)
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

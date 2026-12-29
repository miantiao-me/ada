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
	entries   map[int]claim[T]
	changed   chan struct{}
	conflicts func(T, T) bool
}

type claim[T any] struct {
	access T
	active bool
}

func NewClaims[T any](conflicts func(T, T) bool) *Claims[T] {
	return &Claims[T]{entries: make(map[int]claim[T]), changed: make(chan struct{}), conflicts: conflicts}
}

// Reserve records a possible access before starting the batch. Release the
// reservation even if the hook rejects the call before it reaches Acquire.
func (c *Claims[T]) Reserve(index int, access T) {
	c.entries[index] = claim[T]{access: access}
}

func (c *Claims[T]) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *Claims[T]) Acquire(ctx context.Context, index int, access T, waiting func()) bool {
	c.mu.Lock()
	// Publish the actual target even while waiting for an earlier call. This
	// lets independent successors proceed as soon as the hook finishes.
	if _, reserved := c.entries[index]; reserved {
		c.notifyLocked()
	}
	c.entries[index] = claim[T]{access: access}
retry:
	for ctx.Err() == nil {
		for i, other := range c.entries {
			if (i < index || other.active) && c.conflicts(access, other.access) {
				changed := c.changed
				c.mu.Unlock()
				waiting()
				select {
				case <-changed:
				case <-ctx.Done():
				}
				c.mu.Lock()
				continue retry
			}
		}
		c.entries[index] = claim[T]{access: access, active: true}
		c.mu.Unlock()
		return true
	}
	delete(c.entries, index)
	c.notifyLocked()
	c.mu.Unlock()
	return false
}

func (c *Claims[T]) Release(index int) {
	c.mu.Lock()
	if _, ok := c.entries[index]; ok {
		delete(c.entries, index)
		c.notifyLocked()
	}
	c.mu.Unlock()
}

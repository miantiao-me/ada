package plane

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/MoeForge/moejs"
)

type pluginHostResult struct {
	owner      *Isolate
	settle     func()
	delivering bool
}

type pluginTick struct {
	results []pluginHostResult
	waiters []chan struct{}
	wake    bool
}

// PluginScheduler pumps timers and host completions in plugin load order.
type PluginScheduler struct {
	plugins func() []*Isolate
	poll    func(bool) time.Duration

	mu        sync.Mutex
	pending   pluginTick
	timerWake time.Time
	running   bool
}

func NewPluginScheduler(plugins func() []*Isolate, poll func(bool) time.Duration) *PluginScheduler {
	return &PluginScheduler{plugins: plugins, poll: poll}
}

func (s *PluginScheduler) post(result pluginHostResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending.results = append(s.pending.results, result)
	s.startLocked()
}

func (s *PluginScheduler) timerDue() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timerWake = time.Now()
	s.startLocked()
}

// Wake checks expired timers when other kernel work finishes.
func (s *PluginScheduler) Wake() {
	s.wake(nil)
}

// RunTimers waits for a timer pass before the caller continues work.
func (s *PluginScheduler) RunTimers(ctx context.Context) {
	done := make(chan struct{})
	s.wake(done)
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *PluginScheduler) wake(done chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending.wake = true
	if done != nil {
		s.pending.waiters = append(s.pending.waiters, done)
	}
	s.startLocked()
}

func (s *PluginScheduler) startLocked() {
	if !s.running {
		s.running = true
		go s.run()
	}
}

func (s *PluginScheduler) run() {
	s.mu.Lock()
	for s.pending.wake || len(s.pending.results) != 0 || !s.timerWake.IsZero() {
		tick := s.pending
		s.pending = pluginTick{}
		s.mu.Unlock()
		cutoff := s.drain(tick.results)
		for _, done := range tick.waiters {
			close(done)
		}
		s.mu.Lock()
		// One timer pass also covers concurrent wakes due by its cutoff.
		if !s.timerWake.After(cutoff) {
			s.timerWake = time.Time{}
		}
	}
	s.running = false
	s.mu.Unlock()
}

func (s *PluginScheduler) drain(batch []pluginHostResult) time.Time {
	ctx := context.Background()
	var held []*Isolate
	for _, p := range s.plugins() {
		if p.runPluginTask(ctx, func(rt *moejs.Runtime) {
			p.plugin.holdTimerWakes = true
			rt.Realm().HoldJobs()
		}) {
			held = append(held, p)
		}
	}
	delivering := make(map[*Isolate]bool, len(batch))
	for _, result := range batch {
		result.settle()
		delivering[result.owner] = delivering[result.owner] || result.delivering
	}
	var poll time.Duration
	if s.poll != nil {
		var jobsPending bool
		for _, p := range held {
			p.runPluginTask(ctx, func(rt *moejs.Runtime) { jobsPending = rt.Realm().JobsPending() })
			if jobsPending {
				break
			}
		}
		poll = s.poll(jobsPending)
	}
	// The host reactions are queued first, but no jobs run until every
	// isolate has run its due timer callbacks for this tick.
	tick := time.Now()
	for _, p := range held {
		p.runPluginTask(ctx, func(rt *moejs.Runtime) { p.drainPluginTimersAt(rt, time.Since(tick), poll) })
	}
	for _, p := range held {
		p.runPluginTask(ctx, func(rt *moejs.Runtime) {
			p.plugin.deliveringHostResult = delivering[p]
			defer func() { p.plugin.deliveringHostResult = false }()
			if err := p.releaseJobs(rt.Realm(), nil); err != nil {
				if thrown, ok := errors.AsType[*internalThrow](err); ok {
					p.reportInternalJob(rt.Realm(), thrown)
				} else if _, interrupted := errors.AsType[*moejs.InterruptedError](err); !interrupted {
					p.loopError(err)
				}
			}
		})
	}
	for _, p := range held {
		p.runPluginTask(ctx, func(rt *moejs.Runtime) {
			p.plugin.holdTimerWakes = false
			if !p.plugin.resumeTimerWakes.IsUndefined() {
				if _, err := rt.CallFunction(p.plugin.resumeTimerWakes, moejs.Undefined()); err != nil {
					p.loopError(err)
				}
			}
		})
	}
	return tick
}

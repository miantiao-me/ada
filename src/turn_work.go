package ada

import (
	"context"

	"github.com/miantiao-me/ada/src/plane"
)

// An unresolved plugin promise can leave a turn alive with no runnable work.
type turnWork struct {
	k   *Kernel
	ctx context.Context

	// Guarded by k.mu. Active work includes native tools and parallel calls.
	active  int
	waiting int
	stalled func()
}

func (k *Kernel) beginTurnWorkLocked() *turnWork {
	t := &turnWork{k: k}
	t.addLocked(1)
	return t
}

func (t *turnWork) addLocked(delta int) {
	if t != nil {
		t.active += delta
		t.k.activeTurnWork += delta
	}
}

func (t *turnWork) work(delta int) {
	if t == nil {
		return
	}
	t.k.mu.Lock()
	t.addLocked(delta)
	check := t.stalled != nil && t.active == 0 && t.waiting > 0
	t.k.mu.Unlock()
	if check {
		t.k.checkTerminalStall()
	}
}

func (t *turnWork) observePlugin(callbacks *plane.HookCallbacks) func() {
	if t == nil {
		return func() {}
	}
	return callbacks.ObserveWait(func(waiting bool) {
		t.k.mu.Lock()
		if waiting {
			t.addLocked(-1)
			t.waiting++
		} else {
			t.addLocked(1)
			t.waiting--
		}
		t.k.mu.Unlock()
	})
}

func (k *Kernel) checkTerminalStall() {
	if report := k.stalledTerminalTurn(); report != nil {
		report()
	}
}

func (k *Kernel) stalledTerminalTurn() func() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.turns) != 1 || k.notificationWork != 0 || k.hasBackgroundWorkLocked() {
		return nil
	}
	for id := range k.turns {
		t := k.sessionActivity[id].terminalTurn
		if t == nil || t.active != 0 || t.waiting == 0 || t.stalled == nil || t.ctx.Err() != nil {
			return nil
		}
		set := k.pluginSet.Load()
		if set == nil || !set.timersEnabled.Load() {
			return nil
		}
		for _, plugin := range set.snapshot() {
			if !plugin.PluginQuiescent() {
				return nil
			}
		}
		report := t.stalled
		t.stalled = nil
		return report
	}
	return nil
}

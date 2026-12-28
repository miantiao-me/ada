package ada

import (
	"context"
	"slices"
	"sync"

	"github.com/miantiao-me/ada/src/wire"
)

// A turn hands control to its parent or deferred children at its first wait.
// The caller's scope owns the channels that must outlive the local turn.
type turnSchedule struct {
	k                 *Kernel
	owner             *Scope
	admission         *reportAdmission
	initialYield      func()
	reportStarted     func()
	requestStarted    func()
	startBackground   backgroundStart
	backgroundYielded <-chan struct{}
}

func (k *Kernel) newTurnSchedule(owner *Scope, reports *reportDelivery, initialYield func()) *turnSchedule {
	t := &turnSchedule{k: k, owner: owner, initialYield: initialYield}
	if reports == nil {
		return t
	}
	t.admission = reports.admit
	if t.admission != nil && t.admission.reportYielded != nil {
		t.initialYield = func() { close(t.admission.reportYielded) }
	}
	if reports.started != nil {
		t.reportStarted = sync.OnceFunc(func() { close(reports.started) })
	}
	if ready := reports.firstRequest; ready != nil {
		t.requestStarted = func() {
			k.mu.Lock()
			k.parkedReportStarts = slices.DeleteFunc(k.parkedReportStarts, func(ch <-chan struct{}) bool { return ch == ready })
			close(ready)
			k.mu.Unlock()
		}
	}
	return t
}

func (t *turnSchedule) yield(waiting bool) {
	if t.requestStarted != nil {
		t.requestStarted()
		t.requestStarted = nil
	}
	if t.reportStarted != nil && t.owner.turnEvents != nil {
		// The queued report begins its first request before the next completion runs.
		t.reportStarted()
	}
	if waiting && t.admission != nil {
		t.admission.allowChildCompletion()
	}
	if t.initialYield != nil && (waiting || t.admission != nil) {
		t.initialYield()
		t.initialYield = nil
	}
	if t.startBackground != nil {
		ready := make(chan struct{})
		var parentResponse <-chan struct{}
		if !waiting && t.owner.turnEvents != nil && t.k.llm.mock != nil {
			// Ada queues the parent's immediate response before the child can post its completion.
			t.owner.modelResponseDone = make(chan struct{})
			parentResponse = t.owner.modelResponseDone
		}
		t.launch(func() {
			close(ready)
			if parentResponse != nil {
				<-parentResponse
			}
		})
		t.backgroundYielded = ready
	}
}

func (t *turnSchedule) launch(yield func()) {
	start := t.startBackground
	t.startBackground = nil
	start(yield)
}

func (t *turnSchedule) readyReport() {
	s := t.owner
	if s.reportSettled != nil && t.initialYield != nil {
		// The ready response belongs to the caller's current batch.
		t.k.mu.Lock()
		s.promptDriver.readyReports = append(s.promptDriver.readyReports, s.reportSettled)
		t.k.mu.Unlock()
		t.yield(true)
	}
}

func (t *turnSchedule) finish(reports *reportDelivery) {
	t.readyReport()
	if t.startBackground != nil {
		t.launch(nil)
	}
	// An immediate report result still has its turn_end to publish.
	t.yield(t.admission == nil)
	if reports != nil && len(reports.firstStep) != 0 {
		t.k.mu.Lock()
		activity := t.owner.activity
		activity.reports = append(reports.firstStep, activity.reports...)
		t.k.mu.Unlock()
	}
	if t.reportStarted != nil {
		t.reportStarted()
	}
}

func (t *turnSchedule) sendModel(ctx context.Context, models *turnModels, step *modelStep, canonical wire.Request) (wire.Response, error) {
	k, s := t.k, models.scope
	// Each attempt transforms the canonical history independently.
	request := canonical
	var release func(bool)
	var hookOrder modelHookOrder
	if t.initialYield != nil || t.startBackground != nil || t.admission != nil || t.requestStarted != nil {
		var once sync.Once
		release = func(waiting bool) { once.Do(func() { t.yield(waiting) }) }
		hookOrder.invoked = func() { release(true) }
	}
	defer func() {
		if hookOrder.release != nil {
			hookOrder.release()
		}
		if release != nil {
			release(false)
		}
		if t.backgroundYielded != nil {
			<-t.backgroundYielded
			t.backgroundYielded = nil
		}
	}()
	k.beforeModel(ctx, *s, &request, &hookOrder)
	var responseReady, previousResponse <-chan struct{}
	postModelCompletion := func() {
		if activity := hookOrder.activity; activity != nil {
			// Responses can wait for each other without blocking pending JS hooks.
			t.owner.modelResponseDone = make(chan struct{})
			k.mu.Lock()
			previousResponse = activity.modelResponseTail
			activity.modelResponseTail = t.owner.modelResponseDone
			k.mu.Unlock()
		}
		ready := make(chan struct{})
		hookOrder.queue.enqueue(func() { close(ready) })
		responseReady = ready
	}
	modelYield := release
	if hookOrder.release != nil {
		modelYield = func(waiting bool) {
			if !waiting && hookOrder.settled && hookOrder.activity != nil {
				postModelCompletion()
			}
			hookOrder.release()
			if release != nil {
				release(waiting || responseReady != nil)
			}
		}
	}
	step.messageID = newStoredID("m")
	emit := step.emitter(ctx, k, s)
	modelCtx := ctx
	if s.Depth == 0 && !s.reportTurn && s.task != nil {
		var done func()
		modelCtx, done = s.task.modelContext(ctx)
		defer done()
	}
	response, err := k.llm.complete(modelCtx, s.Config, s.Config.Model, s.Session.Agent, request, emit, modelYield, hookOrder.settled)
	if step.first && t.admission != nil && t.admission.childYielded != nil && err == nil {
		// The queued child gets its first step before settling the report's response.
		select {
		case <-t.admission.childYielded:
		case <-ctx.Done():
		}
	}
	if hookOrder.settled {
		// Model completion follows any hook continuations already posted by the JS loop.
		if responseReady == nil {
			postModelCompletion()
		}
		hookOrder.release()
		if !waitForHookContinuation(k.ctx, responseReady) || !waitForHookContinuation(k.ctx, previousResponse) {
			return response, k.ctx.Err()
		}
	}
	if err != nil && k.llm.mock == nil && !s.replay {
		t.owner.releaseModelResponse()
		if step.emitted || modelCtx.Err() != nil {
			return response, err
		}
		current := s.Config.Model
		next := s.Config.subscriptionModel(modelCtx, current, err)
		if models.canSwitch(next, canonical) {
			if models.primary == current {
				models.primary = next
			}
			if s.sessionModel == current {
				s.sessionModel = next
			}
			models.selectModel(next)
			k.lifecycle(ctx, *s, "model_changed", wire.Object{"model": next, "reason": "replacement"})
			// A model-level 404 produced no reply. Reuse the prepared prompt.
			return k.llm.Complete(modelCtx, s.Config, next, s.Session.Agent, request, emit)
		}
	}
	return response, err
}

func (t *turnSchedule) startReport(s Scope, reports *reportDelivery) {
	k := t.k
	k.mu.Lock()
	if reports != nil && reports.started == nil {
		// A client may receive another report while handling turn_start.
		reports.firstStep = s.activity.takeReports(s.task)
	}
	s.activity.report.ready = true
	k.mu.Unlock()
	k.emitTurnStart(s, "", "")
	if t.admission != nil {
		// The report's first model step begins after the start event returns.
		k.mu.Lock()
		s.activity.reportPreparing = t.admission.childMayComplete
		k.mu.Unlock()
	}
	if t.reportStarted != nil && s.turnEvents == nil {
		t.reportStarted()
	}
}

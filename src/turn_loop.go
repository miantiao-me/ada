package ada

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func (k *Kernel) runTurn(ctx context.Context, scope *Scope, p Prompt, reportTurn bool, reports *reportDelivery, initialYield func()) (r Result) {
	s := *scope
	var reportStarted func()
	var reportRequestStarted func()
	var admission *reportAdmission
	if reports != nil {
		if reports.firstRequest != nil {
			ready := reports.firstRequest
			reportRequestStarted = sync.OnceFunc(func() {
				k.mu.Lock()
				k.parkedReportStarts = slices.DeleteFunc(k.parkedReportStarts, func(ch <-chan struct{}) bool { return ch == ready })
				close(ready)
				k.mu.Unlock()
			})
			defer reportRequestStarted()
		}
		admission = reports.admit
		if admission != nil && admission.reportYielded != nil {
			initialYield = func() { close(admission.reportYielded) }
		}
		if reports.started != nil {
			reportStarted = sync.OnceFunc(func() { close(reports.started) })
			defer reportStarted()
		}
		defer func() {
			if len(reports.firstStep) != 0 {
				k.mu.Lock()
				s.activity.reports = append(reports.firstStep, s.activity.reports...)
				k.mu.Unlock()
			}
		}()
	}
	var startBackground backgroundStart
	var backgroundYielded <-chan struct{}
	yield := func(waiting bool) {
		if reportRequestStarted != nil {
			reportRequestStarted()
			reportRequestStarted = nil
		}
		if reportStarted != nil && s.turnEvents != nil {
			// The queued report begins its first request before the next completion runs.
			reportStarted()
		}
		if waiting && admission != nil {
			admission.allowChildCompletion()
		}
		if initialYield != nil && (waiting || admission != nil) {
			initialYield()
			initialYield = nil
		}
		if startBackground != nil {
			ready := make(chan struct{})
			var parentResponse <-chan struct{}
			if !waiting && s.turnEvents != nil && k.llm.mock != nil {
				// Oi queues the parent's immediate response before the child can post its completion.
				scope.modelResponseDone = make(chan struct{})
				parentResponse = scope.modelResponseDone
			}
			startBackground(func() {
				close(ready)
				if parentResponse != nil {
					<-parentResponse
				}
			})
			backgroundYielded = ready
			startBackground = nil
		}
	}
	readyReport := func() {
		if s.reportSettled != nil && initialYield != nil {
			// The ready response belongs to the caller's current batch.
			k.mu.Lock()
			s.promptDriver.readyReports = append(s.promptDriver.readyReports, s.reportSettled)
			k.mu.Unlock()
			yield(true)
		}
	}
	yieldReport := func() {
		if s.reportSettled != nil {
			close(s.reportSettled)
			s.reportSettled, scope.reportSettled = nil, nil
		}
	}
	defer func() {
		readyReport()
		if startBackground != nil {
			startBackground(nil)
		}
		// An immediate report result still has its turn_end to publish.
		yield(admission == nil)
	}()
	cfg := s.Config
	_ = cfg.applyCatalog()
	cfg.Model = cmp.Or(p.Model, cfg.Model)
	if !cfg.usesMockFallback(cfg.Model) {
		cfg.Model = canonicalModelRef(cfg, cfg.Model)
	}
	cfg.PermissionMode = cmp.Or(p.Mode, cfg.PermissionMode)
	cfg.Effort = cmp.Or(p.Effort, cfg.Effort)
	if p.Fast != nil {
		cfg.Fast = *p.Fast
	}
	s.Config = cfg
	r = Result{Type: "result", Model: cfg.Model, Session: s.Session.ID, Stop: "end_turn", BackgroundReport: reportTurn}
	cancelled := func(err error) bool { return ctx.Err() != nil || errors.Is(err, context.Canceled) }
	fail := func(err error) Result {
		if cancelled(err) {
			r.Stop = "cancelled"
			return r
		}
		r.IsError = true
		r.Error = s.redact(err.Error())
		r.Stop = "error"
		if _, ok := errors.AsType[mcpPromptFailure](err); ok {
			r.Steps = 1
			s.Update(Update{Kind: "notice", Text: "MCP prompt failed: " + firstLine(r.Error, 300)})
		} else {
			s.Update(Update{Kind: "error", Text: r.Error, IsError: true})
		}
		return r
	}
	failModel := func(response wire.Response, err error) Result {
		if r.Steps == 1 && response.ID == "" && cancelled(err) {
			r.Steps = 0
		}
		return fail(err)
	}
	if s.turnEvents == nil {
		defer s.finishUsage(&r)
	}
	if reports != nil && reports.pausedBy != nil {
		// Save the ready reports in this batch and leave their model turn for the next pump.
		sortAgentReports(reports.initial)
		err := k.appendAgentReports(ctx, s.Session.ID, reports.initial)
		reports.initial = nil
		if err != nil {
			return fail(err)
		}
		select {
		case <-reports.pausedBy.done:
		case <-ctx.Done():
			return fail(ctx.Err())
		}
		if !k.canAdvancePrompt(ctx, s) {
			return fail(context.Canceled)
		}
		reports.pausedBy = nil
	}
	if !k.canAdvancePrompt(ctx, s) && !(reportTurn && ctx.Err() != nil && k.ctx.Err() == nil) {
		if reports != nil {
			k.mu.Lock()
			k.forgetReportsLocked(reports.initial)
			k.mu.Unlock()
		}
		return fail(context.Canceled)
	}
	if p.promptDriver != nil {
		for _, ready := range p.promptDriver.priorReports {
			if !waitForHookContinuation(ctx, ready) {
				return fail(ctx.Err())
			}
		}
	}
	started := time.Now()
	k.loadPlugins(ctx, &s)
	scope.livePlugins = s.livePlugins
	if s.Emit != nil {
		if err := k.mcpConfig.takeProjectError(k.scopeMCPProject(s)); err != nil {
			s.Update(Update{Kind: "notice", Text: s.redact(fmt.Sprintf("MCP servers of %s not loaded: %s", s.Session.CWD, err)), IsError: true})
		}
	}
	typed := p.Text
	expandPrompt := s.Depth == 0 && !s.replay
	name, args, slash := splitAgentCommand(typed)
	if expandPrompt && slash && name != "compact" {
		if expanded, model, found := expandCommand(typed, s.commands()); found {
			p.Text, p.command = expanded, strings.Trim(typed, " \t\r\n")
			if model, ok := resolveModel(cfg, model); model != "" && ok {
				cfg.Model = model
			}
		}
	}
	if k.llm.mock == nil && !s.replay {
		cfg.Model = cfg.discoverGrokBuildModel(ctx, cfg.Model)
	}
	s.Config, scope.Config, r.Model = cfg, cfg, cfg.Model
	model := modelSettings(cfg, cfg.Model)
	defer k.trackPluginScope(ctx, s)()
	if reportTurn || s.fork != nil {
		k.announcePlugins(ctx, s)
	}
	if reportTurn {
		var err error
		if reports != nil {
			sortAgentReports(reports.initial)
			err = k.appendAgentReports(ctx, s.Session.ID, reports.initial)
		} else {
			delivery := ctx
			if ctx.Err() != nil {
				// Deliver reports and their turn events even when cancellation prevents a model call.
				delivery = k.ctx
			}
			err = k.deliverAgentReports(delivery, s)
		}
		if err != nil {
			return fail(err)
		}
		if err := ctx.Err(); err != nil {
			k.emitTurnStart(s, "", "")
			return fail(err)
		}
	}
	manualCompaction := s.Depth == 0 && name == "compact" && p.command == ""
	var path []Event
	var err error
	if !reportTurn || manualCompaction {
		if !manualCompaction {
			if err := k.recoverReports(ctx, s.Session.ID); err != nil {
				return fail(err)
			}
		}
		path, err = k.Store.Events(s.Session.ID, true)
		if err != nil {
			return fail(err)
		}
		k.restoreTools(s, path)
	}
	var compaction compactionState
	if manualCompaction {
		if p.acceptCommand != nil {
			if err := p.acceptCommand(ctx); err != nil {
				return fail(err)
			}
		}
		k.announcePlugins(ctx, s)
		r.Steps = 1
		k.emitTurnStart(s, "", "")
		messages := history(path)
		if len(messages) == 0 {
			s.Update(Update{Kind: "notice", Text: "nothing to compact yet"})
			return r
		}
		plugins := s.withPluginSnapshot()
		req := wire.Request{System: k.systemPrompt(plugins), Messages: s.addToolMessages(messages), Tools: k.tools(ctx, plugins),
			Effort: cfg.Effort, Fast: cfg.FastMode(), Stream: true, PromptCache: cfg.PromptCache, Session: s.Session.ID, CacheKey: s.turnRootID()}
		estimate := estimateContext(path, req)
		response, err := k.compact(ctx, scope, req, path, compactPlan{focus: args, estimate: estimate, manual: true}, &compaction)
		if err != nil {
			if cancelled(err) {
				return failModel(response, err)
			}
			r.Stop, r.IsError, r.Error = "error", true, s.redact(err.Error())
			s.Update(Update{Kind: "notice", Text: "compaction failed: " + firstLine(r.Error, 300)})
			return r
		}
		r.Stop = "compacted"
		s.Update(Update{Kind: "notice", Text: fmt.Sprintf("compacted (about %d input tokens summarized)", estimate)})
		return r
	}
	if reportTurn {
		k.mu.Lock()
		if reports != nil && reports.started == nil {
			// A client may receive another report while handling turn_start.
			reports.firstStep, s.activity.reports = s.activity.reports, nil
		}
		s.activity.report.ready = true
		k.mu.Unlock()
		k.emitTurnStart(s, "", "")
		if admission != nil {
			// The report's first model step begins after the start event returns.
			k.mu.Lock()
			s.activity.reportPreparing = admission.childMayComplete
			k.mu.Unlock()
		}
		if reportStarted != nil && s.turnEvents == nil {
			reportStarted()
		}
	} else if s.fork != nil {
		k.markSessionStarted(s.Session.ID)
	} else {
		if initialYield != nil && p.Text != "" && s.hasHook("user_prompt") {
			yield(true)
		}
		err := k.appendPrompt(ctx, s, p, typed, expandPrompt)
		if blocked, ok := errors.AsType[promptBlocked](err); ok {
			r.Steps = 1
			r.Stop, r.IsError, r.Error = "blocked", true, s.redact(blocked.Error())
			s.Update(Update{Kind: "notice", Text: "prompt blocked by a user_prompt hook: " + firstLine(r.Error, 300)})
			return r
		}
		if err != nil {
			return fail(err)
		}
	}
	wrapReason := ""
	stopFeedback := 0
	emptyRetries := 0
	output := outputRecovery{effort: cfg.Effort}
	budget := cfg.BudgetUSD
	warnedBudget := false
	maxSteps := max(cfg.MaxSteps, 1)
	limit := maxSteps
	if s.turnDepth() > 0 {
		limit++
	}
	failedCalls := map[string]int{}
	addNote := func(note string) error {
		text := "<harness-note>\n" + note + "\n</harness-note>"
		_, err := k.Store.Append(ctx, s.Session.ID, "context", turnContext{Text: text, Source: "harness"}, 0, 0, false)
		return err
	}
	for step := 0; ; step++ {
		scope.releaseReplyCommit()
		scope.releaseModelResponse()
		if step != 0 {
			yieldReport()
			if admission != nil {
				admission.allowChildCompletion()
			}
		}
		if !k.canAdvancePrompt(ctx, s) {
			return fail(context.Canceled)
		}
		if err = ctx.Err(); err != nil {
			return fail(err)
		}
		for _, task := range k.takeSteering(s.Session.ID) {
			if _, err := k.Store.Append(ctx, s.Session.ID, "steer", wire.Object{"text": task, "from": "parent"}, 0, 0, false); err != nil {
				return fail(err)
			}
		}
		if reports != nil && step == 0 {
			firstStep := reports.firstStep
			reports.firstStep = nil
			sortAgentReports(firstStep)
			err = k.appendAgentReports(ctx, s.Session.ID, firstStep)
		} else {
			err = k.deliverAgentReports(ctx, s)
		}
		if err != nil {
			return fail(err)
		}
		var cost float64
		if budget > 0 {
			cost = s.budgetCost()
			if cost >= budget {
				r.Stop, r.IsError, r.Error = "budget", true, "the cost budget (budget_usd) is used up"
				stepLimit := maxSteps
				if wrapReason != "" {
					stepLimit = limit
				}
				r.Steps = min(step+1, stepLimit)
				s.Update(Update{Kind: "notice", Text: fmt.Sprintf("cost budget reached ($%s of $%s); stopping", FormatDecimal(cost, 2), FormatDecimal(budget, 2))})
				return r
			}
		}
		if step == limit {
			r.Stop = "max_steps"
			return r
		}
		r.Steps = step + 1
		if step == maxSteps {
			if wrapReason != "" {
				r.Stop = wrapReason
				return r
			}
			wrapReason = "max_steps"
			text := "Step budget reached. Do not call any more tools. Write your final report now: what you found, what you changed, and what is unfinished."
			if _, err := k.Store.Append(ctx, s.Session.ID, "steer", wire.Object{"text": text}, 0, 0, false); err != nil {
				return fail(err)
			}
		}
		remaining := maxSteps - step
		warnSteps := remaining == min(max(1, maxSteps/5), 10)
		warnCost := !warnedBudget && budget > 0 && cost >= budget*0.8
		if wrapReason == "" && step > 0 && (warnSteps || warnCost) {
			elapsed := 0
			if !s.replay {
				elapsed = int(time.Since(started).Milliseconds())
			}
			if warnSteps {
				note := fmt.Sprintf("Step %d of %d (%d remaining including this step, %s elapsed). Plan to finish and verify your work before the step limit.", step+1, maxSteps, remaining, shortDuration(elapsed))
				if err := addNote(note); err != nil {
					return fail(err)
				}
			}
			if warnCost {
				warnedBudget = true
				note := fmt.Sprintf("Cost budget: $%s of $%s used (%s elapsed). Wrap up and verify your work before the limit is reached.", FormatDecimal(cost, 2), FormatDecimal(budget, 2), shortDuration(elapsed))
				if err := addNote(note); err != nil {
					return fail(err)
				}
			}
		}
		if reportTurn && step == 0 {
			// The report turn is visible before reconstructing its model context.
			path, err = k.Store.Events(s.Session.ID, true)
			if err != nil {
				return fail(err)
			}
			k.restoreTools(s, path)
		}
		req := wire.Request{Effort: output.effort, Fast: cfg.FastMode(), MaxTokens: cmp.Or(output.maxTokens, cfg.MaxTokens), Stream: true,
			PromptCache: cfg.PromptCache, Session: s.Session.ID, CacheKey: s.turnRootID()}
		refreshPrompt := func() {
			plugins := s.withPluginSnapshot()
			req.System, req.Tools = k.systemPrompt(plugins), k.tools(ctx, plugins)
		}
		loadHistory := func() error {
			events, err := k.Store.headPath(s.Session.ID, path)
			if err != nil {
				return err
			}
			// Live requests and resumed sessions reconcile the same stored branch.
			path = events
			s.state.instructions.restore(path)
			req.Messages = s.addToolMessages(history(path))
			refreshPrompt()
			req.InputEstimate = estimateContext(path, req)
			return nil
		}
		if err := loadHistory(); err != nil {
			return fail(err)
		}
		if req.InputEstimate >= compactLimit(cfg, model) {
			start, _, _ := visibleContext(path)
			if minimalCut(path, start) > start {
				yield(true)
				response, compactErr := k.compact(ctx, scope, req, path, compactPlan{estimate: req.InputEstimate}, &compaction)
				if compactErr == nil {
					if err := loadHistory(); err != nil {
						return fail(err)
					}
				} else if cancelled(compactErr) {
					return failModel(response, compactErr)
				} else {
					s.Update(Update{Kind: "notice", Text: "compaction failed: " + firstLine(s.redact(compactErr.Error()), 300)})
					refreshPrompt()
				}
			}
		}
		var messageID string
		emit := func(kind, text string) {
			if !k.canAdvancePrompt(ctx, s) {
				return
			}
			u := Update{Kind: kind, Text: s.redact(text)}
			if kind == "text" || kind == "thinking" {
				u.MessageID = messageID
			}
			s.Update(u)
		}
		sendModel := func() (wire.Response, error) {
			// Each attempt transforms the canonical history independently.
			request := req
			var release func(bool)
			var hookOrder modelHookOrder
			if initialYield != nil || startBackground != nil || admission != nil || reportRequestStarted != nil {
				var once sync.Once
				release = func(waiting bool) { once.Do(func() { yield(waiting) }) }
				hookOrder.invoked = func() { release(true) }
			}
			defer func() {
				if hookOrder.release != nil {
					hookOrder.release()
				}
				if release != nil {
					release(false)
				}
				if backgroundYielded != nil {
					<-backgroundYielded
					backgroundYielded = nil
				}
			}()
			k.beforeModel(ctx, s, &request, &hookOrder)
			var responseReady, previousResponse <-chan struct{}
			postModelCompletion := func() {
				if activity := hookOrder.activity; activity != nil {
					// Responses can wait for each other without blocking pending JS hooks.
					scope.modelResponseDone = make(chan struct{})
					k.mu.Lock()
					previousResponse = activity.modelResponseTail
					activity.modelResponseTail = scope.modelResponseDone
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
			messageID = newStoredID("m")
			response, err := k.llm.complete(ctx, cfg, cfg.Model, s.Session.Agent, request, emit, modelYield, hookOrder.settled)
			if step == 0 && admission != nil && admission.childYielded != nil && err == nil {
				// The queued child gets its first step before settling the report's response.
				select {
				case <-admission.childYielded:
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
				scope.releaseModelResponse()
				if next := cfg.recoverGrokBuildModel(ctx, cfg.Model, err); next != cfg.Model {
					cfg.Model = next
					s.Config.Model, scope.Config.Model, r.Model = next, next, next
					model = modelSettings(cfg, next)
					// A model-level 404 produced no reply. Reuse the prepared prompt.
					return k.llm.Complete(ctx, cfg, next, s.Session.Agent, request, emit)
				}
			}
			return response, err
		}
		res, err := sendModel()
		readyReport()
		if !k.canAdvancePrompt(ctx, s) {
			return fail(context.Canceled)
		}
		for overflow(err) {
			state := recoveryState{attempts: compaction.overflows, cancelled: ctx.Err() != nil}
			if state.next(contextExceeded) != compactRequest {
				break
			}
			yieldReport()
			scope.releaseModelResponse()
			compaction.overflows++
			compaction.rejectedTokens = tokensOf(res.RequestBytes)
			s.Update(Update{Kind: "notice", Text: fmt.Sprintf("the request did not fit the model's context window (%s); compacting and retrying", firstLine(s.redact(err.Error()), 200))})
			response, compactErr := k.compact(ctx, scope, req, path, compactPlan{estimate: req.InputEstimate, condense: true}, &compaction)
			if compactErr != nil {
				if cancelled(compactErr) {
					return failModel(response, compactErr)
				}
				s.Update(Update{Kind: "notice", Text: "compaction failed: " + firstLine(s.redact(compactErr.Error()), 300)})
				refreshPrompt()
			} else if err := loadHistory(); err != nil {
				return fail(err)
			}
			res, err = sendModel()
			if !k.canAdvancePrompt(ctx, s) {
				return fail(context.Canceled)
			}
		}
		if err != nil {
			if initialYield != nil && k.llm.mock != nil {
				// An immediate model error settles in the same order as a reply.
				yield(true)
			}
			if overflow(err) {
				err = fmt.Errorf("%w (the conversation still does not fit after compacting: rewind, or start a new session)", err)
			}
			return failModel(res, err)
		}
		scope.holdReplyCommit()
		s.addResponseUsage(res)
		r.Stop = res.Stop
		full, calls, err := k.recordAssistant(ctx, s, res, messageID)
		if text := strings.TrimSpace(full); text != "" {
			r.Text = text
		}
		if err != nil {
			return fail(err)
		}
		if res.Stop == "refusal" {
			s.Update(Update{Kind: "notice", Text: "the model declined this request (stop_reason: refusal)"})
			return r
		}
		if res.Stop == "pause_turn" {
			continue
		}
		hasText := strings.Trim(full, " \t\r\n") != ""
		cutOff := res.Stop == "max_tokens"
		if cutOff || wrapReason != "" {
			var continuationNote string
			if cutOff {
				continuationNote = output.continueAfterCutoff(s, model, req.MaxTokens, len(calls) > 0, hasText)
			}
			if err := k.recordSkippedCalls(ctx, s, calls, res.InvalidInputs, cutOff, wrapReason); err != nil {
				return fail(err)
			}
			state := recoveryState{attempts: output.clipped, cancelled: ctx.Err() != nil}
			retry := wrapReason == "" && (len(calls) > 0 || step+1 < maxSteps) && state.next(outputClipped) == continueOutput
			if cutOff && (retry || len(calls) > 0) {
				if err := addNote(continuationNote); err != nil {
					return fail(err)
				}
			}
			if len(calls) > 0 && ctx.Err() != nil {
				return fail(ctx.Err())
			}
			if wrapReason != "" {
				r.Stop = wrapReason
			}
			if !retry {
				return r
			}
			continue
		}
		output.clipped = 0
		if len(calls) == 0 {
			if r.Stop != "end_turn" || step+1 >= maxSteps {
				return r
			}
			state := recoveryState{attempts: emptyRetries, cancelled: ctx.Err() != nil}
			if !hasText && state.next(emptyReply) == nudgeEmpty {
				emptyRetries++
				s.Update(Update{Kind: "notice", Text: "the model returned an empty response; asking it to continue"})
				if err := addNote("Your last response was empty. Continue with the task, or give your final answer."); err != nil {
					return fail(err)
				}
				continue
			}
			if stopFeedback < 8 && s.hasHook("stop") {
				scope.releaseReplyCommit()
				yieldReport()
				scope.releaseModelResponse()
				yield(true)
				stop := k.runHooks(ctx, s, "stop", wire.Object{
					"agent": s.Session.Agent, "stop_reason": r.Stop,
					"last_message": full, "stop_hook_active": stopFeedback > 0,
				})
				if ctx.Err() != nil {
					return fail(ctx.Err())
				}
				if feedback := wire.Str(stop["continue"]); feedback != "" {
					stopFeedback++
					s.Update(Update{Kind: "notice", Text: "a stop hook asked the agent to continue"})
					msg := s.redact("<stop-hook-feedback>\n" + feedback + "\n</stop-hook-feedback>\nAddress this, then finish.")
					if _, err := k.Store.Append(ctx, s.Session.ID, "context", turnContext{Text: msg, Source: "stop"}, 0, 0, true); err != nil {
						return fail(err)
					}
					continue
				}
			}
			return r
		}
		toolScope := s
		toolScope.toolMessageID = messageID
		scope.releaseReplyCommit()
		yieldReport()
		scope.releaseModelResponse()
		if admission != nil {
			admission.allowChildCompletion()
		}
		repeated, start, err := k.executeCalls(ctx, toolScope, calls, res.InvalidInputs, failedCalls, initialYield)
		initialYield = nil
		startBackground = start
		if err != nil {
			return fail(err)
		}
		if repeated >= 4 {
			s.Update(Update{Kind: "notice", Text: fmt.Sprintf("the same tool call failed %d times this turn; stopping", repeated)})
			if s.turnDepth() == 0 {
				r.Stop, r.IsError, r.Error = "stuck", true, "the same tool call kept failing unchanged"
				return r
			}
			wrapReason = "stuck"
			if err := addNote("You are repeating a tool call that keeps failing. Do not call any more tools. Write your final report now: what you found, what you changed, what failed (with the error), and what is unfinished."); err != nil {
				return fail(err)
			}
		}
	}
}

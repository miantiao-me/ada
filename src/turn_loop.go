package ada

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/miantiao-me/ada/kernel"
	"github.com/miantiao-me/ada/src/wire"
)

func (k *Kernel) runTurn(ctx context.Context, scope *Scope, p Prompt, reports *reportDelivery, initialYield func()) (r Result) {
	s := *scope
	reportTurn := s.reportTurn
	schedule := k.newTurnSchedule(scope, reports, initialYield)
	defer schedule.finish(reports)
	admission := schedule.admission
	yieldReport := func() {
		if s.reportSettled != nil {
			close(s.reportSettled)
			s.reportSettled, scope.reportSettled = nil, nil
		}
	}
	cfg := s.Config
	_ = cfg.applyCatalog()
	cfg.Model = cmp.Or(p.Model, cfg.Model)
	if !cfg.usesMockFallback(cfg.Model) {
		cfg.Model = canonicalModelRef(cfg, cfg.Model)
	}
	cfg.PermissionMode = cmp.Or(p.Mode, cfg.PermissionMode)
	cfg.Effort = cmp.Or(p.Effort, cfg.Effort)
	if p.Fast != nil {
		cfg.Fast = p.Fast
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
	task := TaskOptions{}
	if s.Depth == 0 && !reportTurn {
		p.Task = p.Task.WithDefaults(cfg.Task)
		if !s.replay {
			if err := k.resumeWait(s, &p); err != nil {
				return fail(err)
			}
		}
		if p.Recover {
			if err := k.prepareRecovery(&s, &p); err != nil {
				return fail(err)
			}
		}
		task = p.Task
	}
	schema, schemaErr := task.validate()
	if schema != nil {
		defer func() {
			if r.IsError || r.Stop == "cancelled" || r.Stop == "waiting" {
				r.Text = ""
				return
			}
			if r.Stop != "end_turn" || r.Text == "" {
				r.Text = ""
				if r.Stop == "max_steps" {
					r.IsError, r.Error = true, "step budget exhausted before a valid structured answer"
				} else {
					r = fail(errors.New("task ended without a valid structured answer"))
				}
			}
		}()
	}
	if schemaErr != nil {
		return fail(fmt.Errorf("task: %w", schemaErr))
	}
	s.initTaskBudget(task, p.claim)
	if s.task != nil && !s.task.deadline.IsZero() {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, s.task.deadline)
		defer stop()
		defer func() {
			if ctx.Err() == context.DeadlineExceeded {
				r.Stop = "budget"
				r.IsError = true
				r.Error = "task timeout"
			}
		}()
	}
	started := time.Now()
	k.loadPlugins(ctx, &s)
	scope.livePlugins = s.livePlugins
	if s.host != nil {
		for name := range s.host.defs {
			if k.plugin(s, name) != nil {
				return fail(fmt.Errorf("host tool conflicts with plugin: %s", name))
			}
		}
	}
	if task.Profile != "" {
		s.sessionModel = cfg.Model
	}
	if err := s.applyProfile(task.Profile); err != nil {
		return fail(err)
	}
	cfg = s.Config
	cfg.MaxSteps = tighter(cfg.MaxSteps, task.MaxSteps)
	cfg.BudgetUSD = tighter(cfg.BudgetUSD, task.BudgetUSD)
	if p.claim != nil {
		if err := p.claim.policy.restrict(&s, &cfg); err != nil {
			return fail(err)
		}
		if steps := p.claim.budget.Steps; steps > 0 && steps >= cfg.MaxSteps {
			return fail(errors.New("step budget exhausted"))
		}
	}
	if p.Recover {
		p.Text = "Continue the interrupted task from its saved progress. Check completed results and do not repeat completed actions."
	}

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
	s.Config, scope.Config, r.Model = cfg, cfg, cfg.Model
	initialModel := modelSettings(cfg, cfg.Model)
	s.modelContext = initialModel.Context
	if p.claim == nil {
		k.lifecycle(ctx, s, "turn_start", wire.Object{"model": cfg.Model, "depth": s.Depth})
	}
	defer func() {
		k.lifecycle(ctx, s, "turn_end", wire.Object{"model": r.Model, "stop": r.Stop, "error": r.IsError, "steps": r.Steps})
	}()
	if s.Depth > 0 {
		k.lifecycle(ctx, s, "agent_start", wire.Object{"parent": s.Session.ParentSession})
		defer func() {
			k.lifecycle(ctx, s, "agent_end", wire.Object{"parent": s.Session.ParentSession, "stop": r.Stop})
		}()
	}
	if s.Depth == 0 && !reportTurn && s.activity != nil {
		k.saveReportScope(s)
	}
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
	path, err := k.restoreTurnHistory(ctx, s, &p, manualCompaction)
	if err != nil {
		return fail(err)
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
		searchHistory := s.canSearchHistory(initialModel)
		messages := buildHistory(path, searchHistory, initialModel.Context)
		if len(messages) == 0 {
			s.Update(Update{Kind: "notice", Text: "nothing to compact yet"})
			return r
		}
		plugins := s.withPluginSnapshot()
		req := wire.Request{System: k.basePrompt(plugins), Messages: s.addToolMessages(messages), Tools: k.tools(ctx, plugins),
			Effort: cfg.Effort, Fast: cfg.FastMode(), Stream: true, PromptCache: cfg.PromptCache, Session: s.Session.ID, CacheKey: s.turnRootID()}
		estimate := estimateContext(path, req, searchHistory, initialModel.Context)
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
		r.Text = k.LastReport(s.Session.ID)
		s.Update(Update{Kind: "notice", Text: fmt.Sprintf("compacted (about %d input tokens summarized)", estimate)})
		return r
	}
	if reportTurn {
		schedule.startReport(s, reports)
	} else if s.fork != nil {
		k.markSessionStarted(s.Session.ID)
	} else {
		if schedule.initialYield != nil && p.Text != "" && s.hasHook("user_prompt") {
			schedule.yield(true)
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
	if p.claim != nil {
		k.lifecycle(ctx, s, "turn_start", wire.Object{"model": cfg.Model, "depth": s.Depth})
		k.lifecycle(ctx, s, "task_resume", wire.Object{"waiting": p.claim.waiting})
		if !p.claim.waiting {
			s.task.restore(p.claim.notes)
			if len(p.claim.replay) > 0 {
				replay := s
				replay.toolMessageID = newStoredID("m")
				// The saved recovery prompt is the claim. A second crash still points at its pending calls.
				if _, _, err := k.executeCalls(ctx, replay, p.claim.replay, nil, map[string]int{}, nil); err != nil {
					return fail(err)
				}
			}
		}
	}
	stopFeedback := 0
	emptyRetries := 0
	output := outputRecovery{effort: cfg.Effort}
	var fragments strings.Builder
	budget := newTurnBudget(s, p.claim, started)
	models := newTurnModels(&s, scope, &r, path)
	failedCalls := map[string]int{}
	var replyID string
	var invalidInputs map[string]string
	finish := kernel.Step[wire.Block]{Next: kernel.Finish}
	again := kernel.Step[wire.Block]{Next: kernel.Generate}
	generate := func(ctx context.Context, step int) (kernel.Step[wire.Block], error) {
		scope.releaseReplyCommit()
		scope.releaseModelResponse()
		if step != 0 {
			yieldReport()
			if admission != nil {
				admission.allowChildCompletion()
			}
		}
		if !k.canAdvancePrompt(ctx, s) {
			return finish, context.Canceled
		}
		if err = ctx.Err(); err != nil {
			return finish, err
		}
		if step+1 >= budget.maxSteps && s.Depth == 0 && !reportTurn {
			// Close admission before consuming the input for the last available request.
			s.task.seal()
		}
		if changed, err := k.applySteering(ctx, s, false); err != nil {
			return finish, err
		} else if changed {
			fragments.Reset()
		}
		if s.task.exhausted() {
			r.IsError = true
			r.Stop = "budget"
			r.Error = "task budget exhausted"
			return finish, nil
		}
		for _, task := range k.takeSteering(s.Session.ID) {
			if _, err := k.Store.Append(ctx, s.Session.ID, "steer", wire.Object{"text": task, "from": "parent"}, 0, 0, false); err != nil {
				return finish, err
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
			return finish, err
		}
		if proceed, err := budget.beginStep(ctx, k, s, &r, step); err != nil || !proceed {
			return finish, err
		}
		if reportTurn && step == 0 {
			// The report turn is visible before reconstructing its model context.
			path, err = k.Store.Events(s.Session.ID, true)
			if err != nil {
				return finish, err
			}
			k.restoreTools(s, path)
		}
		req := wire.Request{Effort: output.effort, Fast: cfg.FastMode(), MaxTokens: cmp.Or(output.maxTokens, cfg.MaxTokens), Stream: true,
			PromptCache: cfg.PromptCache, Session: s.Session.ID, CacheKey: s.turnRootID()}
		refreshPrompt := func() {
			plugins := s.withPluginSnapshot()
			req.System = k.systemPrompt(plugins)
			req.Tools = nil
			if !models.spec.NoTools {
				req.Tools = k.tools(ctx, plugins)
			}
		}
		var prepared ModelSpec
		prepareRequest := func() {
			prepared = models.spec
			searchHistory := s.canSearchHistory(prepared)
			req.Messages = s.addToolMessages(buildHistory(path, searchHistory, prepared.Context))
			refreshPrompt()
			req.InputEstimate = estimateContext(path, req, searchHistory, prepared.Context)
		}
		refreshForModel := func() {
			if prepared.Context != models.spec.Context || prepared.NoTools != models.spec.NoTools {
				prepareRequest()
			}
		}
		loadHistory := func(compacted bool) error {
			events, err := k.Store.headPath(s.Session.ID, path)
			if err != nil {
				return err
			}
			// Live requests and resumed sessions reconcile the same stored branch.
			path = events
			if compacted {
				k.restoreTools(s, path)
			}
			s.state.instructions.restore(path)
			prepareRequest()
			models.selectVision(ctx, k, req.Messages)
			if err := models.route(ctx, k, req); err != nil {
				return err
			}
			refreshForModel()
			return nil
		}
		compact := func(condense bool) (bool, error) {
			plan := compactPlan{estimate: req.InputEstimate, condense: condense}
			summary := req
			if schema != nil {
				summary.System = k.basePrompt(s)
			}
			response, err := k.compact(ctx, scope, summary, path, plan, &compaction)
			if err == nil {
				return true, loadHistory(true)
			}
			if cancelled(err) {
				r = failModel(response, err)
				return false, nil
			}
			s.Update(Update{Kind: "notice", Text: "compaction failed: " + firstLine(s.redact(err.Error()), 300)})
			refreshPrompt()
			return true, nil
		}
		if err := loadHistory(false); err != nil {
			return finish, err
		}
		if req.InputEstimate >= compactLimit(s.Config, models.spec) {
			start, _, _ := visibleContext(path)
			if minimalCut(path, start) > start {
				schedule.yield(true)
				if proceed, err := compact(false); !proceed || err != nil {
					return finish, err
				}
			}
		}
		attempt := modelStep{first: step == 0, structured: schema != nil}
		res, err := schedule.sendModel(ctx, &models, &attempt, req)
		for len(models.fallbacks) > 0 && !attempt.emitted && !s.replay && ctx.Err() == nil && transientFailure(err) && !overflow(err) && models.fallback(ctx, k, req) {
			refreshForModel()
			res, err = schedule.sendModel(ctx, &models, &attempt, req)
		}
		schedule.readyReport()
		if !k.canAdvancePrompt(ctx, s) {
			return finish, context.Canceled
		}
		if err != nil && ctx.Err() == nil && s.task.hasInput() && errors.Is(err, context.Canceled) {
			s.Update(Update{Kind: "notice", Text: "Interrupted by new input"})
			return again, nil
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
			if proceed, err := compact(true); !proceed || err != nil {
				return finish, err
			}
			res, err = schedule.sendModel(ctx, &models, &attempt, req)
			if !k.canAdvancePrompt(ctx, s) {
				return finish, context.Canceled
			}
		}
		if err != nil {
			if schedule.initialYield != nil && k.llm.mock != nil {
				// An immediate model error settles in the same order as a reply.
				schedule.yield(true)
			}
			if overflow(err) {
				err = fmt.Errorf("%w (the conversation still does not fit after compacting: rewind, or start a new session)", err)
			}
			r = failModel(res, err)
			return finish, nil
		}
		scope.holdReplyCommit()
		full, calls, err := k.recordAssistant(ctx, s, res, attempt, &r)
		if err != nil {
			return finish, err
		}
		if len(calls) > 0 && s.task.exhausted() {
			if err := k.recordSkippedCalls(ctx, s, calls, res.InvalidInputs, skipBudget); err != nil {
				return finish, err
			}
			r.Stop, r.IsError, r.Error = "budget", true, "task budget exhausted"
			return finish, nil
		}
		if len(calls) > 0 && s.Depth == 0 && !reportTurn && s.task.hasInput() {
			if err := k.recordSkippedCalls(ctx, s, calls, res.InvalidInputs, skipSteering); err != nil {
				return finish, err
			}
			return again, nil
		}
		if res.Stop == "refusal" {
			s.Update(Update{Kind: "notice", Text: "the model declined this request (stop_reason: refusal)"})
			return finish, nil
		}
		if res.Stop == "pause_turn" {
			return again, nil
		}
		hasText := strings.Trim(full, " \t\r\n") != ""
		cutOff := res.Stop == "max_tokens"
		if schema != nil {
			if len(calls) != 0 {
				fragments.Reset()
			} else if cutOff {
				fragments.WriteString(full)
			} else if fragments.Len() > 0 {
				fragments.WriteString(full)
				full = fragments.String()
				fragments.Reset()
			}
		}
		if cutOff || budget.finalReason != "" {
			reason := budget.finalReason
			var continuationNote string
			if cutOff {
				reason = skipOutputLimit
				continuationNote = output.continueAfterCutoff(s, models.spec, req.MaxTokens, len(calls) > 0, hasText)
			}
			if err := k.recordSkippedCalls(ctx, s, calls, res.InvalidInputs, reason); err != nil {
				return finish, err
			}
			state := recoveryState{attempts: output.clipped, cancelled: ctx.Err() != nil}
			retry := budget.finalReason == "" && (len(calls) > 0 || step+1 < budget.maxSteps) && state.next(outputClipped) == continueOutput
			if cutOff && (retry || len(calls) > 0) {
				if err := k.addTurnNote(ctx, s.Session.ID, continuationNote); err != nil {
					return finish, err
				}
			}
			if len(calls) > 0 && ctx.Err() != nil {
				return finish, ctx.Err()
			}
			if budget.finalReason != "" {
				r.Stop = string(budget.finalReason)
			}
			if !retry {
				return finish, nil
			}
			return again, nil
		}
		output.clipped = 0
		if len(calls) == 0 {
			if r.Stop != "end_turn" || step+1 >= budget.maxSteps && schema == nil {
				return finish, nil
			}
			state := recoveryState{attempts: emptyRetries, cancelled: ctx.Err() != nil}
			if !hasText && state.next(emptyReply) == nudgeEmpty {
				emptyRetries++
				s.Update(Update{Kind: "notice", Text: "the model returned an empty response; asking it to continue"})
				if err := k.addTurnNote(ctx, s.Session.ID, "Your last response was empty. Continue with the task, or give your final answer."); err != nil {
					return finish, err
				}
				return again, nil
			}
			if s.task.hasInput() && s.hasHook("user_prompt") {
				scope.releaseReplyCommit()
				scope.releaseModelResponse()
			}
			if more, err := k.applySteering(ctx, s, false); err != nil {
				return finish, err
			} else if more {
				return again, nil
			}
			if stopFeedback < 8 && s.hasHook("stop") {
				scope.releaseReplyCommit()
				yieldReport()
				scope.releaseModelResponse()
				schedule.yield(true)
				stop := k.runHooks(ctx, s, "stop", wire.Object{
					"agent": s.Session.Agent, "stop_reason": r.Stop,
					"last_message": full, "stop_hook_active": stopFeedback > 0,
				})
				if ctx.Err() != nil {
					return finish, ctx.Err()
				}
				if feedback := wire.Str(stop["continue"]); feedback != "" {
					stopFeedback++
					s.Update(Update{Kind: "notice", Text: "a stop hook asked the agent to continue"})
					msg := s.redact("<stop-hook-feedback>\n" + feedback + "\n</stop-hook-feedback>\nAddress this, then finish.")
					if _, err := k.Store.Append(ctx, s.Session.ID, "context", turnContext{Text: msg, Source: "stop"}, 0, 0, true); err != nil {
						return finish, err
					}
					return again, nil
				}
			}
			if more, err := k.applySteering(ctx, s, true); err != nil {
				return finish, err
			} else if more {
				return again, nil
			}
			if schema != nil {
				if err := checkOutput(schema, full); err != nil {
					r.Text = ""
					return finish, fmt.Errorf("output schema: %w", err)
				}
				r.Text = full
				s.Update(Update{Kind: "text", Text: full, MessageID: attempt.messageID})
			}
			return finish, nil
		}
		replyID, invalidInputs = attempt.messageID, res.InvalidInputs
		return kernel.Step[wire.Block]{Next: kernel.Execute, Calls: calls}, nil
	}
	execute := func(ctx context.Context, calls []wire.Block) (kernel.Action, error) {
		toolScope := s
		toolScope.toolMessageID = replyID
		toolScope.modelContext = models.spec.Context
		scope.releaseReplyCommit()
		yieldReport()
		scope.releaseModelResponse()
		if admission != nil {
			admission.allowChildCompletion()
		}
		repeated, start, err := k.executeCalls(ctx, toolScope, calls, invalidInputs, failedCalls, schedule.initialYield)
		schedule.initialYield = nil
		schedule.startBackground = start
		if err != nil {
			return kernel.Finish, err
		}
		if parked, err := k.park(ctx, s, &r); err != nil || parked {
			return kernel.Finish, err
		}
		if repeated >= 4 {
			s.Update(Update{Kind: "notice", Text: fmt.Sprintf("the same tool call failed %d times this turn; stopping", repeated)})
			if s.turnDepth() == 0 {
				r.Stop, r.IsError, r.Error = "stuck", true, "the same tool call kept failing unchanged"
				return kernel.Finish, nil
			}
			budget.finalReason = skipStuck
			if err := k.addTurnNote(ctx, s.Session.ID, "You are repeating a tool call that keeps failing. Do not call any more tools. Write your final report now: what you found, what you changed, what failed (with the error), and what is unfinished."); err != nil {
				return kernel.Finish, err
			}
		}
		return kernel.Generate, nil
	}
	turn := kernel.Turn[wire.Block]{Generate: generate, Execute: execute,
		CancelPending: func(ctx context.Context, calls []wire.Block) error {
			return k.recordSkippedCalls(ctx, s, calls, invalidInputs, skipCancelled)
		},
	}
	if err := turn.Run(ctx); err != nil {
		return fail(err)
	}
	return r
}

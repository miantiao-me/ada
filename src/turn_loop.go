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
				// Ada queues the parent's immediate response before the child can post its completion.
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
	task := TaskOptions{}
	if s.Depth == 0 && !reportTurn {
		p.Task = p.Task.WithDefaults(cfg.Task)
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
			if r.IsError || r.Stop == "cancelled" {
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
	if s.Depth == 0 && !reportTurn && s.task != nil {
		s.task.options = task
		if task.BudgetUSD > 0 {
			s.task.options.BudgetUSD = tighter(task.BudgetUSD, cfg.BudgetUSD)
		}
		if task.TimeoutMS > 0 {
			s.task.deadline = time.Now().Add(time.Duration(task.TimeoutMS) * time.Millisecond)
		}
	}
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
	if k.llm.mock == nil && !s.replay {
		cfg.Model = cfg.discoverGrokBuildModel(ctx, cfg.Model)
	}
	s.Config, scope.Config, r.Model = cfg, cfg, cfg.Model
	if s.Depth == 0 && !reportTurn && s.activity != nil {
		// Reports start with fresh turn state, but retain the originating task's restrictions.
		mode := s.permissionMode()
		k.mu.Lock()
		saved := s.activity.scope
		saved.Config = cfg
		saved.permissionCeiling = mode
		saved.AllowedTools, saved.denyAgentSpawn = s.AllowedTools, s.denyAgentSpawn
		saved.Instructions, saved.profileName, saved.sessionModel = s.Instructions, s.profileName, s.sessionModel
		s.task.reportScope = &saved
		k.mu.Unlock()
	}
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
		if p.Recover {
			// Saved child reports may have advanced the head. Never adopt a new user turn.
			newer, err := k.recoveryPoint(s.Session.ID, path)
			if err != nil {
				return fail(err)
			}
			if newer.anchor != p.claim.anchor {
				return fail(errors.New("task changed during recovery"))
			}
			p.claim = newer
		}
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
		r.Text = k.LastReport(s.Session.ID)
		s.Update(Update{Kind: "notice", Text: fmt.Sprintf("compacted (about %d input tokens summarized)", estimate)})
		return r
	}
	if reportTurn {
		k.mu.Lock()
		if reports != nil && reports.started == nil {
			// A client may receive another report while handling turn_start.
			reports.firstStep = s.activity.takeReports(s.task)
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
	var fragments strings.Builder
	budget := cfg.BudgetUSD
	warnedBudget := false
	primaryModel := cfg.Model
	fallbacks := cfg.Routes.Fallback
	var tried map[string]bool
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
		if step+1 >= maxSteps && s.Depth == 0 && !reportTurn {
			// Close admission before consuming the input for the last available request.
			s.task.seal()
		}
		if changed, err := k.applySteering(ctx, s, false); err != nil {
			return fail(err)
		} else if changed {
			fragments.Reset()
		}
		if s.task.exhausted() {
			r.IsError = true
			r.Stop = "budget"
			r.Error = "task budget exhausted"
			return r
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
		if step == limit || !s.task.reserveStep() {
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
			if schema != nil {
				req.System += "\nReturn only a JSON document matching this schema as your final answer (no Markdown): " + string(task.Schema)
			}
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
			if cfg.Routes.Vision != "" && tried == nil {
				next := primaryModel
				if hasImages(req.Messages) {
					next = cfg.Routes.Vision
				}
				if cfg.Model != next {
					s.sessionModel = cmp.Or(s.sessionModel, primaryModel)
					cfg.Model, s.Config.Model, scope.Config.Model, r.Model = next, next, next, next
					model = modelSettings(cfg, next)
				}
			}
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
		emitted := false
		emit := func(kind, text string) {
			if (kind == "text" || kind == "thinking") && text != "" {
				emitted = true
			}
			if schema != nil && kind == "text" {
				return
			}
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
					if primaryModel == cfg.Model {
						primaryModel = next
					}
					if s.sessionModel == cfg.Model {
						s.sessionModel = next
					}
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
		for len(fallbacks) > 0 && !emitted && !s.replay && ctx.Err() == nil && transientFailure(err) && !overflow(err) {
			if tried == nil {
				tried = map[string]bool{cfg.Model: true}
			}
			next := canonicalModelRef(cfg, strings.TrimSpace(fallbacks[0]))
			fallbacks = fallbacks[1:]
			if tried[next] {
				continue
			}
			tried[next] = true
			s.sessionModel = cmp.Or(s.sessionModel, primaryModel)
			cfg.Model = next
			s.Config.Model, scope.Config.Model, r.Model = next, next, next
			model = modelSettings(cfg, next)
			s.Update(Update{Kind: "notice", Text: "Switching to fallback model " + next})
			res, err = sendModel()
		}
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
			if schema == nil && len(res.Content) > 1 {
				var parts []string
				for _, b := range res.Content {
					if b.Type == "text" {
						parts = append(parts, b.Text)
					}
				}
				r.Text = strings.TrimSpace(strings.Join(parts, "\n"))
			}
		}
		if err != nil {
			return fail(err)
		}
		if len(calls) > 0 && s.task.exhausted() {
			if err := k.recordSkippedCalls(ctx, s, calls, res.InvalidInputs, false, "budget"); err != nil {
				return fail(err)
			}
			r.Stop, r.IsError, r.Error = "budget", true, "task budget exhausted"
			return r
		}
		if len(calls) > 0 && s.Depth == 0 && !reportTurn && s.task.hasInput() {
			if err := k.recordSkippedCalls(ctx, s, calls, res.InvalidInputs, false, "steer"); err != nil {
				return fail(err)
			}
			continue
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
			if r.Stop != "end_turn" || step+1 >= maxSteps && schema == nil {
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
			if s.task.hasInput() && s.hasHook("user_prompt") {
				scope.releaseReplyCommit()
				scope.releaseModelResponse()
			}
			if more, err := k.applySteering(ctx, s, false); err != nil {
				return fail(err)
			} else if more {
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
			if more, err := k.applySteering(ctx, s, true); err != nil {
				return fail(err)
			} else if more {
				continue
			}
			if schema != nil {
				if err := checkOutput(schema, full); err != nil {
					r.Text = ""
					return fail(fmt.Errorf("output schema: %w", err))
				}
				r.Text = full
				s.Update(Update{Kind: "text", Text: full, MessageID: messageID})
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

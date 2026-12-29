package ada

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func (k *Kernel) profileToolNames(s Scope, allowed []string) []string {
	if len(allowed) == 0 {
		return nil
	}
	servers := k.scopeMCPServers(s)
	var names []string
	for _, name := range allowed {
		if strings.Contains(name, "*") || !s.toolAllowed(name) {
			continue
		}
		if k.plugin(s, name) != nil {
			names = append(names, name)
			continue
		}
		if server, tool, ok := splitMCPName(name); ok && tool != "" && slices.ContainsFunc(servers, func(m mcpServer) bool {
			return m.name == server
		}) {
			names = append(names, name)
		}
	}
	return names
}

func forkResults(assistant Event, callID, header, task, extra string) []Event {
	result := func(id, name, content string) Event {
		return Event{Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
			"tool_use_id": id, "name": name, "content": content, "is_error": false,
		}))}
	}
	events := make([]Event, 1)
	for _, block := range wire.Arr(wire.ParseExact(assistant.Payload)["content"]) {
		call := wire.Obj(block)
		if call["type"] != "tool_use" {
			continue
		}
		id := wire.Str(call["id"])
		if id != callID {
			events = append(events, result(id, wire.Str(call["name"]), "(handled by the parent agent; not visible to you)"))
		} else if len(task) > 512 && wire.Str(wire.Obj(call["input"])["task"]) == task {
			task = "Use the task field of this agent call above."
		}
	}
	events[0] = result(callID, "agent", header+" Your task:\n\n"+task+extra)
	return events
}

func (k *Kernel) agent(ctx context.Context, s Scope, b wire.Block) ToolResult {
	input := b.Input
	task := strings.Trim(wire.Str(input["task"]), " \t\r\n")
	var child Session
	if id := wire.Str(input["to"]); id != "" {
		stop := input["stop"] == true
		if result, found := k.updateLiveAgent(s.Session.ID, id, task, stop); found {
			return result
		}
		if stop {
			return ToolResult{Content: "Agent " + id + " is not running.", source: "agent:"}
		}
		if task == "" {
			return failure(errors.New("task is required"))
		}
		var err error
		child, err = k.Store.Session(id)
		if err != nil {
			return failure(errors.New("no such agent"))
		}
		if child.ParentSession != s.Session.ID {
			return failure(errors.New("that agent was not started by this session"))
		}
	}
	resuming := child.ID != ""
	if !resuming && s.Config.Subagents == false {
		return failure(errors.New("sub-agents are turned off (config: subagents)"))
	}
	if s.activity == nil {
		return failure(errors.New("starting an agent requires an active session"))
	}
	if !resuming && s.Depth >= s.Config.SubagentDepth {
		return failure(errors.New("this agent may not start sub-agents (subagent_max_depth reached)"))
	}
	if !resuming && s.denyAgentSpawn {
		return failure(errors.New("this agent's profile does not allow starting sub-agents"))
	}
	if task == "" {
		return failure(errors.New("task is required"))
	}
	profile := child.Agent
	if !resuming {
		profile = wire.Str(input["profile"])
	}
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	cwd := s.Session.CWD
	profiles := s.agentProfiles()
	index := slices.IndexFunc(profiles, func(p AgentProfile) bool { return p.Name == profile })
	if index < 0 {
		if resuming {
			return failure(errors.New("the agent's profile is no longer defined"))
		}
		names := make([]string, 0, len(profiles))
		for _, p := range profiles {
			names = append(names, p.Name)
		}
		return failure(fmt.Errorf("unknown agent type %q (known: %s)", profile, strings.Join(names, ", ")))
	}
	spec := profiles[index]
	spec.Tools = s.profileTools(spec)
	mode := "fresh"
	if !resuming {
		mode = cmp.Or(wire.Str(input["context"]), spec.Context)
		if mode != "fresh" && mode != "fork" {
			return failure(errors.New("context must be fresh or fork"))
		}
		if mode == "fork" && s.currentPlugin != nil {
			if wire.Str(input["context"]) == "fork" {
				return failure(errors.New("context \"fork\" is only for agents the model starts"))
			}
			mode = "fresh"
		}
	}
	cfg := s.Config
	cfg.PermissionMode = s.permissionMode()
	// A zero profile budget uses the process limit, even for nested agents.
	cfg.MaxSteps = k.Config.MaxSteps
	cfg = restrictAgent(spec, cfg)
	if mode == "fresh" {
		if spec.Model != "" {
			if ref, ok := resolveModel(cfg, spec.Model); ok {
				cfg.Model = ref
			} else if !resuming {
				return failure(fmt.Errorf("agent %s: unknown model %q", profile, spec.Model))
			}
		}
		if spec.Effort != "" {
			cfg.Effort = spec.Effort
		}
	}
	if effort := wire.Str(input["effort"]); !resuming && effort != "" {
		if !slices.Contains(effortLevels, effort) {
			return failure(errors.New("effort must be one of none, minimal, low, medium, high, xhigh, max"))
		}
		cfg.Effort = effort
	}
	var background bool
	description, parentTool := child.Title, ""
	var err error
	if resuming {
		child, _ = k.sessionForTurn(child, cfg.hostWorkspaceBase)
		cwd = child.CWD
	}
	var worktree agentWorktree
	var fork *Scope
	var reportInstruction string
	var recordedChild string
	instructions := spec.Prompt
	if !resuming {
		parentTool = b.ID
		description = strings.Trim(wire.Str(input["description"]), " \t\r\n")
		if description == "" {
			description = firstLine(task, 60)
		}
		background = spec.Background
		if override, ok := input["background"]; ok {
			background = override == true
		}
		// Structured tasks publish one answer after all delegated results are available.
		if s.task != nil && len(s.task.options.Schema) != 0 {
			background = false
		}
		if schema, ok := input["output_schema"]; ok {
			reportInstruction = "Your final message must be a single JSON value (no prose around it) matching this JSON Schema:\n" + wire.JSON(schema)
			if instructions != "" {
				instructions += "\n\n"
			}
			instructions += reportInstruction
		}
		child = Session{ID: newStoredID("s"), CWD: cwd, Title: description, ParentSession: s.Session.ID, Agent: profile, Created: time.Now().UnixNano()}
		if workspace := s.workspacePath(); workspace != cwd {
			child.originalCWD = &workspace
		}
		var recording *replayTrack
		if s.replay {
			_, recordedChild, _ = k.llm.replay.tool(s.Session.ID, b.ID)
			recording = k.llm.replay.tracks[recordedChild]
			if recording == nil {
				return failure(errors.New("replay: no recorded session for this agent"))
			}
		}
		var initialEvents []Event
		if mode == "fork" {
			assistant, err := k.Store.latestEventOnHeadPath(s.Session.ID, "assistant")
			if err != nil {
				return failure(err)
			}
			child.Head = assistant.ID
			header := fmt.Sprintf("You are now a forked sub-agent (%s). Only your final message goes to the parent. "+
				"Permissions: %s. Step budget: %d steps.", profile, cfg.PermissionMode, cfg.MaxSteps)
			var extra string
			if spec.Prompt != "" {
				extra = "\n\nInstructions for this agent type:\n" + spec.Prompt
			}
			if reportInstruction != "" {
				extra += "\n\n" + reportInstruction
			}
			fork = &s
			initialEvents = forkResults(assistant, b.ID, header, task, extra)
			instructions = ""
		} else if names := k.profileToolNames(s, spec.Tools); len(names) > 0 {
			initialEvents = []Event{{Kind: "tools_activated", Payload: json.RawMessage(wire.JSON(toolActivation{Names: names}))}}
		}
		isolation := cmp.Or(wire.Str(input["isolation"]), spec.Isolation)
		if isolation == "worktree" && !s.replay {
			worktree, err = s.Config.env.makeAgentWorktree(ctx, cwd, child.ID)
			if err != nil {
				if ctx.Err() != nil {
					return failure(ctx.Err())
				}
				return failure(fmt.Errorf("isolation \"worktree\" failed: %w", err))
			}
			cwd, child.CWD = worktree.path, worktree.path
			child.originalCWD = nil
		}
		child, err = k.Store.spawnChild(ctx, child, wire.Object{
			"call_id": b.ID, "child": child.ID, "agent": profile, "description": description, "context": mode,
			"background": background, "worktree": worktree.path, "model": cfg.Model,
		}, initialEvents)
		if err != nil {
			worktree.summary(ctx)
			return failure(err)
		}
		if recording != nil {
			k.llm.replay.bind(child.ID, recording)
		}
	}
	narrowRoots := cwd != s.Session.CWD && (cfg.PermissionMode != "read-only" || s.livePermissionMode != nil)
	if narrowRoots {
		cfg.WriteRoots = []string{cwd}
		cfg.Sandbox = "require"
	}
	limits := s.toolLimits
	if s.AllowedTools != nil {
		limits = append(slices.Clone(limits), s.AllowedTools)
	}
	childScope := Scope{
		Session: child, Config: cfg, task: s.task, Approve: s.Approve, Emit: s.Emit, Root: s.Root,
		Depth: s.Depth + 1, ParentTool: parentTool, turnRoot: s.turnRoot, AllowedTools: spec.Tools, toolLimits: limits,
		turnEvents: s.turnEvents, livePlugins: s.livePlugins, promptDriver: s.promptDriver,
		lockReplyCommit: s.lockReplyCommit,
		Instructions:    instructions, fork: fork, replay: s.replay, livePermissionMode: s.livePermissionMode,
		permissionCeiling: stricterPermissionMode(s.permissionCeiling, spec.Mode), denyAgentSpawn: !spec.Spawn,
		writeRootsNarrowed: s.writeRootsNarrowed || narrowRoots,
	}
	k.mu.Lock()
	if err := s.activity.ctx.Err(); err != nil {
		k.mu.Unlock()
		return failure(err)
	}
	agentCtx := ctx
	if background {
		agentCtx = s.activity.ctx
	}
	subCtx, finish := context.WithCancelCause(agentCtx)
	cancel := func() { finish(context.Canceled) }
	if k.sessionBusyLocked(child.ID, Prompt{}) || k.ctx.Err() != nil {
		k.mu.Unlock()
		cancel()
		return failure(ErrBusy)
	}
	activity, err := k.activityLocked(k.Store, &childScope.Session)
	if err != nil {
		k.mu.Unlock()
		cancel()
		return failure(err)
	}
	var ticket string
	if background && !s.replay {
		ticket, err = k.queueReport(s.Session.ID, child.ID, profile, description)
		if err != nil {
			k.advanceSessionLocked(child.ID, nil)
			k.mu.Unlock()
			cancel()
			return failure(err)
		}
	}
	job := &agentJob{
		ctx: subCtx, cancel: cancel, ready: make(chan struct{}), startAnnounced: make(chan struct{}),
		state: agentQueued, background: background, session: child.ID, parentSession: s.Session.ID, parentTurn: s.state, resultPublished: s.toolResultPublished,
		profile: profile, description: description, promptDriver: s.promptDriver,
	}
	// A blocking client must keep the parent alive until detached descendants report back.
	if activity.parent == nil {
		activity.parent = s.activity
		s.activity.children++
	}
	activity.finishing++
	childScope.activity = activity
	if k.notificationSchedule == NotificationsContinuous {
		if background {
			childScope.turnWork = k.beginTurnWorkLocked()
		} else {
			childScope.turnWork = s.turnWork
		}
	}
	activity.scope = childScope
	activity.scope.fork = nil
	activity.scope.turnWork = nil
	activity.resume = Prompt{Mode: cfg.PermissionMode}
	k.agentJobs[child.ID] = job
	k.agentQueue = append(k.agentQueue, job)
	k.scheduleAgentsLocked(nil, nil)
	queued := job.state == agentQueued
	var replayDelivery *replayAgentReport
	var replayReportDue bool
	if background {
		if recordedChild != "" {
			replayDelivery, replayReportDue = k.llm.replay.scheduleAgentReport(s.Session.ID, recordedChild)
		}
		s.activity.pending++
		if s.Depth == 0 && s.task != nil {
			s.task.background++
		}
		k.wg.Add(1)
	}
	k.mu.Unlock()
	promptText := task
	if fork != nil {
		promptText = ""
	}
	start := func() time.Time {
		started := time.Now()
		k.track(child.ID, s.Session.ID, "running", "")
		childScope.Update(Update{Kind: "agent_start", Text: description, ToolName: profile, Raw: promptText})
		return started
	}
	var started time.Time
	if !queued {
		started = start()
	} else if !resuming {
		k.track(child.ID, s.Session.ID, "queued", "")
		childScope.Update(Update{Kind: "agent_status", Text: "queued (subagent_max_parallel reached)", ToolName: profile})
	}
	deferStart := s.turnEvents != nil
	if s.replay {
		// If the next parent call needs this report, the child must run first.
		deferStart = !replayReportDue
	}
	deferStart = deferStart && background && s.toolResultPublished != nil && !queued
	var firstModelYield func()
	if s.replay && !background && !queued && s.toolPreflight != nil {
		// Start immediate replay requests in tool-call order. A pending hook can yield earlier.
		firstModelYield = s.releaseToolPreflight
	} else if !deferStart {
		s.releaseToolPreflight()
	}
	run := func(yield func()) (result ToolResult) {
		var admission *reportAdmission
		if queued {
			select {
			case <-job.ready:
			case <-subCtx.Done():
			}
			if subCtx.Err() == nil {
				started = start()
			}
		}
		close(job.startAnnounced)
		k.mu.Lock()
		hasSlot, startAfter, reportBefore, firstStep := job.state == agentRunning, job.startAfter, job.reportBefore, job.firstStep
		k.mu.Unlock()
		if reportBefore != nil {
			startAfter = reportBefore.reportYielded
			yield = sync.OnceFunc(func() { close(reportBefore.childYielded) })
			defer yield()
		}
		if startAfter != nil {
			// Announce the next child before resuming the turn that its predecessor unblocked.
			select {
			case <-startAfter:
			case <-subCtx.Done():
			}
		}
		defer func() {
			finish(errTurnFinished)
			result.startBackground = k.releaseAgentSlot(job, activity, hasSlot, admission)
		}()
		var settled chan struct{}
		if firstStep != nil {
			select {
			case yield = <-firstStep:
				settled = make(chan struct{})
				childScope.reportSettled = settled
			case <-subCtx.Done():
			}
		}
		var r Result
		if started.IsZero() {
			if yield != nil {
				yield()
			}
			r.Stop = "cancelled"
		} else {
			childScope.state = &scopeState{tools: map[string]wire.Tool{}, parent: s.state}
			r = k.runTurn(subCtx, &childScope, Prompt{Text: promptText}, nil, yield)
		}
		if reportBefore != nil {
			select {
			case <-reportBefore.childMayComplete:
			case <-subCtx.Done():
			}
		}
		if background {
			k.mu.Lock()
			preparing := s.activity.reportPreparing
			k.mu.Unlock()
			if preparing != nil {
				select {
				case <-preparing:
				case <-subCtx.Done():
				}
			}
		}
		report := cmp.Or(k.LastReport(child.ID), r.Error, "(the agent produced no report)")
		if reportInstruction != "" && !validAgentReportJSON(report) {
			report += "\n(note: the report is not valid JSON for the requested output_schema)"
		}
		if summary := worktree.summary(context.WithoutCancel(subCtx)); summary != "" {
			report += "\n\n" + summary
		}
		childScope.completeTurn(&r, func() {
			usage, cost := r.Usage, r.Cost
			elapsed := 0
			if !started.IsZero() && !s.replay {
				elapsed = int(time.Since(started).Milliseconds())
			}
			result = job.reportResult(r, report, elapsed)
			ok := !result.IsError
			status := r.Stop
			var queued queuedAgentReport
			if background {
				payload := wire.Object{"agent_id": child.ID, "agent": profile, "description": description, "status": status, "report": result.Content, "footer": result.note, "usage": result.usage}
				queued = queuedAgentReport{ticket: ticket, spawnEvent: child.SpawnEvent, payload: payload, settled: childScope.reportSettled}
				// A client may exit immediately after observing agent_end.
				if ticket != "" {
					if err := k.Store.finishReport(ticket, payload); err != nil {
						status, ok = "error", false
						s.Update(Update{Kind: "notice", Text: "Could not save pending agent report: " + s.redact(err.Error()), IsError: true})
					}
				}
			}
			k.mu.Lock()
			job.tasks = nil
			job.state = agentDone
			k.mu.Unlock()
			k.DetachSession(child.ID)
			childScope.Update(Update{Kind: "agent_end", Text: status, ToolName: profile, IsError: !ok, TokensIn: usage.Input, TokensOut: usage.Output, Cost: cost})
			childScope.releaseReplyCommit()
			s.addUsage(usage, cost)
			if background {
				admission = k.publishAgentReport(s, job, queued, replayDelivery, recordedChild != "")
			}
		})
		return result
	}
	if background {
		finishBackground := func(yield func()) {
			defer k.wg.Done()
			defer childScope.turnWork.work(-1)
			run(yield)
		}
		message := fmt.Sprintf("Started background agent %s (%s · %s). Its report will arrive as a message when it finishes; continue with other work meanwhile. Follow up with agent {\"to\": %q, \"task\": ...} or stop it with {\"to\": %q, \"stop\": true}.", child.ID, profile, description, child.ID, child.ID)
		result := ToolResult{Content: message, Child: child.ID, source: "agent:" + profile, usage: wire.Object{}}
		if deferStart {
			// Queue the acknowledgment before releasing the next call in the batch.
			result.startBackground = func(yield func()) { go finishBackground(yield) }
		} else {
			go finishBackground(nil)
		}
		return result
	}
	return run(firstModelYield)
}

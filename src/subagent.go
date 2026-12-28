package ada

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

type queuedAgentReport struct {
	origin     *taskRun
	ticket     string
	spawnEvent string
	payload    wire.Object
	settled    chan struct{}
}

type agentWorktree struct {
	path string
	repo string
	base string
	id   string
	env  environment
}

const (
	agentQueued  = "queued"
	agentRunning = "running"
	agentDone    = "done"
)

// The scheduler owns state and tasks under Kernel.mu. Closing ready admits one child.
type agentJob struct {
	ctx             context.Context
	cancel          context.CancelFunc
	session         string
	parentSession   string
	parentTurn      *scopeState
	ready           chan struct{}
	startAnnounced  chan struct{}
	startAfter      <-chan struct{}
	reportBefore    *reportAdmission
	resultPublished <-chan struct{}
	promptDriver    *promptDriver
	firstStep       chan func()
	state           string
	tasks           []string
	profile         string
	description     string
	background      bool
	reportPending   bool
}

func (k *Kernel) scheduleAgentsLocked(completed *agentJob, admission *reportAdmission) []*agentJob {
	defer func() {
		if admission != nil {
			close(admission.childYielded)
		}
	}()
	if k.ctx.Err() != nil {
		return nil
	}
	var admitted []*agentJob
	for len(k.agentQueue) != 0 && k.activeAgents < k.agentLimit {
		job := k.agentQueue[0]
		// The child's first event must follow any workspace and history changes from rewind.
		if k.rewinds[job.session] != nil && job.ctx.Err() == nil {
			break
		}
		k.agentQueue[0] = nil
		k.agentQueue = k.agentQueue[1:]
		if job.ctx.Err() == nil {
			job.state = agentRunning
			k.activeAgents++
			if completed != nil && job.parentTurn == completed.parentTurn {
				if admission != nil {
					job.reportBefore = admission
					admission = nil
				} else if job.resultPublished != nil {
					job.startAfter = completed.resultPublished
				}
			}
			if completed != nil && completed.promptDriver != nil && completed.resultPublished != nil && !completed.background && job.background && job.parentSession == completed.session {
				// Like a newly detached agent, this agent starts its model step after the tool result.
				job.firstStep = make(chan func())
			}
			admitted = append(admitted, job)
			close(job.ready)
		}
	}
	return admitted
}

func (k *Kernel) agentState(id string) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	if job := k.agentJobs[id]; job != nil {
		return job.state
	}
	return agentDone
}

// StopAgents cancels matching active or queued children. An empty target or "all" matches every child.
func (k *Kernel) StopAgents(parent, target string) int {
	if parent == "" {
		return 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	stopped := 0
	for id, job := range k.agentJobs {
		if job.parentSession != parent || job.state == agentDone || job.ctx.Err() != nil {
			continue
		}
		if target != "all" && !strings.HasPrefix(id, target) {
			continue
		}
		job.cancel()
		stopped++
	}
	return stopped
}

func (env environment) worktreeGit(ctx context.Context, dir string, args ...string) (string, error) {
	path, err := env.lookPath("git")
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = dir
	cmd.Env = env.clean()
	out, err := cmd.Output()
	if err != nil {
		diagnostic := string(out)
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			diagnostic += "\n" + string(exit.Stderr)
		}
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(env.redact(diagnostic)))
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}

var errAgentWorktreeRepository = errors.New("the working directory is not inside a git repository")

func (env environment) makeAgentWorktree(ctx context.Context, cwd, id string) (agentWorktree, error) {
	repo, err := env.worktreeGit(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return agentWorktree{}, errAgentWorktreeRepository
	}
	base, err := env.worktreeGit(ctx, repo, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return agentWorktree{}, errAgentWorktreeRepository
	}
	root := filepath.Join(env.dataDir(), "worktrees", filepath.Base(repo))
	if err = os.MkdirAll(root, 0700); err != nil {
		return agentWorktree{}, err
	}
	p, err := env.resolvePath(cwd, filepath.Join(root, id))
	if err != nil {
		return agentWorktree{}, err
	}
	w := agentWorktree{path: p, repo: repo, base: base, id: id, env: env}
	if _, err = env.worktreeGit(ctx, repo, "worktree", "add", "-q", "-b", "ada/"+id, p, base); err != nil {
		return agentWorktree{}, errors.New("git worktree add failed")
	}
	return w, nil
}

func (w agentWorktree) summary(ctx context.Context) string {
	if w.path == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	branch := "ada/" + w.id
	description := "[worktree " + w.path + " (branch " + branch + ")"
	status, statusErr := w.env.worktreeGit(ctx, w.path, "status", "--porcelain", "--untracked-files=all", "--ignored=matching")
	head, headErr := w.env.worktreeGit(ctx, w.path, "rev-parse", "--verify", "HEAD")
	ref, refErr := w.env.worktreeGit(ctx, w.path, "symbolic-ref", "--short", "HEAD")
	if statusErr == nil && headErr == nil && refErr == nil && status == "" && head == w.base && ref == branch {
		if _, err := w.env.worktreeGit(ctx, w.repo, "worktree", "remove", w.path); err == nil {
			if _, err = w.env.worktreeGit(ctx, w.repo, "update-ref", "-d", "refs/heads/"+branch, w.base); err != nil {
				return "[worktree: no changes; removed; branch " + branch + " retained]"
			}
			return "[worktree: no changes; removed]"
		}
	}
	if commits, err := w.env.worktreeGit(ctx, w.path, "log", "--oneline", w.base+"..HEAD"); err == nil && commits != "" {
		description += "\ncommits:\n" + commits
	}
	if stat, err := w.env.worktreeGit(ctx, w.path, "diff", "--stat", w.base, "--"); err == nil && stat != "" {
		description += "\nchanges:\n" + stat
	}
	return description + "]"
}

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

func forkResults(assistant Event, callID, task string) []Event {
	result := func(id, name, content string) Event {
		return Event{Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
			"tool_use_id": id, "name": name, "content": content, "is_error": false,
		}))}
	}
	events := []Event{result(callID, "agent", task)}
	for _, block := range wire.Arr(wire.ParseExact(assistant.Payload)["content"]) {
		call := wire.Obj(block)
		if id := wire.Str(call["id"]); call["type"] == "tool_use" && id != callID {
			events = append(events, result(id, wire.Str(call["name"]), "(handled by the parent agent; not visible to you)"))
		}
	}
	return events
}

func (k *Kernel) updateLiveAgent(parentID, id, task string, stop bool) (ToolResult, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	job := k.agentJobs[id]
	if job == nil || job.parentSession != parentID {
		return ToolResult{}, false
	}
	if stop {
		job.cancel()
		return ToolResult{Content: "Stopping agent " + id + "; its partial report will follow.", source: "agent:"}, true
	}
	if task == "" {
		return failure(errors.New("task is required (or stop: true)")), true
	}
	if job.state == agentDone {
		return failure(errors.New("that agent has finished; its report is on its way")), true
	}
	job.tasks = append(job.tasks, task)
	return ToolResult{Content: "Sent to agent " + id + "; it sees the message at its next step.", source: "agent:"}, true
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
		profile = "general"
		if requested, supplied := input["type"].(string); supplied {
			profile = requested
		}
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
	mode := "fresh"
	if !resuming {
		mode = wire.Str(input["context"])
		if mode == "" {
			mode = spec.Context
		}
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
			forkTask := fmt.Sprintf("You are now a forked sub-agent (%s) handling this call. Everything above is shared history; "+
				"the parent continues without you and sees only your final message, which becomes this call's result. "+
				"Step budget: %d steps. Your task:\n\n%s", profile, spec.MaxSteps, task)
			if spec.Prompt != "" {
				forkTask += "\n\nInstructions for this agent type:\n" + spec.Prompt
			}
			if reportInstruction != "" {
				forkTask += "\n\n" + instructions
			}
			fork = &s
			initialEvents = forkResults(assistant, b.ID, forkTask)
			instructions = ""
		} else if names := k.profileToolNames(s, spec.Tools); len(names) > 0 {
			initialEvents = []Event{{Kind: "tools_activated", Payload: json.RawMessage(wire.JSON(toolActivation{Names: names}))}}
		}
		isolation := wire.Str(input["isolation"])
		if isolation == "" {
			isolation = spec.Isolation
		}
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
	var ticket string
	if background && !s.replay {
		var err error
		ticket, err = k.queueReport(s.Session.ID, child.ID, profile, description)
		if err != nil {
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
	activity := k.activityLocked(child.ID)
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
	run := func(yield func(), publish func(queuedAgentReport) *reportAdmission) (result ToolResult) {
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
			k.mu.Lock()
			if hasSlot {
				k.activeAgents--
			} else {
				k.agentQueue = slices.DeleteFunc(k.agentQueue, func(waiting *agentJob) bool { return waiting == job })
			}
			if !background {
				delete(k.agentJobs, child.ID)
			}
			admitted := k.scheduleAgentsLocked(job, admission)
			activity.finishing--
			k.advanceSessionLocked(child.ID, nil)
			k.mu.Unlock()
			// A queued child announces its start before the previous child returns its tool result.
			var detached []*agentJob
			for _, next := range admitted {
				select {
				case <-next.startAnnounced:
				case <-k.ctx.Done():
					return
				}
				if next.firstStep != nil {
					detached = append(detached, next)
				}
			}
			if len(detached) != 0 {
				result.startBackground = startQueuedBackground(detached)
			}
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
			r = k.runTurn(subCtx, &childScope, Prompt{Text: promptText}, false, nil, yield)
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
		report := k.LastReport(child.ID)
		if report == "" {
			report = r.Error
		}
		if report == "" {
			report = "(the agent produced no report)"
		}
		if reportInstruction != "" && !validAgentReportJSON(report) {
			report += "\n(note: the report is not valid JSON for the requested output_schema)"
		}
		if summary := worktree.summary(context.WithoutCancel(subCtx)); summary != "" {
			report += "\n\n" + summary
		}
		ok := slices.Contains([]string{"end_turn", "max_steps", "stop_sequence", "max_tokens"}, r.Stop)
		label := profile
		if background {
			label += " (background)"
		}
		stepLabel := "steps"
		if r.Steps == 1 {
			stepLabel = "step"
		}
		childScope.completeTurn(&r, func() {
			usage, cost := r.Usage, r.Cost
			elapsed := 0
			if !started.IsZero() && !s.replay {
				elapsed = int(time.Since(started).Milliseconds())
			}
			footer := fmt.Sprintf("[agent %s · %s · %d %s · %s · %s in (%s cached) / %s out · $%s · id %s]", label, r.Stop, r.Steps, stepLabel, shortDuration(elapsed), HumanTokens(usage.Input), HumanTokens(usage.CacheRead), HumanTokens(usage.Output), FormatDecimal(cost, 2), child.ID)
			reportUsage := wire.Object{"steps": r.Steps, "tokens_in": usage.Input, "tokens_out": usage.Output, "cache_read": usage.CacheRead, "cost_usd": cost}
			result = ToolResult{Content: Redact(report), IsError: !ok, Child: child.ID, note: footer, source: "agent:" + profile, usage: reportUsage}
			status := r.Stop
			var queued queuedAgentReport
			if publish != nil {
				payload := wire.Object{"agent_id": child.ID, "agent": profile, "description": description, "status": status, "report": result.Content, "footer": footer, "usage": reportUsage}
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
			if publish != nil {
				admission = publish(queued)
			}
		})
		return result
	}
	if background {
		publishReport := func(report queuedAgentReport) *reportAdmission {
			k.mu.Lock()
			defer k.mu.Unlock()
			s.activity.pending--
			if s.Depth == 0 && s.task != nil {
				s.task.background--
				report.origin = s.task
			}
			switch {
			case replayDelivery != nil:
				replayDelivery.report = report
				close(replayDelivery.ready)
			case recordedChild != "":
				// The recorded branch ended before this report was delivered.
				delete(k.agentJobs, child.ID)
			default:
				job.reportPending = true
				s.activity.reports = append(s.activity.reports, report)
			}
			var admission *reportAdmission
			if !s.replay && len(k.agentQueue) != 0 {
				admission = newReportAdmission(true)
			}
			if k.advanceSessionLocked(s.Session.ID, admission) {
				return admission
			}
			return nil
		}
		finishBackground := func(yield func()) {
			defer k.wg.Done()
			defer childScope.turnWork.work(-1)
			run(yield, publishReport)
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
	return run(firstModelYield, nil)
}

func startQueuedBackground(jobs []*agentJob) backgroundStart {
	return func(yield func()) {
		var arrived sync.WaitGroup
		arrived.Add(len(jobs))
		resume := make(chan struct{})
		for _, job := range jobs {
			select {
			case job.firstStep <- func() {
				arrived.Done()
				<-resume
			}:
			case <-job.ctx.Done():
				arrived.Done()
			}
		}
		go func() {
			arrived.Wait()
			if yield != nil {
				yield()
			}
			close(resume)
		}()
	}
}

func (k *Kernel) LastReport(id string) string {
	events, err := k.Store.Events(id, true)
	if err != nil {
		return ""
	}
	for _, event := range slices.Backward(events) {
		if event.Session != id {
			break
		}
		if event.Kind != "assistant" {
			continue
		}
		var payload wire.Object
		if !decodeStoredEvent(event.Payload, &payload) {
			continue
		}
		var texts []string
		for _, content := range wire.Arr(payload["content"]) {
			block := wire.Obj(content)
			if block["type"] == "text" {
				texts = append(texts, wire.Str(block["text"]))
			}
		}
		if text := strings.Trim(strings.Join(texts, "\n"), " \t\r\n"); text != "" {
			return text
		}
	}
	return ""
}

func validAgentReportJSON(text string) bool {
	text = strings.Trim(text, " \t\r\n")
	if strings.HasPrefix(text, "```") {
		if _, body, ok := strings.Cut(text, "\n"); ok {
			text = body
		}
		if end := strings.LastIndex(text, "```"); end >= 0 {
			text = text[:end]
		}
	}
	return ValidJSONDocument([]byte(text))
}

// An interactive session can have outstanding reports from several prompts.
func (a *sessionActivity) takeReports(task *taskRun) []queuedAgentReport {
	var ready, later []queuedAgentReport
	for _, report := range a.reports {
		if report.origin == nil || report.origin == task {
			ready = append(ready, report)
		} else {
			later = append(later, report)
		}
	}
	a.reports = later
	return ready
}

func (k *Kernel) deliverAgentReports(ctx context.Context, s Scope) error {
	k.mu.Lock()
	var reports []queuedAgentReport
	var completed []*taskRun
	if s.reportTurn {
		reports = s.activity.takeReports(s.task)
	} else {
		// An explicit follow-up can consume earlier reports without an automatic model turn.
		reports, s.activity.reports = s.activity.reports, nil
		for _, report := range reports {
			if t := report.origin; t != nil && t != s.task && t.background == 0 {
				completed = append(completed, t)
			}
		}
	}
	k.mu.Unlock()
	sortAgentReports(reports)
	if s.replay {
		for _, report := range k.llm.replay.dueReports(s.Session.ID, true) {
			if report.delivery == nil {
				reports = append(reports, queuedAgentReport{payload: report.payload})
				continue
			}
			if err := k.waitReplayAgentReport(ctx, s.Session.ID, report.delivery.ready); err != nil {
				return err
			}
			reports = append(reports, report.delivery.report)
		}
	}
	err := k.appendAgentReports(ctx, s.Session.ID, reports)
	for _, t := range completed {
		t.finish(Result{IsError: err != nil})
	}
	return err
}

func sortAgentReports(reports []queuedAgentReport) {
	slices.SortStableFunc(reports, func(a, b queuedAgentReport) int {
		return strings.Compare(a.spawnEvent, b.spawnEvent)
	})
}

func (k *Kernel) appendAgentReports(ctx context.Context, session string, reports []queuedAgentReport) error {
	if len(reports) == 0 {
		return nil
	}
	defer func() {
		k.mu.Lock()
		k.forgetReportsLocked(reports)
		k.mu.Unlock()
		for _, report := range reports {
			if report.settled != nil {
				close(report.settled)
			}
		}
	}()
	for _, report := range reports {
		if report.ticket != "" {
			if err := k.Store.deliverReport(context.WithoutCancel(ctx), session, report.ticket, report.payload); err != nil {
				return err
			}
			continue
		}
		if _, err := k.Store.Append(context.WithoutCancel(ctx), session, "agent_report", report.payload, 0, 0, true); err != nil {
			return err
		}
	}
	return nil
}

func (k *Kernel) waitReplayAgentReport(ctx context.Context, parent string, ready <-chan struct{}) error {
	select {
	case <-ready:
		return nil
	default:
	}
	k.mu.Lock()
	if job := k.agentJobs[parent]; job != nil && job.state == agentRunning {
		// The recorded report can be due while its child is queued behind this parent.
		k.agentLimit++
		k.scheduleAgentsLocked(nil, nil)
		defer func() {
			k.mu.Lock()
			k.agentLimit--
			k.mu.Unlock()
		}()
	}
	k.mu.Unlock()
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (k *Kernel) forgetReportsLocked(reports []queuedAgentReport) {
	for _, report := range reports {
		delete(k.agentJobs, cmp.Or(wire.Str(report.payload["agent_id"]), wire.Str(report.payload["child"])))
	}
}

func agentReportBlock(report wire.Object) wire.Block {
	attribute := func(key string) string { return html.EscapeString(wire.Str(report[key])) }
	id := attribute("agent_id")
	if id == "" {
		id = attribute("child")
	}
	agent := attribute("agent")
	text := fmt.Sprintf("<agent-report id=\"%s\" agent=\"%s\" status=\"%s\" description=\"%s\">\n%s\n%s\n</agent-report>",
		id, agent, attribute("status"), attribute("description"),
		taint("agent:"+agent, wire.Str(report["report"])), wire.Str(report["footer"]))
	return wire.Block{Type: "text", Text: text}
}

func (k *Kernel) takeSteering(id string) []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	if job := k.agentJobs[id]; job != nil {
		tasks := job.tasks
		job.tasks = nil
		return tasks
	}
	return nil
}

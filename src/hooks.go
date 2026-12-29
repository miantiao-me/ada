package ada

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

type ShellHook struct {
	Matcher string `json:"matcher"`
	Command string `json:"command"`
	Timeout int    `json:"timeout_ms"`
	Project bool   `json:"-"`
}

const defaultHookTimeout = 60_000

type ShellHooks map[string][]ShellHook

func (hooks *ShellHooks) UnmarshalJSON(data []byte) error {
	var entries orderedObject[json.RawMessage]
	if err := json.Unmarshal(data, &entries); err != nil || entries.values == nil {
		return errors.New("hooks must be an object keyed by event")
	}
	parsed := make(ShellHooks, len(entries.order))
	for _, event := range entries.order {
		switch event {
		case "session_start", "user_prompt", "before_tool", "after_tool", "stop", "notification":
		default:
			return fmt.Errorf("unknown hook event %q (session_start, user_prompt, before_tool, after_tool, stop, notification)", event)
		}
		entry := entries.values[event]
		if configKind(entry) != '[' {
			return fmt.Errorf("hooks.%s must be a list", event)
		}
		for _, value := range configArray(entry) {
			spec := configObject(value)
			command := cmp.Or(configString(value), configString(spec["command"]))
			if command == "" {
				return fmt.Errorf("hooks.%s: every hook needs a command", event)
			}
			timeout := int(min(max(configInt(spec["timeout_ms"], defaultHookTimeout), 1_000), 30*60*1000))
			parsed[event] = append(parsed[event], ShellHook{Command: command, Matcher: configString(spec["matcher"]), Timeout: timeout})
		}
	}
	*hooks = parsed
	return nil
}

type hookGrant struct {
	cwd     string
	command string
}

func (s Scope) hasHook(event string) bool {
	return !s.replay && len(s.Config.Hooks[event]) > 0 || s.hasPluginHook(event)
}

func (s Scope) hasPluginHook(event string) bool {
	set := s.pluginSet()
	if set == nil {
		return false
	}
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	for _, hook := range set.hooks[event] {
		if hook.owner.PluginAlive() {
			return true
		}
	}
	return false
}

func (s Scope) hookSnapshot(event string) []pluginHook {
	set := s.pluginSet()
	if set == nil {
		return nil
	}
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	var hooks []pluginHook
	for _, hook := range set.hooks[event] {
		if hook.owner.PluginAlive() {
			hooks = append(hooks, hook)
		}
	}
	return hooks
}

type modelHookOrder struct {
	queue    *toolEvents
	activity *sessionActivity
	invoked  func()
	release  func()
	settled  bool
}

func (k *Kernel) modelHookEvents(s Scope) (*toolEvents, *sessionActivity) {
	k.mu.Lock()
	defer k.mu.Unlock()
	activity := k.sessionActivity[s.Root]
	if activity == nil {
		return nil, nil
	}
	if activity.modelHooks == nil {
		activity.modelHooks = &toolEvents{wake: make(chan struct{}, 1)}
		go activity.modelHooks.run(activity.idle)
	}
	return activity.modelHooks, activity
}

func (k *Kernel) pluginHooks(ctx context.Context, s Scope, event string, payload wire.Object, queued func(), model *modelHookOrder) (bool, error) {
	// A reload can replace the registry while a hook chain is in flight.
	s = s.withPluginSnapshot()
	hooks := s.hookSnapshot(event)
	if event == "before_model" && len(hooks) != 0 {
		encoded, err := wire.EncodeJSON(payload["messages"])
		if err != nil {
			return true, err
		}
		messages, err := canonicalJSONPayload(encoded)
		if err != nil {
			return true, err
		}
		// Keep the original messages as JSON so only a hook replacement is decoded back into model history.
		payload["messages"] = messages
	}
	if model != nil && len(hooks) != 0 {
		model.queue, model.activity = k.modelHookEvents(s)
	}
	for i, hook := range hooks {
		callbacks := plane.HookCallbacks{ScopedTools: s.scopedTools()}
		// Synchronous rewrites must claim the resolved path in model order.
		if event == "before_tool" {
			callbacks.Pending = s.releaseToolPreflight
		}
		if i == 0 {
			if k.notificationSchedule != NotificationsContinuous {
				callbacks.Invoked = queued
			} else {
				callbacks.Queued = queued
			}
		}
		if queued != nil && k.notificationSchedule != NotificationsContinuous {
			callbacks.Completed = func(fromHostResult bool) <-chan struct{} {
				if fromHostResult {
					return nil
				}
				return k.notificationWorkReady()
			}
		}
		p := hook.owner
		if !p.PluginAlive() {
			return true, errors.New("plugin is not loaded")
		}
		host := k.pluginHost(s, p, s.pluginSnapshot.config(p))
		var release, previous func()
		if model != nil && model.queue != nil {
			callbacks.DrainSettled = true
			previous = model.release
			done := make(chan struct{})
			release = sync.OnceFunc(func() { close(done) })
			callbacks.Invoked = previous
			// Reserve the continuation on the JS loop, where promise settlement is ordered.
			callbacks.Completed = func(bool) <-chan struct{} {
				ready := make(chan struct{})
				model.queue.enqueue(func() {
					close(ready)
					<-done
				})
				return ready
			}
		}
		if model != nil {
			// An unresolved model hook can wait for work from the queued child.
			callbacks.Pending = model.invoked
		}
		finish := s.turnWork.observePlugin(&callbacks)
		patch, ready, err := hook.call(ctx, host, payload, callbacks)
		finish()
		if release != nil {
			if previous != nil {
				previous()
			}
			model.release = release
			model.settled = ready != nil
			if model.settled && !waitForHookContinuation(k.ctx, ready) {
				return true, k.ctx.Err()
			}
		}
		if queued != nil {
			queued()
		}
		if queued != nil && !waitForHookContinuation(ctx, ready) {
			return true, ctx.Err()
		}
		if err != nil {
			return true, err
		}
		maps.Copy(payload, patch)
	}
	return len(hooks) != 0, nil
}

func (k *Kernel) markSessionStarted(id string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, started := k.startedSessions[id]
	k.startedSessions[id] = struct{}{}
	return !started
}

func (k *Kernel) sessionStartHook(ctx context.Context, s Scope) string {
	// A child session can later be opened directly in the same process.
	if !k.markSessionStarted(s.Session.ID) || s.Depth != 0 {
		return ""
	}
	source := "startup"
	if s.Session.Head != "" || len(s.plugins()) != 0 {
		source = "resume"
	}
	result := k.runHooks(ctx, s, "session_start", wire.Object{"source": source, "cwd": s.workspacePath()})
	return wire.Str(result["context"])
}

func (k *Kernel) runHooks(ctx context.Context, s Scope, event string, input wire.Object) wire.Object {
	input["event"] = event
	return k.runHookChain(ctx, s, event, input, nil)
}

func (k *Kernel) runHookChain(ctx context.Context, s Scope, event string, input wire.Object, queued func()) wire.Object {
	input["session_id"] = s.Session.ID
	plugin := maps.Clone(input)
	answer := wire.Object{}
	ran, err := k.pluginHooks(ctx, s, event, plugin, queued, nil)
	if ran && queued != nil {
		queued()
		if !waitForHookContinuation(ctx, k.notificationWorkReady()) {
			return answer
		}
	}
	if err != nil {
		if event == "before_tool" {
			return wire.Object{"deny": "before_tool hook failed: " + firstLine(Redact(err.Error()), 300)}
		}
		s.Update(Update{Kind: "notice", Text: event + " plugin hook failed: " + firstLine(Redact(err.Error()), 200)})
	} else if ran && mergeHookAnswer(answer, input, plugin) {
		return answer
	}

	hooks := s.Config.Hooks[event]
	if s.replay || len(hooks) == 0 {
		return answer
	}
	toolName := wire.Str(input["name"])
	for _, h := range hooks {
		if queued != nil && ctx.Err() != nil {
			break
		}
		if h.Command == "" || !matchHook(h.Matcher, toolName) {
			continue
		}
		if event == "before_tool" {
			s.releaseToolPreflight()
		}
		if h.Project && !k.approveProjectHook(ctx, s, event, h.Command) {
			if queued != nil {
				queued()
			}
			continue
		}
		if queued != nil {
			k.mu.Lock()
			if k.drainingNotifications {
				k.mu.Unlock()
				break
			}
			k.notificationShells.Add(1)
			k.mu.Unlock()
			queued()
		}
		res, notice, err := runHook(ctx, s, h, event, toolName, input)
		if queued != nil {
			k.notificationShells.Done()
			if !waitForHookContinuation(ctx, k.notificationWorkReady()) {
				break
			}
		}
		if err != nil {
			if queued != nil && ctx.Err() != nil {
				break
			}
			s.Update(Update{Kind: "notice", Text: Redact(event + " hook " + err.Error())})
		}
		if notice != "" {
			s.Update(Update{Kind: "notice", Text: event + " hook: " + notice})
		}
		if mergeHookAnswer(answer, input, res) {
			break
		}
	}
	return answer
}

// Capture the readiness of a continuation when its result is queued. A timer
// can settle a plugin promise and release that result in the same pass.
func (k *Kernel) notificationWorkReady() <-chan struct{} {
	if k.notificationSchedule == NotificationsContinuous {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.turns) != 0 || k.notificationWork != 0 || k.hasBackgroundWorkLocked() {
		return nil
	}
	if k.notificationReady == nil {
		k.notificationReady = make(chan struct{})
	}
	return k.notificationReady
}

func (k *Kernel) turnUpdatesReadyLocked(phase turnUpdatePhase) bool {
	if k.notificationWork > 0 {
		return true
	}
	for _, activity := range k.sessionActivity {
		if activity.updates >= phase {
			return true
		}
	}
	return false
}

func waitForHookContinuation(ctx context.Context, next <-chan struct{}) bool {
	if next == nil {
		return ctx.Err() == nil
	}
	select {
	case <-next:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (k *Kernel) wakeNotificationHooksLocked() {
	if k.notificationReady != nil {
		close(k.notificationReady)
		k.notificationReady = nil
	}
}

// BeginNotificationWork resumes pending hooks while the terminal waits for an
// asynchronous operation. The returned function ends the wait.
func (k *Kernel) BeginNotificationWork() func() {
	k.mu.Lock()
	k.notificationWork++
	k.wakeNotificationHooksLocked()
	k.mu.Unlock()
	k.runPendingPluginTimers(k.ctx)
	k.flushTitles(nil)
	return func() {
		k.mu.Lock()
		k.notificationWork--
		k.mu.Unlock()
	}
}

func (k *Kernel) approveProjectHook(ctx context.Context, s Scope, event, command string) bool {
	cmd := strings.Trim(command, " \t\r\n")
	notice := func(message string) {
		s.Update(Update{Kind: "notice", Text: Redact(message)})
	}
	for _, rule := range k.Config.Permissions.Deny {
		if matchesHookRule(rule, cmd) {
			notice(fmt.Sprintf("hook not run (denied by rule %s): %s", rule, firstLine(command, 120)))
			return false
		}
	}
	for _, rule := range k.Config.Permissions.Allow {
		if matchesHookRule(rule, cmd) {
			return true
		}
	}
	grant := hookGrant{cwd: s.Session.CWD, command: cmd}
	k.rules.Lock()
	_, allowed := k.hookGrants[grant]
	k.rules.Unlock()
	mode := s.permissionMode()
	if allowed || mode == "yolo" {
		return true
	}
	if mode == "read-only" {
		notice("project hook not run in read-only mode: " + firstLine(command, 120))
		return false
	}

	question := Ask{
		Tool: "hook", Summary: fmt.Sprintf("%s hook (from .ada/config.json): %s", event, firstLine(command, 160)),
		command: command,
	}
	if !strings.ContainsRune(cmd, '\n') {
		question.Rules = []string{"hook(" + cmd + ")"}
	}
	if s.Approve != nil {
		switch k.askPermission(ctx, s, question) {
		case Always:
			if len(question.Rules) > 0 {
				k.rules.Lock()
				if k.hookGrants == nil {
					k.hookGrants = make(map[hookGrant]struct{})
				}
				k.hookGrants[grant] = struct{}{}
				k.rules.Unlock()
				k.saveRules(s, question.Rules)
			}
			return true
		case Allow:
			return true
		}
	}
	notice("hook skipped: " + firstLine(command, 120))
	return false
}

func matchesHookRule(text, command string) bool {
	rule, ok := parsePermissionRule(text)
	return ok && rule.tool == "hook" && (rule.pattern == "" || rule.pattern == command)
}

func matchHook(matcher, tool string) bool {
	if matcher == "" || matcher == "*" || tool == "" {
		return true
	}
	re, err := compileSearchRegex("^(?:"+matcher+")$", false, false)
	if err != nil {
		return matcher == tool
	}
	return re.match(tool)
}

func mergeHookAnswer(answer, payload, next wire.Object) bool {
	for _, key := range []string{"context", "append", "continue"} {
		if text := wire.Str(next[key]); text != "" {
			if previous := wire.Str(answer[key]); previous != "" {
				text = previous + "\n" + text
			}
			answer[key] = text
		}
	}
	if text, ok := next["content"].(string); ok {
		answer["content"] = text
	}
	if input := wire.Obj(next["input"]); input != nil {
		answer["input"], payload["input"] = input, input
	}
	stopped := false
	for _, key := range []string{"deny", "block"} {
		if text := wire.Str(next[key]); text != "" && wire.Str(answer[key]) == "" {
			answer[key] = text
			stopped = true
		}
	}
	return stopped
}

func (k *Kernel) notify(ctx context.Context, s Scope, kind, message string) {
	if s.notifying || ctx.Err() != nil && context.Cause(ctx) != errTurnFinished {
		return
	}
	const event = "notification"
	if !s.hasHook(event) || k.ctx.Err() != nil {
		return
	}
	s.notifying = true
	s.turnWork = nil
	if k.notificationSchedule == NotificationsContinuous {
		k.mu.Lock()
		s.turnWork = k.beginTurnWorkLocked()
		k.mu.Unlock()
	}
	hookCtx, cancel := context.WithCancel(k.ctx)
	unlink := context.AfterFunc(ctx, func() {
		if context.Cause(ctx) != errTurnFinished {
			cancel()
		}
	})
	started := make(chan struct{})
	queued := sync.OnceFunc(func() { close(started) })
	if approve := s.Approve; approve != nil {
		s.Approve = func(ctx context.Context, ask Ask) Answer {
			queued()
			return approve(ctx, ask)
		}
	}
	k.wg.Go(func() {
		defer s.turnWork.work(-1)
		defer cancel()
		defer unlink()
		defer queued()
		k.runHookChain(hookCtx, s, event, wire.Object{"kind": kind, "message": message}, queued)
	})
	// Start the first hook before any later hook can run on the same isolate.
	<-started
}

// DrainNotificationShells stops starting new notification commands and returns
// a channel that closes when the commands already in progress finish.
func (k *Kernel) DrainNotificationShells() <-chan struct{} {
	k.mu.Lock()
	k.drainingNotifications = true
	k.mu.Unlock()
	done := make(chan struct{})
	go func() {
		k.notificationShells.Wait()
		close(done)
	}()
	return done
}

type hookOutput struct{ buf bytes.Buffer }

func (o *hookOutput) Write(p []byte) (int, error) {
	const limit = 1 << 20
	o.buf.Write(p[:min(len(p), limit-o.buf.Len())])
	return len(p), nil
}

// Wait stops exec.Cmd's cancellation watcher as soon as the shell exits.
// Keep it active while a descendant still holds any of the hook's pipes.
func runHookCommand(cmd *exec.Cmd, input string, stdout, stderr io.Writer) error {
	type pipe struct{ read, write *os.File }
	var in, out, diag pipe
	for _, p := range []*pipe{&in, &out, &diag} {
		var err error
		p.read, p.write, err = os.Pipe()
		if err != nil {
			return err
		}
		defer p.read.Close()
		defer p.write.Close()
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in.read, out.write, diag.write
	release, err := startHookProcess(cmd, func() {
		_ = in.write.Close()
		_ = out.read.Close()
		_ = diag.read.Close()
	})
	if err != nil {
		return err
	}
	defer release()
	_ = in.read.Close()
	_ = out.write.Close()
	_ = diag.write.Close()

	var copies sync.WaitGroup
	var outErr, diagErr error
	copies.Go(func() {
		// Hooks can ignore some or all of the input.
		_, _ = io.WriteString(in.write, input)
		_ = in.write.Close()
	})
	copies.Go(func() { _, outErr = io.Copy(stdout, out.read) })
	copies.Go(func() { _, diagErr = io.Copy(stderr, diag.read) })
	copies.Wait()
	return errors.Join(cmd.Wait(), outErr, diagErr)
}

func runHook(ctx context.Context, s Scope, h ShellHook, event, toolName string, input wire.Object) (wire.Object, string, error) {
	timeout := h.Timeout
	if timeout <= 0 {
		timeout = defaultHookTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Millisecond)
	defer cancel()
	shell, args, _ := s.Config.env.shellLine(h.Command)
	startError := func(err error) error {
		return fmt.Errorf("failed (exit -1): %s: %w", firstLine(Redact(h.Command), 80), processStartReason(err))
	}
	cmd, err := sandboxCommand(ctx, s.Config, s.processDirectory(), nil, "", shell, args...)
	if err != nil {
		return nil, "", startError(err)
	}
	cmd.Env = append(cmd.Env, "ADA_HOOK_EVENT="+event, "ADA_SESSION_ID="+s.Session.ID)
	if toolName != "" {
		cmd.Env = append(cmd.Env, "ADA_TOOL_NAME="+toolName)
	}
	if file := wire.Str(wire.Obj(input["input"])["path"]); file != "" {
		cmd.Env = append(cmd.Env, "ADA_FILE="+file)
	}
	if message := wire.Str(input["message"]); message != "" {
		cmd.Env = append(cmd.Env, "ADA_MESSAGE="+message)
	}
	var stdout, stderr hookOutput
	err = runHookCommand(cmd, wire.JSON(input), &stdout, &stderr)
	text := Redact(strings.Trim(stdout.buf.String(), " \t\r\n"))
	if ctx.Err() == context.Canceled {
		return nil, "", ctx.Err()
	}
	if ctx.Err() == context.DeadlineExceeded {
		if event == "before_tool" {
			return wire.Object{"deny": "before_tool hook timed out"}, "", nil
		}
		return nil, "", fmt.Errorf("timed out: %s", firstLine(Redact(h.Command), 80))
	}
	if err != nil {
		label := firstLine(Redact(h.Command), 80)
		exit, ok := errors.AsType[*exec.ExitError](err)
		if !ok {
			return nil, "", startError(err)
		}
		stderrText := Redact(strings.Trim(stderr.buf.String(), " \t\r\n"))
		if exit.ExitCode() != 2 {
			if stderrText != "" {
				label += ": " + firstLine(stderrText, 200)
			}
			return nil, "", fmt.Errorf("failed (exit %d): %s", exit.ExitCode(), label)
		}
		text = cmp.Or(stderrText, text, "blocked by hook")
		switch event {
		case "before_tool":
			return wire.Object{"deny": text}, "", nil
		case "user_prompt":
			return wire.Object{"block": text}, "", nil
		case "after_tool":
			return wire.Object{"append": text}, "", nil
		case "stop":
			return wire.Object{"continue": text}, "", nil
		}
	} else if text != "" {
		if strings.HasPrefix(text, "{") {
			var answer wire.Object
			data := []byte(text)
			if wire.ValidJSONDocument(data) && wire.UnmarshalExact(data, &answer) == nil {
				return answer, "", nil
			}
		}
		if event == "session_start" || event == "user_prompt" {
			return wire.Object{"context": text}, "", nil
		}
	}
	return nil, firstLine(text, 300), nil
}

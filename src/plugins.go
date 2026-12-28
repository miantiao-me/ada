package ada

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

type pluginSet struct {
	base       Scope
	plugins    []*plane.Isolate
	configs    map[*plane.Isolate]PluginConfig
	skills     []Skill
	profiles   []registeredAgentProfile
	failed     int
	nextHandle int
	memoryMB   int64
	registryMu sync.Mutex
	toolOwners map[string]*plane.Isolate
	prompts    []pluginPrompt
	commands   map[string]registeredCommand
	hooks      map[string][]pluginHook
	mcpNames   []string

	timersEnabled atomic.Bool
	scheduler     *plane.PluginScheduler
}

type pluginPrompt struct {
	owner *plane.Isolate
	id    string
	text  string
}

type pluginHook struct {
	owner *plane.Isolate
	call  plane.Hook
}

type runningPluginScope struct {
	scope Scope
	ctx   context.Context
}

func (k *Kernel) StartPlugins(ctx context.Context) []Update {
	var notices []Update
	s := Scope{
		Session: Session{CWD: k.CWD}, Config: k.Config,
		Emit: func(u Update) {
			notices = append(notices, u)
			k.publish(nil, u)
		},
	}
	k.loadPlugins(ctx, &s)
	return notices
}

// Loading and unloading happen outside a task. No invocation may borrow
// another session's host, or keep the registry locked indefinitely.
func (set *pluginSet) notifyPlugins(event string) {
	hooks := set.base.hookSnapshot(event)
	if len(hooks) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	detached := func(string, wire.Object) (plane.HostOperation, error) {
		return nil, errors.New("no active session during " + event)
	}
	for _, hook := range hooks {
		if ctx.Err() != nil {
			break
		}
		_, _, err := hook.call(ctx, detached, wire.Object{"event": event, "name": hook.owner.Name}, plane.HookCallbacks{})
		if err != nil {
			set.base.Update(Update{Kind: "notice", Text: event + ": " + firstLine(Redact(err.Error()), 200), IsError: true})
		}
	}
}

func (set *pluginSet) close() {
	set.timersEnabled.Store(false)
	set.notifyPlugins("plugin_unload")
	for _, p := range slices.Backward(set.snapshot()) {
		p.Close()
	}
}

func (set *pluginSet) startTimers() {
	set.timersEnabled.Store(true)
	// A timer can already be due by the time the last plugin loads.
	if len(set.snapshot()) != 0 {
		set.scheduler.Wake()
	}
}

func (set *pluginSet) snapshot() []*plane.Isolate {
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	return slices.Clone(set.plugins)
}

func (set *pluginSet) livePlugins() []*plane.Isolate {
	return slices.DeleteFunc(set.snapshot(), func(p *plane.Isolate) bool { return !p.PluginAlive() })
}

func (set *pluginSet) config(p *plane.Isolate) PluginConfig {
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	return set.configs[p]
}

func (set *pluginSet) add(p *plane.Isolate, cfg PluginConfig) {
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	set.plugins = append(set.plugins, p)
	set.configs[p] = cfg
}

func (set *pluginSet) remove(p *plane.Isolate, s Scope) {
	set.registryMu.Lock()
	set.plugins = slices.DeleteFunc(set.plugins, func(old *plane.Isolate) bool { return old == p })
	delete(set.configs, p)
	maps.DeleteFunc(set.toolOwners, func(_ string, owner *plane.Isolate) bool { return owner == p })
	maps.DeleteFunc(set.commands, func(_ string, entry registeredCommand) bool { return entry.owner == p })
	set.prompts = slices.DeleteFunc(set.prompts, func(prompt pluginPrompt) bool { return prompt.owner == p })
	for event, hooks := range set.hooks {
		set.hooks[event] = slices.DeleteFunc(hooks, func(hook pluginHook) bool { return hook.owner == p })
	}
	profileCount := len(set.profiles)
	set.profiles = slices.DeleteFunc(set.profiles, func(entry registeredAgentProfile) bool { return entry.owner == p })
	profilesRemoved := len(set.profiles) != profileCount
	set.registryMu.Unlock()
	if profilesRemoved {
		set.reloadAgentProfiles(s)
	}
}

func (k *Kernel) closePlugins() {
	k.pluginsMu.Lock()
	set := k.pluginSet.Swap(nil)
	k.pluginsMu.Unlock()
	if set != nil {
		set.close()
	}
}

func (k *Kernel) loadPlugins(ctx context.Context, s *Scope) {
	if ctx.Err() != nil {
		return
	}
	k.pluginsMu.Lock()
	defer k.pluginsMu.Unlock()
	if k.ctx.Err() != nil {
		return
	}
	set := k.pluginSet.Load()
	if set == nil || slices.ContainsFunc(set.snapshot(), func(p *plane.Isolate) bool { return !p.PluginAlive() }) {
		lastHandle := 0
		if set != nil {
			lastHandle = set.nextHandle
			set.timersEnabled.Store(false)
		}
		replacement := k.loadPluginSet(ctx, k.Config, s.Update, lastHandle, false)
		k.pluginSet.Store(replacement)
		if set != nil {
			set.close()
		}
		replacement.startTimers()
	}
	s.livePlugins = &k.pluginSet
}

func (k *Kernel) runPendingPluginTimers(ctx context.Context) {
	if k.notificationSchedule != NotificationsDuringTurns {
		return
	}
	k.pluginsMu.Lock()
	set := k.pluginSet.Load()
	k.pluginsMu.Unlock()
	if set != nil && len(set.snapshot()) != 0 {
		set.scheduler.RunTimers(ctx)
	}
}

func (k *Kernel) wakeDaemonPluginTimers() {
	if k.notificationSchedule != NotificationsContinuous {
		return
	}
	if set := k.pluginSet.Load(); set != nil && set.timersEnabled.Load() && len(set.snapshot()) != 0 {
		set.scheduler.Wake()
	}
}

type pluginFile struct {
	path     string
	explicit bool
	project  bool
}

func (f pluginFile) enabled(cfg PluginConfig) bool {
	return f.explicit || cfg.Enabled == nil || *cfg.Enabled
}

func (k *Kernel) pluginFiles(cwd string) []pluginFile {
	var files []pluginFile
	workspace := k.Config.workspaceDirectory(cwd, k.Config.startupWorkspace(cwd))
	for i, dir := range []string{joinPathSpelling(k.Config.env.configDir(), "plugins"), joinPathSpelling(workspace, filepath.Join(".ada", "plugins"))} {
		if i == 1 && !k.Config.trustedProject(cwd) {
			continue
		}
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".js") {
				files = append(files, pluginFile{path: joinPathSpelling(dir, entry.Name()), project: i == 1})
			}
		}
	}
	for _, path := range k.PluginPaths {
		resolved, err := ResolvePath(cwd, path)
		if err != nil {
			resolved = AbsoluteFilePath(cwd, path)
		}
		files = append(files, pluginFile{path: resolved, explicit: true})
	}
	return files
}

func (k *Kernel) loadPluginSet(ctx context.Context, cfg Config, emit func(Update), lastHandle int, reportLibraryErrors bool) *pluginSet {
	s := Scope{Session: Session{CWD: k.CWD}, Config: cfg, Emit: emit, replay: k.llm.replay != nil}
	var report func(Update)
	if reportLibraryErrors {
		report = s.Update
	}
	profiles := s.loadAgentProfiles(report)
	commands := s.loadFileCommands(report)
	skills := discoverSkills(s.Session.CWD, s.Config, report).skills
	set := &pluginSet{
		configs:    map[*plane.Isolate]PluginConfig{},
		commands:   make(map[string]registeredCommand, len(commands)),
		skills:     skills,
		profiles:   profiles,
		nextHandle: lastHandle,
		memoryMB:   max(s.Config.PluginMemory, 1),
		toolOwners: map[string]*plane.Isolate{},
		hooks:      map[string][]pluginHook{},
	}
	var poll func(bool) time.Duration
	if k.notificationSchedule == NotificationsContinuous {
		poll = k.pluginTimerPollInterval
	}
	set.scheduler = plane.NewPluginScheduler(set.snapshot, poll)
	for _, command := range commands {
		set.commands[command.Name] = registeredCommand{command: command}
	}
	set.base = Scope{
		Session: s.Session, Config: s.Config, replay: s.replay,
		livePermissionMode: k.currentPermissionMode,
		Emit:               func(u Update) { k.publish(nil, u) },
		pluginSnapshot:     set,
		state:              &scopeState{tools: map[string]wire.Tool{}},
	}
	_, _ = k.mcpConfig.forProject(k.CWD)
	// Registration runs outside a session, where only user MCP servers are visible.
	for _, server := range k.mcpConfig.user {
		set.mcpNames = append(set.mcpNames, server.name)
	}
	if k.DisablePlugins {
		return set
	}
	for _, file := range k.pluginFiles(k.CWD) {
		name := plane.PluginName(file.path)
		cfg := s.Config.Plugins[name]
		if file.project {
			grants := s.Config.Plugins["project:"+name]
			cfg.Net, cfg.Secrets = grants.Net, grants.Secrets
		}
		if !file.enabled(cfg) {
			continue
		}
		cfg.name = name
		if file.explicit {
			cfg.Enabled = new(true)
		}
		if err := k.loadPlugin(ctx, s, set, file.path, cfg); err != nil {
			set.failed++
			s.Update(Update{Kind: "error", Text: Redact(err.Error()), IsError: true})
		}
	}
	set.notifyPlugins("plugin_load")
	return set
}

func (k *Kernel) listPlugins(s Scope, out io.Writer) {
	const empty = "no plugins loaded (put .js files in .ada/plugins or pass --plugin)"
	set := s.pluginSet()
	if set == nil {
		fmt.Fprintln(out, empty)
		return
	}
	var rows strings.Builder
	for _, file := range k.pluginFiles(k.CWD) {
		name := plane.PluginName(file.path)
		if !file.enabled(k.Config.Plugins[name]) {
			fmt.Fprintf(&rows, "  -  %-18s disabled (plugins.%s.enabled)  %s\n", name, name, file.path)
		}
	}
	type registrations struct{ tools, hooks, prompts int }
	set.registryMu.Lock()
	counts := make(map[*plane.Isolate]*registrations, len(set.plugins))
	for _, p := range set.plugins {
		counts[p] = &registrations{}
	}
	for _, owner := range set.toolOwners {
		counts[owner].tools++
	}
	for _, registered := range set.hooks {
		for _, hook := range registered {
			counts[hook.owner].hooks++
		}
	}
	for _, prompt := range set.prompts {
		counts[prompt.owner].prompts++
	}
	for _, p := range set.plugins {
		n := counts[p]
		used, peak := p.PluginHeap()
		fmt.Fprintf(&rows, "  #%d %-18s sha %s  %d tools, %d hooks, %d prompts  heap ~%d KiB (peak ~%d / cap %d MiB)  %s\n",
			p.LoadHandle, p.Name, p.SourceHash, n.tools, n.hooks, n.prompts, used/1024, peak/1024, set.memoryMB, p.Path)
	}
	set.registryMu.Unlock()
	if rows.Len() == 0 {
		fmt.Fprintln(out, empty)
	} else {
		io.WriteString(out, rows.String())
	}
}

func (k *Kernel) ReloadPlugins(ctx context.Context, id string, out io.Writer) error {
	return k.ReloadPluginsWithConfig(ctx, id, k.Config, out)
}

// ReloadPluginsWithConfig loads the library with the client's current settings.
// With no writer, the reload summary is delivered through the update stream.
func (k *Kernel) ReloadPluginsWithConfig(ctx context.Context, id string, cfg Config, out io.Writer) error {
	if id != "" {
		if _, err := k.Store.Session(id); err != nil {
			return err
		}
	}
	k.pluginsMu.Lock()
	defer k.pluginsMu.Unlock()
	if k.ctx.Err() != nil {
		return k.ctx.Err()
	}
	previous := k.pluginSet.Load()
	unloaded, lastHandle := 0, 0
	if previous != nil {
		unloaded = len(previous.snapshot())
		lastHandle = previous.nextHandle
		// Stop old timers immediately. Pending calls still need the new
		// registry published before unloading releases them.
		previous.timersEnabled.Store(false)
	}
	emit := func(u Update) {
		k.publish(nil, u)
		if out != nil && u.IsError {
			fmt.Fprintln(out, "error:", u.Text)
		}
	}
	set := k.loadPluginSet(ctx, cfg, emit, lastHandle, true)
	k.pluginSet.Store(set)
	defer set.startTimers()
	if previous != nil {
		defer previous.close()
	}
	plugins := set.snapshot()
	summary := fmt.Sprintf("reloaded plugins: %d unloaded, %d loaded", unloaded, len(plugins))
	if set.failed > 0 {
		summary += fmt.Sprintf(", %d failed", set.failed)
	}
	if out == nil {
		emit(Update{Kind: "notice", Text: summary})
	} else {
		fmt.Fprintf(out, "[%s]\n", summary)
	}
	if id != "" {
		_, err := k.Store.Append(ctx, id, "plugin_reload", pluginInfo(plugins), 0, 0, false)
		return err
	}
	return nil
}

func (k *Kernel) announcePlugins(ctx context.Context, s Scope) {
	plugins := s.plugins()
	if s.replay || len(plugins) == 0 {
		return
	}
	k.mu.Lock()
	_, announced := k.pluginsAnnounced[s.Session.ID]
	k.pluginsAnnounced[s.Session.ID] = struct{}{}
	k.mu.Unlock()
	if announced {
		return
	}
	if _, err := k.Store.Append(ctx, s.Session.ID, "plugin_load", pluginInfo(plugins), 0, 0, false); err != nil {
		k.mu.Lock()
		delete(k.pluginsAnnounced, s.Session.ID)
		k.mu.Unlock()
		s.Update(Update{Kind: "notice", Text: Redact(err.Error()), IsError: true})
	}
}

func pluginInfo(plugins []*plane.Isolate) wire.Object {
	info := make([]wire.Object, 0, len(plugins))
	for _, p := range plugins {
		info = append(info, wire.Object{"name": p.Name, "sha": p.SourceHash})
	}
	return wire.Object{"plugins": info}
}

func (k *Kernel) loadPlugin(ctx context.Context, s Scope, set *pluginSet, path string, cfg PluginConfig) error {
	const maxPluginBytes = (16 << 20) - 1
	contents, err := readFileLimited(path, maxPluginBytes)
	if err != nil {
		return FileError("read plugin", path, err)
	}
	set.nextHandle++
	p, err := plane.NewIsolate(set.memoryMB)
	if err != nil {
		return fmt.Errorf("plugin %s failed to load: %s", cfg.name, firstLine(err.Error(), 300))
	}
	p.LoadHandle = set.nextHandle
	secretNames := map[string]bool{}
	for name := range cfg.Secrets {
		secretNames[name] = true
	}
	hash := sha256.Sum256(contents)
	p.SourceHash = fmt.Sprintf("%x", hash[:8])
	cwd := s.Session.CWD
	if s.Config.launchWorkspace != nil {
		cwd = *s.Config.launchWorkspace
	}
	config := plane.PluginConfig{
		Version: "ada/" + Version,
		CWD:     cwd,
		Model:   s.Config.Model,
		Mode:    s.Config.PermissionMode,
		Options: cfg.Options,
		Log: func(text string) {
			set.base.Update(Update{Kind: "notice", Text: Redact(cfg.name + ": " + text)})
		},
		ReserveTool: func(name string) bool {
			return set.reserveTool(name, p)
		},
		RegisterPrompt: func(id, text string) {
			set.registerPrompt(p, id, text)
		},
		RegisterCommand: func(spec wire.Object) {
			set.registerCommand(p, spec)
		},
		RegisterAgent: func(profile plane.AgentProfile) {
			set.registerAgentProfile(p, profile)
		},
		RegisterHook: func(event string, hook plane.Hook) {
			set.registryMu.Lock()
			defer set.registryMu.Unlock()
			set.hooks[event] = append(set.hooks[event], pluginHook{owner: p, call: hook})
		},
		OnStart: func() { set.add(p, cfg) },
	}
	config.CanRunTimer = func() bool {
		if !set.timersEnabled.Load() {
			return false
		}
		if k.notificationSchedule != NotificationsDuringTurns {
			return true
		}
		k.mu.Lock()
		defer k.mu.Unlock()
		return k.turnUpdatesReadyLocked(turnTimersReady)
	}
	config.TimerPollInterval = k.pluginTimerPollInterval
	config.Scheduler = set.scheduler
	config.TrackPendingWork = k.notificationSchedule == NotificationsContinuous
	if k.notificationSchedule != NotificationsContinuous {
		config.HostReady = k.notificationWorkReady
	}
	if k.reportTerminalStalls {
		config.Idle = k.checkTerminalStall
	}
	if err = p.InitPlugin(path, string(contents), config, secretNames, ctx, k.pluginHost(set.base, p, cfg), func(err error) {
		k.publish(nil, Update{Kind: "notice", Text: "Plugin " + cfg.name + ": " + Redact(err.Error()), IsError: true})
	}); err != nil {
		p.Close()
		set.remove(p, s)
		return fmt.Errorf("plugin %s failed to load: %s", cfg.name, firstLine(err.Error(), 300))
	}
	return nil
}

func (k *Kernel) pluginTimerPollInterval(hasTimeout bool) time.Duration {
	// A daemon wakes at the next interval deadline when nothing else can run.
	const poll = 50 * time.Millisecond
	if k.notificationSchedule == NotificationsDuringTurns || hasTimeout {
		return poll
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.activeTurnWork != 0 || len(k.agentQueue) != 0 || k.notificationWork != 0 {
		return poll
	}
	if set := k.pluginSet.Load(); set != nil {
		for _, plugin := range set.snapshot() {
			if plugin.PluginHasPendingWork() {
				return poll
			}
		}
	}
	return 0
}

func (set *pluginSet) reserveTool(name string, owner *plane.Isolate) bool {
	if isMCPResourceTool(name) {
		if len(set.mcpNames) != 0 {
			return false
		}
	} else if builtinTool(name) {
		return false
	}
	if server, tool, ok := splitMCPName(name); ok && tool != "" && slices.Contains(set.mcpNames, server) {
		return false
	}
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	if set.toolOwners[name] != nil {
		return false
	}
	set.toolOwners[name] = owner
	return true
}

func (set *pluginSet) registerPrompt(owner *plane.Isolate, id, text string) {
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	for i, p := range set.prompts {
		if p.owner == owner && p.id == id {
			set.prompts[i].text = text
			return
		}
	}
	set.prompts = append(set.prompts, pluginPrompt{owner, id, text})
}

func (set *pluginSet) appendPrompts(b *strings.Builder) {
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	for _, p := range set.prompts {
		if p.owner.PluginAlive() {
			b.WriteString("\n\n")
			b.WriteString(p.text)
		}
	}
}

func builtinTool(name string) bool {
	_, ok := official().byName[name]
	return ok
}

func isMCPResourceTool(name string) bool {
	return name == "list_mcp_resources" || name == "read_mcp_resource"
}

func (k *Kernel) plugin(s Scope, name string) *plane.Isolate {
	p := k.pluginOwner(s, name)
	if p != nil && p.PluginAlive() {
		return p
	}
	return nil
}

func (k *Kernel) pluginOwner(s Scope, name string) *plane.Isolate {
	if isMCPResourceTool(name) && len(k.scopeMCPServers(s)) != 0 {
		return nil
	}
	set := s.pluginSet()
	if set == nil {
		return nil
	}
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	return set.toolOwners[name]
}

func (k *Kernel) beforeTool(ctx context.Context, s Scope, b *wire.Block, input any) (ToolResult, bool) {
	b.SetToolInput(input)
	result := k.runHooks(ctx, s, "before_tool", wire.Object{
		"name": b.Name, "input": input, "origin": s.toolOrigin(),
		"agent": s.Session.Agent, "depth": s.turnDepth(), "parent_session_id": s.Session.ParentSession,
	})
	if reason := wire.Str(result["deny"]); reason != "" {
		if !strings.HasPrefix(reason, "before_tool hook failed") {
			reason = "blocked by hook policy: " + reason
		}
		return toolRejected("permission denied: " + reason), true
	}
	if replacement := wire.Obj(result["input"]); replacement != nil {
		b.SetToolInput(replacement)
	}
	return ToolResult{}, false
}

func (k *Kernel) afterTool(ctx context.Context, s Scope, b wire.Block, r ToolResult) ToolResult {
	answer := k.runHooks(ctx, s, "after_tool", wire.Object{
		"name": b.Name, "input": b.Input, "content": truncateMiddle(r.Content, 64<<10), "is_error": r.IsError,
		"origin": s.toolOrigin(), "agent": s.Session.Agent,
	})
	if text, ok := answer["content"].(string); ok {
		r.structured = r.structured && r.Content == text
		r.Content = text
	}
	if extra := wire.Str(answer["append"]); extra != "" {
		r.structured = false
		r.Content += "\n[after_tool hook]\n" + extra
	}
	return r
}

func (k *Kernel) beforeModel(ctx context.Context, s Scope, req *wire.Request, order *modelHookOrder) {
	payload := wire.Object{"session_id": s.Session.ID, "messages": req.Messages}
	ran, err := k.pluginHooks(ctx, s, "before_model", payload, nil, order)
	if err != nil {
		s.Update(Update{Kind: "notice", Text: "before_model hook failed (" + firstLine(Redact(err.Error()), 200) + "); using the unmodified context"})
	} else if value, ok := payload["messages"].([]any); ok && len(value) > 0 {
		if changed, err := wire.DecodePluginMessages(value); err == nil {
			req.Messages = changed
			if s.replay {
				req.ReplayMessages = value
			}
		}
	}
	if ran {
		s = s.withPluginSnapshot()
		req.System = k.systemPrompt(s)
		req.Tools = k.tools(ctx, s)
	}
}

func (k *Kernel) codeMode(ctx context.Context, s Scope, code string) ToolResult {
	if strings.Trim(code, " \t\r\n") == "" {
		return failure(errors.New("code is required"))
	}
	if err := k.authorizeMeta(ctx, s, "codemode", code); err != nil {
		return failure(err)
	}
	iso, err := plane.NewIsolate(max(s.Config.CodemodeMemory, 1))
	if err != nil {
		return failure(err)
	}
	defer iso.Close()
	timeout := time.Duration(max(s.Config.CodemodeTimeout, 1)) * time.Millisecond
	out, err := iso.CodeWithNotice(ctx, code, timeout, k.pluginHost(s, nil, PluginConfig{}), func(text string) {
		s.Update(Update{Kind: "notice", Text: Redact(text), IsError: true})
	})
	return ToolResult{Content: out.Format(err), IsError: err != nil}
}

func shortDuration(ms int) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", max(ms, 0))
	}
	if ms < 10_000 {
		return FormatDecimal(float64(ms)/1000, 1) + "s"
	}
	if ms < 60_000 {
		return fmt.Sprintf("%ds", ms/1000)
	}
	hours, minutes, seconds := ms/3_600_000, ms/60_000%60, ms/1000%60
	if hours > 0 {
		if minutes == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh %dm", hours, minutes)
	}
	if seconds == 0 {
		return fmt.Sprintf("%dm", minutes)
	}
	return fmt.Sprintf("%dm %ds", minutes, seconds)
}

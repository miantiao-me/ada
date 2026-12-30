package ada

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

type AgentProfile = plane.AgentProfile

func effectiveContent(blocks []wire.Block) []wire.Block {
	lastFallback := -1
	for i, b := range blocks {
		if b.Type == "fallback" {
			lastFallback = i
		}
	}
	if lastFallback < 0 {
		return blocks
	}
	active := make([]wire.Block, 0, len(blocks))
	for i, b := range blocks {
		if i < lastFallback {
			switch b.Type {
			case "thinking", "redacted_thinking", "tool_use", "server_tool_use":
				continue
			}
		}
		active = append(active, b)
	}
	return active
}

type historyBuilder struct {
	messages      []wire.Message
	pending       []pendingCall
	searchHistory bool
	reads         map[string]visibleRead
	additions     []string
	announced     map[string]bool
}

func (b *historyBuilder) flushPending() {
	if len(b.pending) == 0 {
		return
	}
	blocks := make([]wire.Block, 0, len(b.pending))
	for _, call := range b.pending {
		blocks = append(blocks, wire.Block{Type: "tool_result", ToolID: call.id, IsError: true,
			Content: "no result was recorded for this call (interrupted). The outcome is unknown. Verify side effects before retrying."})
	}
	b.pending = nil
	b.messages = appendUser(b.messages, blocks...)
}

func (b *historyBuilder) flushAdditions() {
	var fresh []string
	for _, name := range b.additions {
		if !b.announced[name] {
			b.announced[name] = true
			fresh = append(fresh, name)
		}
	}
	b.additions = nil
	if len(fresh) > 0 {
		b.flushPending()
		b.messages = append(b.messages, wire.Message{Role: "system", ToolAdditions: fresh})
	}
}

func (b *historyBuilder) assistant(source string, blocks []wire.Block) {
	blocks = effectiveContent(blocks)
	if len(blocks) == 0 {
		return
	}
	b.flushPending()
	b.flushAdditions()
	b.messages = appendAssistant(b.messages, source, blocks)
	for _, block := range blocks {
		if block.Type == "tool_use" {
			call := pendingCall{id: block.ID}
			if block.Name == "read" && wire.Str(block.Input["path"]) != "" {
				call.readKey = wire.JSON(block.Input)
			}
			b.pending = append(b.pending, call)
		}
	}
}

type pendingCall struct {
	id, readKey string
}

type visibleRead struct {
	content, eventID string
	older            bool
}

func (b *historyBuilder) toolResult(block wire.Block, eventID string, older bool) {
	index := slices.IndexFunc(b.pending, func(call pendingCall) bool { return call.id == block.ToolID })
	if index < 0 {
		return
	}
	call := b.pending[index]
	b.pending = slices.Delete(b.pending, index, index+1)
	if eventID != "" && len(block.Images)+len(block.Attachments) == 0 {
		block.Content = b.previewResult(call.readKey, block, eventID, older && b.searchHistory)
	}
	b.messages = appendUser(b.messages, block)
}

func (b *historyBuilder) previewResult(key string, block wire.Block, eventID string, older bool) string {
	text := block.Content
	if key != "" {
		prev := b.reads[key]
		switch {
		case block.IsError || len(text) < 512 || !strings.HasSuffix(text, taintClose):
			delete(b.reads, key)
		case prev.older == older && prev.content == text:
			note := "Same page as the earlier read of this range."
			if b.searchHistory {
				note += " history_search id=" + prev.eventID
			}
			return taint("read", note)
		default:
			b.reads[key] = visibleRead{text, eventID, older}
		}
	}
	if older {
		// Keep data inside its original frame and preserve saved paths and status notes.
		open, body, close := splitTaint(text)
		if close != "" && len(body) > 1024 {
			return open + truncateMiddle(body, 448) + close + "\n[ada] history_search id=" + eventID
		}
	}
	return text
}

func (b *historyBuilder) user(blocks []wire.Block) {
	var prompt []wire.Block
	for _, block := range blocks {
		if block.Type == "tool_result" {
			b.toolResult(block, "", false)
		} else {
			prompt = append(prompt, block)
		}
	}
	if len(prompt) > 0 {
		b.flushPending()
		b.messages = appendUser(b.messages, prompt...)
	}
}

func history(path []Event) []wire.Message {
	return buildHistory(path, true, 0)
}

func (s Scope) canUseTools(model ModelSpec) bool {
	return !model.NoTools && (!s.codeOnly() || s.canOfferTool("codemode"))
}

func (s Scope) canSearchHistory(model ModelSpec) bool {
	return s.canUseTools(model) && s.canOfferTool("history_search")
}

func buildHistory(path []Event, searchHistory bool, window int) []wire.Message {
	b := historyBuilder{messages: []wire.Message{}, announced: map[string]bool{}, searchHistory: searchHistory, reads: map[string]visibleRead{}}
	start, previous, summary := visibleContext(path)
	if previous >= 0 {
		if len(summary.Messages) != 0 {
			for _, message := range summary.Messages {
				switch message.Role {
				case "assistant":
					b.assistant(message.Source, message.Content)
				case "user":
					b.user(message.Content)
				case "system":
					if len(message.ToolAdditions) > 0 {
						b.additions = append(b.additions, message.ToolAdditions...)
					} else {
						b.flushPending()
						b.messages = append(b.messages, message)
					}
				}
			}
		} else {
			if searchHistory && len(summary.References) > 0 {
				summary.Summary += "\nOriginal user events (history_search by id): " + strings.Join(summary.References, ", ")
			}
			if searchHistory && len(summary.ToolReferences) > 0 {
				summary.Summary += "\nTool results (history_search by id): " + strings.Join(summary.ToolReferences, ", ")
			}
			b.user([]wire.Block{compactedSummary(summary.Summary, summary.Users, summary.Files.Modified, summary.Files.Read)})
			b.additions = carriedTools(path, start, previous)
		}
	}
	// Recovery claims and child progress can arrive before the pending results.
	// Keep the results next to their calls before adding any intervening text.
	var deferred []wire.Block
	reportLimit := 0
	recent := recentHistoryStart(path[start:])
	for i, e := range path[start:] {
		switch e.Kind {
		case "tool_result":
			if result, ok := decodeStoredToolResult(e.Payload); ok && !result.Nested {
				b.toolResult(result.message(), e.ID, i < recent)
				if len(b.pending) == 0 && len(deferred) > 0 {
					b.user(deferred)
					deferred = nil
				}
			}
			continue
		case "tools_activated":
			b.additions = append(b.additions, storedToolActivations(e.Payload)...)
			continue
		case "user", "steer", "context", "assistant", "agent_report":
		default:
			continue
		}
		var v wire.Object
		if !decodeStoredEvent(e.Payload, &v) || v == nil {
			continue
		}
		switch e.Kind {
		case "user", "steer", "context":
			if len(deferred) > 0 || e.Kind == "user" && v["retry_calls"] != nil && len(b.pending) > 0 {
				deferred = append(deferred, promptBlocks(v)...)
			} else {
				b.user(promptBlocks(v))
			}
		case "assistant":
			reportLimit = 0
			if len(deferred) > 0 {
				b.user(deferred)
				deferred = nil
			}
			if v["stop_reason"] == "refusal" {
				continue
			}
			source := wire.Str(v["src"])
			b.assistant(source, decodeStoredBlocks([]byte(wire.JSON(v["content"]))))
		case "agent_report":
			if searchHistory && reportLimit == 0 {
				reportLimit = reportPreviewBytes(path[start+i:], window)
			}
			report := agentReportBlock(v, e.ID, reportLimit)
			if len(b.pending) > 0 {
				deferred = append(deferred, report)
			} else {
				b.user([]wire.Block{report})
			}
		}
	}
	b.user(deferred)
	b.flushPending()
	b.flushAdditions()
	return b.messages
}

func (k *Kernel) systemPrompt(scope Scope) string {
	text := k.basePrompt(scope)
	if scope.Depth == 0 && !scope.reportTurn && scope.task != nil && len(scope.task.options.Schema) != 0 {
		text += "\nYour final answer must contain only JSON matching this schema.\n" + string(scope.task.options.Schema)
	}
	return text
}

func (k *Kernel) basePrompt(scope Scope) string {
	s := scope.promptScope()
	depth := s.turnDepth()
	var b strings.Builder
	if depth == 0 && s.minimalPrompt && len(s.AllowedTools) == 0 {
		return cmp.Or(s.Instructions, "You are Ada.")
	}
	mode := s.permissionMode()
	canUseTools := s.canUseTools(modelSettings(s.Config, s.Config.Model))
	if depth > 0 {
		b.WriteString(instructions.Delegate)
	} else if canUseTools && mode != "read-only" && s.canOfferTool("write") && s.canOfferTool("edit") {
		b.WriteString(instructions.Workspace)
	} else {
		b.WriteString(instructions.Assistant)
	}
	b.WriteString("\n\n" + taintPolicy)
	if canUseTools && s.codeOnly() {
		b.WriteString("\n\n" + instructions.Code)
	}

	start := time.Now()
	if s.Session.Created > 0 {
		start = time.Unix(0, s.Session.Created)
	}
	platform := runtime.GOOS
	if name := (map[string]string{"linux": "Linux", "darwin": "Darwin", "windows": "Windows"})[platform]; name != "" {
		platform = name
	}
	sandbox, network := "off", "off"
	if s.Config.Network {
		network = "on"
	}
	if enabled, _ := s.Config.sandboxPolicy(); enabled {
		sandbox = SandboxDescription()
	}
	fmt.Fprintf(&b, "\n\n<env>\ncwd: %s\nplatform: %s\ndate: %s\nsandbox: %s, network %s\n",
		s.workspacePath(), platform, start.UTC().Format(time.DateOnly), sandbox, network)
	if depth > 0 || mode == "read-only" {
		fmt.Fprintf(&b, "permissions: %s", mode)
		if s.readOnlyShell() {
			b.WriteString(" (shell commands run in an OS sandbox with no write access)")
		}
		b.WriteByte('\n')
	}
	_, _, shell := s.Config.env.shellLine("")
	if runtime.GOOS == "windows" || shell != "bash" {
		fmt.Fprintf(&b, "shell: %s\n", shell)
	}
	if roots := s.Config.configuredWriteRoots(); len(roots) > 0 {
		fmt.Fprintf(&b, "additional workspaces: %s\n", wire.JSON(roots))
	}
	fmt.Fprintf(&b, "limits: max_steps=%d", s.Config.MaxSteps)
	if s.task != nil && s.task.options.TimeoutMS > 0 {
		fmt.Fprintf(&b, ", task_timeout=%s", time.Duration(s.task.options.TimeoutMS)*time.Millisecond)
	}
	if s.Config.BudgetUSD > 0 {
		fmt.Fprintf(&b, ", budget=$%.2f", s.Config.BudgetUSD)
	}
	b.WriteString("\n</env>")

	const instructions = "AGENTS.md"
	userInstructions := joinPathSpelling(s.Config.env.configDir(), instructions)
	for _, file := range []struct{ path, source string }{
		{userInstructions, userInstructions},
		{joinPathSpelling(s.workspacePath(), instructions), joinPathSpelling(s.workspaceDirectory(), instructions)},
	} {
		if info, err := os.Stat(file.source); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if text, err := readFileLimited(file.source, promptMarkdownLimit); err == nil {
			fmt.Fprintf(&b, "\n\n<agents-md path=\"%s\">\n%s\n</agents-md>", file.path, text)
		}
	}
	scope = scope.withPluginSnapshot()
	if canUseTools && s.canOfferTool("read") {
		s.Config.env.writeSkillPrompt(&b, s.workspacePath(), scope.skills())
	}
	if set := scope.pluginSnapshot; set != nil {
		set.appendPrompts(&b)
	}
	if s.Instructions != "" {
		fmt.Fprintf(&b, "\n\n<agent-profile name=\"%s\">\n%s\n</agent-profile>", cmp.Or(s.profileName, s.Session.Agent), s.Instructions)
	}
	return b.String()
}

type promptInstructions struct{ Workspace, Delegate, Assistant, Code string }

var builtinProfiles, instructions = func() ([]AgentProfile, promptInstructions) {
	var cfg struct {
		Profiles     []AgentProfile
		Instructions promptInstructions
	}
	plugins.Load("profiles.json", &cfg)
	for i := range cfg.Profiles {
		p := &cfg.Profiles[i]
		p.Source, p.Context, p.Network = "builtin", "fresh", true
	}
	return cfg.Profiles, cfg.Instructions
}()

type registeredAgentProfile struct {
	AgentProfile
	owner *plane.Isolate
}

func putAgentProfile(list []registeredAgentProfile, profile registeredAgentProfile) []registeredAgentProfile {
	if i := slices.IndexFunc(list, func(item registeredAgentProfile) bool { return item.Name == profile.Name }); i >= 0 {
		list[i] = profile
		return list
	}
	return append(list, profile)
}

func (s Scope) loadAgentProfiles(report func(Update)) []registeredAgentProfile {
	profiles := make([]registeredAgentProfile, 0, len(builtinProfiles))
	for _, profile := range builtinProfiles {
		profiles = append(profiles, registeredAgentProfile{AgentProfile: profile})
	}
	for _, root := range []string{joinPathSpelling(s.Config.env.configDir(), "agents"), joinPathSpelling(s.workspaceDirectory(), filepath.Join(".ada", "agents"))} {
		files, _ := os.ReadDir(root)
		for _, file := range files {
			name, markdown := strings.CutSuffix(file.Name(), ".md")
			if file.IsDir() || !markdown {
				continue
			}
			path := joinPathSpelling(root, file.Name())
			data, err := readFileLimited(path, promptMarkdownLimit)
			if err != nil {
				continue
			}
			profile, err := plane.ParseAgentProfile(name, string(data))
			if err != nil {
				if report != nil {
					report(Update{Kind: "error", Text: fmt.Sprintf("agent profile %s: %s", path, err), IsError: true})
				}
				continue
			}
			profile.Source = path
			profiles = putAgentProfile(profiles, registeredAgentProfile{AgentProfile: profile})
		}
	}
	return profiles
}

func (s Scope) agentProfiles() []AgentProfile {
	set := s.pluginSet()
	if set == nil {
		return nil
	}
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	profiles := make([]AgentProfile, 0, len(set.profiles))
	for _, entry := range set.profiles {
		if entry.owner == nil || entry.owner.PluginAlive() {
			profiles = append(profiles, entry.AgentProfile)
		}
	}
	return profiles
}

func (set *pluginSet) registerAgentProfile(owner *plane.Isolate, profile AgentProfile) {
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	set.profiles = putAgentProfile(set.profiles, registeredAgentProfile{AgentProfile: profile, owner: owner})
}

func (set *pluginSet) reloadAgentProfiles(s Scope) {
	profiles := s.loadAgentProfiles(s.Update)
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	for _, entry := range set.profiles {
		if entry.owner != nil {
			profiles = putAgentProfile(profiles, entry)
		}
	}
	set.profiles = profiles
}

func (k *Kernel) DescribeSession(ctx context.Context, id, command string, out io.Writer) error {
	return k.describeSession(ctx, id, command, out, false)
}

func (k *Kernel) DescribeTerminalSession(ctx context.Context, id, command string, out io.Writer) error {
	return k.describeSession(ctx, id, command, out, true)
}

func (k *Kernel) describeSession(ctx context.Context, id, command string, out io.Writer, styled bool) error {
	session := Session{CWD: k.CWD}
	if id != "" {
		var err error
		if session, err = k.Store.Session(id); err != nil {
			return err
		}
	}
	s := Scope{Session: session, Config: k.sessionConfig(session.CWD), replay: k.llm.replay != nil, state: &scopeState{tools: map[string]wire.Tool{}}}
	if command == "agents" {
		s.Emit = func(u Update) {
			if u.IsError {
				fmt.Fprintln(out, "error:", u.Text)
			}
		}
	}
	k.loadPlugins(ctx, &s)
	accent, dim, reset := "", "", ""
	if styled {
		accent, dim, reset = "\x1b[36m", "\x1b[2m", "\x1b[0m"
	}
	switch command {
	case "agents":
		fmt.Fprintln(out, "agent types:")
		for _, profile := range s.agentProfiles() {
			fmt.Fprintf(out, "  %-12s %s  %s(%s)%s\n", profile.Name, firstLine(profile.Description, 70), dim, profile.Source, reset)
		}
		if id != "" {
			rows, err := k.Store.Children(session.ID)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				fmt.Fprintln(out, "no sub-agents in this session yet")
			} else {
				fmt.Fprintln(out, "this session's sub-agents:")
				for _, child := range rows {
					padding := strings.Repeat(" ", max(0, 10-len(child.Agent)))
					fmt.Fprintf(out, "  %s  %s%s %-8s %s\n", child.ID, child.Agent, padding, k.agentState(child.ID), firstLine(child.Title, 60))
				}
			}
		}
	case "plugins":
		k.listPlugins(s, out)
	case "skills":
		skills := s.skills()
		if len(skills) == 0 {
			fmt.Fprintln(out, "no skills installed (add folders with a SKILL.md to .ada/skills or ~/.config/ada/skills)")
		}
		for _, skill := range skills {
			fmt.Fprintf(out, "  %s%s%s  %s\n  %s%s%s\n", accent, skill.Name, reset, firstLine(skill.Description, 120), dim, skill.Path, reset)
		}
	case "tools":
		if err := s.applyProfile(s.Config.Task.Profile); err != nil {
			return err
		}
		if id != "" {
			events, err := k.Store.Events(id, true)
			if err != nil {
				return err
			}
			k.restoreTools(s, events)
		}
		for _, t := range k.tools(ctx, s) {
			fmt.Fprintf(out, "  %-28s %s\n", t.Name, firstLine(t.Description, 70))
		}
	}
	return nil
}

func restrictAgent(v AgentProfile, c Config) Config {
	c.PermissionMode = stricterPermissionMode(c.PermissionMode, v.Mode)
	if c.PermissionMode == "read-only" {
		c.WriteRoots = nil
		c.Sandbox = "require"
	}
	c.Network = c.Network && v.Network
	if !c.Network {
		c.Sandbox = "require"
	}
	if v.MaxSteps > 0 {
		c.MaxSteps = v.MaxSteps
	}
	return c
}

func (s Scope) toolAllowed(name string) bool {
	if !s.enabledTool(name) {
		return false
	}
	if official().byName[name].Access.Policy == "process" && s.permissionMode() == "read-only" && !s.readOnlyShell() {
		return false
	}
	if !allowsAgentTool(s.AllowedTools, name) {
		return false
	}
	for _, limit := range s.toolLimits {
		if !allowsAgentTool(limit, name) {
			return false
		}
	}
	return true
}

func allowsAgentTool(tools []string, name string) bool {
	return tools == nil || slices.ContainsFunc(tools, func(pattern string) bool { return matchGlob(pattern, name) })
}

func (s Scope) readOnlyShell() bool {
	return s.Depth > 0 && s.permissionMode() == "read-only" && SandboxAvailable() != "none"
}

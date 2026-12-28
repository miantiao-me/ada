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
	messages  []wire.Message
	pending   []string
	additions []string
	announced map[string]bool
}

func (b *historyBuilder) flushPending() {
	if len(b.pending) == 0 {
		return
	}
	blocks := make([]wire.Block, 0, len(b.pending))
	for _, id := range b.pending {
		blocks = append(blocks, wire.Block{Type: "tool_result", ToolID: id, IsError: true,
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
			b.pending = append(b.pending, block.ID)
		}
	}
}

func (b *historyBuilder) toolResult(block wire.Block) {
	index := slices.Index(b.pending, block.ToolID)
	if index < 0 {
		return
	}
	b.pending = slices.Delete(b.pending, index, index+1)
	b.messages = appendUser(b.messages, block)
}

func (b *historyBuilder) user(blocks []wire.Block) {
	var prompt []wire.Block
	for _, block := range blocks {
		if block.Type == "tool_result" {
			b.toolResult(block)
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
	b := historyBuilder{messages: []wire.Message{}, announced: map[string]bool{}}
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
			b.user([]wire.Block{compactedSummary(summary.Summary, summary.Users, summary.Files.Modified, summary.Files.Read)})
			for _, e := range path[:start] {
				if e.Kind == "tools_activated" {
					b.additions = append(b.additions, storedToolActivations(e.Payload)...)
				}
			}
		}
	}
	for _, e := range path[start:] {
		switch e.Kind {
		case "tool_result":
			if result, ok := decodeStoredToolResult(e.Payload); ok && !result.Nested {
				b.toolResult(result.message())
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
			b.user(promptBlocks(v))
		case "assistant":
			if v["stop_reason"] == "refusal" {
				continue
			}
			source := wire.Str(v["src"])
			if model := wire.Str(v["model"]); source == "" && model != "" {
				source = "anthropic-messages|anthropic/" + model
			}
			b.assistant(source, decodeStoredBlocks([]byte(wire.JSON(v["content"]))))
		case "agent_report":
			b.user([]wire.Block{agentReportBlock(v)})
		}
	}
	b.flushPending()
	b.flushAdditions()
	return b.messages
}

const basePrompt = "You are Ada, an agent working on the user's task in a local workspace.\n" +
	"Choose tools and verification appropriate to the task. Preserve constraints and cite sources when relevant. For file changes use edit/write so edits can be reviewed and rewound. Verify code changes with focused tests. Report the result and any unresolved issues."

const subagentPrompt = "You are an Ada sub-agent: a parent agent delegated one task to you. The parent sees only your final message, not your tool calls or intermediate output, and you cannot ask it or the user questions. Work autonomously with the tools you have. Finish with a self-contained report: what you found (with file paths and line numbers), what you changed, how you verified it, and anything unresolved."

func (k *Kernel) systemPrompt(scope Scope) string {
	s := scope.promptScope()
	depth := s.turnDepth()
	var b strings.Builder
	if depth == 0 {
		b.WriteString(basePrompt)
	} else {
		b.WriteString(subagentPrompt)
	}
	b.WriteString("\n\n" + taintPolicy)
	b.WriteString("\n\nUse grep/glob to search (respects .gitignore and permissions); bash for builds, tests, git. Call tool_search to load more tools (history_search for earlier messages, web, plugin, MCP; callable next turn). Use codemode to chain calls, loop, or filter output in one step.")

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
	if depth > 0 {
		fmt.Fprintf(&b, "permissions: %s", s.permissionMode())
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
	s.Config.env.writeSkillPrompt(&b, s.workspacePath(), scope.skills())
	if set := scope.pluginSnapshot; set != nil {
		set.appendPrompts(&b)
	}
	if s.Instructions != "" {
		fmt.Fprintf(&b, "\n\n<agent-profile name=\"%s\">\n%s\n</agent-profile>", cmp.Or(s.profileName, s.Session.Agent), s.Instructions)
	}
	return b.String()
}

var builtinProfiles = []AgentProfile{
	{Name: "general", Description: "your tools and permissions (research, a focused fix, a review)", Source: "builtin", Context: "fresh", Network: true, MaxSteps: 50},
	{
		Name: "explore", Description: "read-only codebase search: where is X, how does Y work",
		Source: "builtin", Context: "fresh", Network: true, Mode: "read-only", Effort: "low", MaxSteps: 40,
		Tools:  []string{"read", "grep", "glob", "bash", "tool_search", "codemode", "web_fetch", "web_search"},
		Prompt: "You search and read; you never modify files. Use grep and glob rather than reading whole directories, and read only the parts of files you need. Quote the exact lines your conclusions rest on, with paths and line numbers.",
	},
}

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
	if name == "bash" && s.permissionMode() == "read-only" && !s.readOnlyShell() {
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
	return tools == nil || slices.ContainsFunc(tools, func(pattern string) bool { return matchToolName(pattern, name) })
}

func matchToolName(pattern, name string) bool {
	prefix, rest, wildcard := strings.Cut(pattern, "*")
	if !wildcard {
		return pattern == name
	}
	name, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	at := strings.LastIndexByte(rest, '*')
	if at < 0 {
		return strings.HasSuffix(name, rest)
	}
	name, ok = strings.CutSuffix(name, rest[at+1:])
	if !ok {
		return false
	}
	for part := range strings.SplitSeq(rest[:at], "*") {
		_, tail, found := strings.Cut(name, part)
		if !found {
			return false
		}
		name = tail
	}
	return true
}

func (s Scope) readOnlyShell() bool {
	return s.Depth > 0 && s.permissionMode() == "read-only" && SandboxAvailable() != "none"
}

package ada

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

// An argument-specific rule can only be evaluated at the actual call.
func (s Scope) canOfferTool(name string) bool {
	if !s.toolAllowed(name) {
		return false
	}
	for _, raw := range s.Config.Permissions.Deny {
		if rule, ok := parsePermissionRule(raw); ok && (rule.pattern == "" || rule.pattern == "*") && rule.matchesTool(name) {
			return false
		}
	}
	return true
}

// Discovery skips operations that cannot run in this context. Individual
// calls still go through the normal argument and permission checks.
func (k *Kernel) discoverable(s Scope, name string) bool {
	if !s.canOfferTool(name) {
		return false
	}
	if official().byName[name].Access.Writes || strings.HasPrefix(name, "mcp__") || s.host != nil && s.host.defs[name].Name != "" {
		return s.permissionMode() != "read-only"
	}
	switch name {
	case "web_search", "web_fetch":
		return s.Config.Network
	case "agent_message":
		return !s.nested && s.Session.ParentSession != ""
	case "wait_for":
		return !s.nested && s.Depth == 0 && !s.reportTurn && s.Session.ID != "" && !k.Store.ephemeral
	case "ask_user":
		return !s.nested && !s.reportTurn
	case "agent":
		return s.offersAgent()
	case "codemode", "tool_search":
		return !s.nested
	}
	return true
}

func (k *Kernel) discoveryHints(s Scope) wire.Object {
	hints := wire.Object{}
	for _, tool := range official().deferred {
		if k.discoverable(s, tool.Name) {
			hints[tool.Name] = true
		}
	}
	for _, p := range s.plugins() {
		for name, tool := range p.Tools() {
			if (tool.Deferred || s.nested) && s.canOfferTool(name) {
				hints["plugin"] = true
				break
			}
		}
	}
	if k.mcpConfig != nil {
		for _, server := range k.scopeMCPServers(s) {
			if server.Config.URL != "" && !s.Config.Network {
				continue
			}
			if s.mayDiscoverMCP(server.name) || hints["list_mcp_resources"] == true || hints["read_mcp_resource"] == true {
				hints["mcp"] = true
				break
			}
		}
	}
	return hints
}

func (k *Kernel) searchTools(ctx context.Context, s Scope, input wire.Object) ToolResult {
	s = s.withPluginSnapshot()
	name := wire.Str(input["query"])
	query := ASCIILower(name)
	code := s.toolOrigin() == "codemode"
	describe := code && input["describe"] == true
	if describe && !k.discoverable(s, name) {
		return unavailableTool(name, s.Session.Agent)
	}
	available := append([]wire.Tool{}, official().deferred...)
	if code {
		available = append(available, official().eager...)
		if s.host != nil {
			for _, t := range s.host.defs {
				available = append(available, t)
			}
		}
	}
	servers := k.scopeMCPServers(s)
	if len(servers) == 0 {
		available = slices.DeleteFunc(available, func(t wire.Tool) bool { return isMCPResourceTool(t.Name) })
	}
	if _, builtin := official().byName[query]; builtin {
		// A local tool lookup need not wait for remote catalogs.
		servers = nil
	} else if describe {
		server, _, _ := splitMCPName(name)
		servers = slices.DeleteFunc(slices.Clone(servers), func(m mcpServer) bool { return m.name != server })
	}
	tools, unavailable := k.discoverMCP(ctx, s, servers, query)
	available = append(available, tools...)
	for _, p := range s.plugins() {
		for _, t := range p.Tools() {
			if code || t.Deferred {
				available = append(available, t.Tool)
			}
		}
	}
	// Direct search can inspect MCP metadata even when the session cannot call the tool.
	metadataOnly := func(name string) bool {
		return !code && s.permissionMode() == "read-only" && strings.HasPrefix(name, "mcp__")
	}
	available = slices.DeleteFunc(available, func(t wire.Tool) bool {
		if metadataOnly(t.Name) {
			return !s.canOfferTool(t.Name)
		}
		return !k.discoverable(s, t.Name)
	})
	if describe {
		if len(unavailable) > 0 && len(tools) == 0 {
			return failure(fmt.Errorf("MCP unavailable: %s", unavailable[0]))
		}
		for _, t := range available {
			if t.Name == name {
				t = k.describeTool(s, t)
				return ToolResult{Content: wire.JSON(t), structured: true}
			}
		}
		return unavailableTool(name, s.Session.Agent)
	}
	var result strings.Builder
	if len(unavailable) > 0 {
		message := "some MCP servers are unavailable (" + strings.Join(unavailable, "; ") + ")"
		if code {
			s.Update(Update{Kind: "notice", Text: message, IsError: true})
		} else {
			fmt.Fprintf(&result, "note: %s\n", message)
		}
	}
	slices.SortStableFunc(available, func(a, b wire.Tool) int { return strings.Compare(a.Name, b.Name) })
	candidates := make([]wire.Object, 0, len(available))
	for _, t := range available {
		candidates = append(candidates, wire.Object{"name": ASCIILower(t.Name), "description": ASCIILower(t.Description)})
	}
	raw, err := official().byName["tool_search"].module.Call("tools.rank", wire.JSON(wire.Object{"query": query, "limit": input["limit"], "candidates": candidates}))
	if err != nil {
		return failure(err)
	}
	var hits []int
	if err = json.Unmarshal([]byte(raw), &hits); err != nil {
		return failure(err)
	}
	if code {
		matches := make([]wire.Object, 0, len(hits))
		for _, i := range hits {
			t := available[i]
			if t.Name == "agent" {
				t = k.describeTool(s, t)
			}
			matches = append(matches, wire.Object{"name": t.Name, "description": firstLine(t.Description, 160)})
		}
		return ToolResult{Content: wire.JSON(matches), structured: true}
	}
	if len(hits) == 0 {
		if _, builtin := official().byName[query]; builtin && !k.discoverable(s, query) {
			result.WriteString("That tool is unavailable in this task.")
		} else if query == "memory" && s.canOfferTool("history_search") {
			result.WriteString("No matching tools. For earlier messages in this branch, try history_search.")
		} else {
			result.WriteString("No matching tools. Try a tool name or a shorter keyword.")
		}
		return ToolResult{Content: result.String()}
	}
	var selected []wire.Tool
	for _, index := range hits {
		t := available[index]
		if metadataOnly(t.Name) {
			fmt.Fprintf(&result, "- %s: %s (metadata only in read-only mode)\n", t.Name, firstLine(t.Description, 160))
			continue
		}
		selected = append(selected, t)
		fmt.Fprintf(&result, "- %s: %s\n", t.Name, firstLine(t.Description, 160))
	}
	if len(selected) == 0 {
		return ToolResult{Content: result.String()}
	}
	if err := k.activateTools(ctx, s, selected); err != nil {
		return failure(err)
	}
	result.WriteString("Activated tools are available on the next model request.")
	return ToolResult{Content: result.String()}
}

type toolActivation struct {
	Names []string `json:"names"`
}

func (k *Kernel) activateTools(ctx context.Context, s Scope, tools []wire.Tool) error {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	var activation toolActivation
	selected := make(map[string]wire.Tool, len(tools))
	for _, t := range tools {
		name := t.Name
		if _, duplicate := selected[name]; duplicate {
			continue
		}
		plugin := k.pluginOwner(s, name)
		if plugin != nil {
			registered, _ := plugin.Tool(name)
			if !registered.Deferred {
				continue
			}
			t = wire.Tool{}
		} else if strings.HasPrefix(name, "mcp__") {
			t = wire.Tool{}
		} else {
			t.Deferred = true
		}
		selected[name] = t
		activation.Names = append(activation.Names, name)
	}
	if len(activation.Names) == 0 {
		return nil
	}
	if s.Session.ID != "" {
		if _, err := k.Store.Append(ctx, s.Session.ID, "tools_activated", activation, 0, 0, false); err != nil {
			return err
		}
	}
	for _, name := range activation.Names {
		if _, active := s.state.tools[name]; active {
			continue
		}
		s.state.tools[name] = selected[name]
		s.state.toolOrder = append(s.state.toolOrder, name)
	}
	return nil
}

func storedToolActivations(raw []byte) []string {
	var payload wire.Object
	if !decodeStoredEvent(raw, &payload) {
		return nil
	}
	items := wire.Arr(payload["names"])
	var names []string
	for _, item := range items {
		if name := wire.Str(item); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// Definitions discovered before the cut stay only for calls in the retained
// transcript. A child's initial profile tools precede its first prompt.
func carriedTools(path []Event, start, previous int) []string {
	if start == 0 {
		return nil
	}
	used := make(map[string]bool)
	for _, event := range path[start:max(start, previous)] {
		if event.Kind == "assistant" {
			for _, item := range wire.Arr(wire.ParseExact(event.Payload)["content"]) {
				if call := wire.Obj(item); call["type"] == "tool_use" {
					used[wire.Str(call["name"])] = true
				}
			}
		}
	}
	var names []string
	for i, event := range path[:start] {
		if event.Kind == "tools_activated" {
			for _, name := range storedToolActivations(event.Payload) {
				if i == 0 || used[name] {
					names = append(names, name)
				}
			}
		}
	}
	return names
}

func (k *Kernel) restoreTools(s Scope, events []Event) {
	if !slices.ContainsFunc(events, func(e Event) bool { return e.Kind == "tools_activated" }) {
		return
	}
	registered := make(map[string]wire.Tool)
	hasMCP := len(k.scopeMCPServers(s)) != 0
	for _, t := range official().deferred {
		if hasMCP || !isMCPResourceTool(t.Name) {
			registered[t.Name] = t
		}
	}
	start, previous, summary := visibleContext(events)
	var names []string
	if previous >= 0 {
		names = carriedTools(events, start, previous)
		for _, message := range summary.Messages {
			names = append(names, message.ToolAdditions...)
		}
		k.mu.Lock()
		if len(k.shellIDs(cmp.Or(s.turnRootID(), s.Session.ID))) > 0 {
			names = append(names, "bash_kill", "bash_output")
		}
		k.mu.Unlock()
	}
	for _, event := range events[start:] {
		if event.Kind == "tools_activated" {
			names = append(names, storedToolActivations(event.Payload)...)
		}
	}
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	clear(s.state.tools)
	s.state.toolOrder = nil
	for _, name := range names {
		if _, ok := s.state.tools[name]; ok {
			continue
		}
		s.state.toolOrder = append(s.state.toolOrder, name)
		t := registered[name]
		t.Deferred = t.Name != ""
		s.state.tools[name] = t
	}
}

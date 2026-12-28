package ada

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

func (k *Kernel) searchTools(ctx context.Context, s Scope, input wire.Object) ToolResult {
	s = s.withPluginSnapshot()
	name := wire.Str(input["query"])
	query := ASCIILower(name)
	code := s.toolOrigin() == "codemode"
	describe := code && input["describe"] == true
	if describe && !s.toolAllowed(name) {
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
	if describe {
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
	available = slices.DeleteFunc(available, func(t wire.Tool) bool {
		return !s.toolAllowed(t.Name) || code && (t.Name == "codemode" || t.Name == "tool_search" || t.Name == "agent" && !s.offersAgent())
	})
	if describe {
		if len(unavailable) > 0 && len(tools) == 0 {
			return failure(fmt.Errorf("MCP unavailable: %s", unavailable[0]))
		}
		for _, t := range available {
			if t.Name == name {
				t = s.describeTool(t)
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
			matches = append(matches, wire.Object{"name": t.Name, "description": firstLine(t.Description, 160)})
		}
		return ToolResult{Content: wire.JSON(matches), structured: true}
	}
	if len(hits) == 0 {
		result.WriteString("No matching tools.")
		return ToolResult{Content: result.String()}
	}
	var selected []wire.Tool
	for _, index := range hits {
		t := available[index]
		selected = append(selected, t)
		fmt.Fprintf(&result, "- %s: %s\n", t.Name, firstLine(t.Description, 160))
	}
	if err := k.activateTools(ctx, s, selected); err != nil {
		return failure(err)
	}
	result.WriteString("These tools are now loaded and callable on your next turn.")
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
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	for _, event := range events {
		if event.Kind != "tools_activated" {
			continue
		}
		for _, name := range storedToolActivations(event.Payload) {
			if _, ok := s.state.tools[name]; !ok {
				s.state.toolOrder = append(s.state.toolOrder, name)
			}
			t := registered[name]
			t.Deferred = t.Name != ""
			s.state.tools[name] = t
		}
	}
}

package ada

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

func (k *Kernel) searchTools(ctx context.Context, s Scope, input wire.Object) ToolResult {
	s = s.withPluginSnapshot()
	query := ASCIILower(wire.Str(input["query"]))
	maxResults := int(min(max(wire.IntOr(input["limit"], 8), 1), 25))
	available := append([]wire.Tool{}, deferredTools...)
	var result strings.Builder
	if servers := k.scopeMCPServers(s); len(servers) > 0 {
		tools, unavailable := k.discoverMCP(ctx, s, servers, query)
		available = append(available, tools...)
		if len(unavailable) > 0 {
			fmt.Fprintf(&result, "note: some MCP servers are unavailable (%s)\n", strings.Join(unavailable, "; "))
		}
	} else {
		available = slices.DeleteFunc(available, func(t wire.Tool) bool {
			return isMCPResourceTool(t.Name)
		})
	}
	for _, p := range s.plugins() {
		for _, t := range p.Tools() {
			if t.Deferred {
				available = append(available, t.Tool)
			}
		}
	}
	type hit struct {
		tool  wire.Tool
		score int
	}
	terms := strings.FieldsFunc(query, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\r' || r == '\n'
	})
	var hits []hit
	for _, t := range available {
		if !s.toolAllowed(t.Name) {
			continue
		}
		name, desc := ASCIILower(t.Name), ASCIILower(t.Description)
		score := 0
		for _, term := range terms {
			if strings.Contains(name, term) {
				score += 3
			}
			if strings.Contains(desc, term) {
				score++
			}
		}
		if score > 0 || len(terms) == 0 {
			hits = append(hits, hit{tool: t, score: score})
		}
	}
	if len(hits) == 0 {
		result.WriteString("No matching tools. Built-in tools (read, write, edit, bash, grep, glob, codemode) are always available.")
		return ToolResult{Content: result.String()}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.score == b.score {
			return a.tool.Name < b.tool.Name
		}
		return a.score > b.score
	})
	var selected []wire.Tool
	for _, hit := range hits[:min(len(hits), maxResults)] {
		t := hit.tool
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
	if len(items) == 0 {
		// Older Ada sessions stored a single tool definition.
		if name := wire.Str(payload["name"]); name != "" {
			return []string{name}
		}
	}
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
	for _, t := range deferredTools {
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

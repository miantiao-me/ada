package ada

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (k *Kernel) loadActivatedMCPTools(ctx context.Context, s Scope, active map[string]wire.Tool) {
	servers := map[string]bool{}
	for name := range active {
		if server, _, ok := splitMCPName(name); ok {
			servers[server] = true
		}
	}
	if len(servers) == 0 {
		return
	}
	ctx, cancel := withToolTimeout(ctx, "MCP discovery", s.Config.MCPDiscoveryTimeout)
	defer cancel()
	for _, server := range k.scopeMCPServers(s) {
		name := server.name
		if !servers[name] {
			continue
		}
		delete(servers, name) // The first server with this name handles the call.
		if err := k.mcp.WaitForToolChanges(ctx, mcpConnectionKey(s, server)); err != nil {
			return
		}
		catalog, _ := k.Store.mcpTools(server.catalogKey(s.Config.env, s.Session.CWD), true)
		for _, tool := range catalog {
			tool.Name = "mcp__" + name + "__" + tool.Name
			if _, selected := active[tool.Name]; selected {
				tool.Deferred = true
				active[tool.Name] = tool
			}
		}
	}
}

// Skip connections when every allowed tool pattern excludes this server.
// Glob matches are still checked against the full names after discovery.
func (s Scope) mayDiscoverMCP(server string) bool {
	if s.nested && s.permissionMode() == "read-only" {
		return false
	}
	prefix := "mcp__" + server + "__"
	permits := func(patterns []string) bool {
		return patterns == nil || slices.ContainsFunc(patterns, func(pattern string) bool {
			fixed, _, glob := strings.Cut(pattern, "*")
			return strings.HasPrefix(fixed, prefix) || glob && strings.HasPrefix(prefix, fixed)
		})
	}
	if !permits(s.AllowedTools) {
		return false
	}
	for _, limit := range s.toolLimits {
		if !permits(limit) {
			return false
		}
	}
	return true
}

func (k *Kernel) discoverMCP(ctx context.Context, s Scope, servers []mcpServer, query string) ([]wire.Tool, []string) {
	type discovery struct {
		catalog plane.Catalog
		err     error
	}
	results := make([]discovery, len(servers))
	var pending sync.WaitGroup
	for i, server := range servers {
		if !s.mayDiscoverMCP(server.name) {
			continue
		}
		name := "mcp__" + server.name + "__list_tools"
		if err := k.authorizeMeta(ctx, s, name, query); err != nil {
			continue
		}
		pending.Go(func() {
			results[i].catalog, results[i].err = k.mcpToolCatalog(ctx, s, server)
		})
	}
	pending.Wait()

	var out []wire.Tool
	var unavailable []string
	seen := map[string]bool{}
	schemas := map[string]wire.Object{}
	for i, server := range servers {
		name := server.name
		primary := !seen[name]
		seen[name] = true
		result := results[i]
		if result.err != nil {
			redact := s.Config.env.mcpRedactor(name, server.rpcServer)
			unavailable = append(unavailable, name+": "+firstLine(Redact(redact(mcpCLIError(result.err).Error())), 200))
		}
		for _, name := range result.catalog.Rejected {
			s.Update(Update{Kind: "notice", Text: fmt.Sprintf("rejected tool %q with an invalid x-mcp-header", name), IsError: true})
		}
		for _, t := range result.catalog.Tools {
			t.Name = "mcp__" + name + "__" + t.Name
			// A tool call uses the first server with this name, regardless of the search ranking.
			if primary {
				schemas[t.Name] = t.Schema
			} else if schema, ok := schemas[t.Name]; ok {
				t.Schema = schema
			}
			out = append(out, t)
		}
	}
	return out, unavailable
}

func (k *Kernel) mcpToolCatalog(ctx context.Context, s Scope, server mcpServer) (plane.Catalog, error) {
	if err := k.checkMCPProcessDirectory(s, server); err != nil {
		return plane.Catalog{}, err
	}
	ctx, cancel := withToolTimeout(ctx, "MCP discovery", s.Config.MCPDiscoveryTimeout)
	defer cancel()
	if err := k.mcp.WaitForToolChanges(ctx, mcpConnectionKey(s, server)); err != nil {
		return plane.Catalog{}, context.Cause(ctx)
	}
	key := server.catalogKey(s.Config.env, s.Session.CWD)
	tools, err := k.Store.MCPTools(key)
	if len(tools) > 0 || err != nil {
		return plane.Catalog{Tools: tools}, nil
	}
	catalog, err := k.refreshMCPTools(ctx, s, server)
	if err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		// A failed refresh can still use descriptions cached for this authorization context.
		catalog.Tools, _ = k.Store.mcpTools(server.catalogKey(s.Config.env, s.Session.CWD), true)
	}
	return catalog, err
}

func (k *Kernel) refreshMCPTools(ctx context.Context, s Scope, server mcpServer) (plane.Catalog, error) {
	c, err := k.connectMCPServer(ctx, s, server)
	if err != nil {
		return plane.Catalog{}, err
	}
	defer c.connection.Release()
	var catalog plane.Catalog
	ctx, responseKey := c.catalogKey.Track(ctx)
	init := c.connection.InitializeResult()
	if init == nil || init.Capabilities == nil || init.Capabilities.Tools != nil {
		catalog, err = plane.ListCatalog(ctx, c.ClientSession, c.source.Config.URL != "")
		if err != nil {
			return plane.Catalog{}, err
		}
		// Pages can overlap if the server changes the catalog during discovery.
		// Ada keeps the last definition of each tool in the saved catalog.
		positions := make(map[string]int, len(catalog.Tools))
		tools := catalog.Tools[:0]
		for _, tool := range catalog.Tools {
			if index, exists := positions[tool.Name]; exists {
				tools[index] = tool
			} else {
				positions[tool.Name] = len(tools)
				tools = append(tools, tool)
			}
		}
		catalog.Tools = tools
		catalog.Rejected = append(catalog.Rejected, c.connection.RejectedTools()...)
	}
	if key, ok := responseKey(); ok {
		_ = k.Store.SaveMCPCatalog(ctx, server.name, key, catalog)
	}
	return catalog, nil
}

func (k *Kernel) callMCP(ctx context.Context, s Scope, b wire.Block) ToolResult {
	name, toolName, ok := splitMCPName(b.Name)
	if !ok {
		return failure(errors.New("invalid MCP tool name"))
	}
	if err := k.authorize(ctx, s, b.Name, wire.JSON(b.Input), "", "", true); err != nil {
		return failure(err)
	}
	server, found := k.mcpSource(s, name)
	if !found {
		return failure(fmt.Errorf("unknown tool %q", b.Name))
	}
	ctx, cancel := withToolTimeout(ctx, "MCP tool", s.Config.MCPToolTimeout)
	defer cancel()
	c, err := k.connectMCPServer(ctx, s, server)
	if err != nil {
		if ctx.Err() != nil {
			return failure(context.Cause(ctx))
		}
		return failure(err)
	}
	defer c.connection.Release()
	params := &mcp.CallToolParams{Name: toolName, Arguments: b.Input}
	call := k.mcpToolCaller(ctx, c, toolName, s.Config.MCPDiscoveryTimeout)
	if s.Question != nil {
		ctx = plane.WithElicitation(ctx, s.elicit)
		defer c.connection.EnableElicitation(ctx, s.elicit)()
	}
	r, err := call(ctx, params)
	redact := s.Config.env.mcpRedactor(name, c.source)
	if err != nil {
		if ctx.Err() != nil {
			return failure(context.Cause(ctx))
		}
		msg := redact(mcpCLIError(err).Error())
		status := strings.ToLower(msg)
		if strings.Contains(status, "unauthorized") {
			msg += "; run ada mcp login " + name
		}
		if strings.Contains(status, "forbidden") {
			msg += "; check the granted scopes with ada mcp login " + name + " --scope <scope>"
		}
		return failure(errors.New(msg))
	}
	if r.StructuredContent != nil {
		// JSON escaping can hide credentials from a string replacement on the encoded document.
		r.StructuredContent = redactMCPData(r.StructuredContent, func(text string) string {
			return s.redact(redact(text))
		})
		if s.toolOrigin() == "codemode" && !r.IsError {
			return ToolResult{Content: wire.JSON(r.StructuredContent), structured: true}
		}
	}
	result := mcpToolResult(r)
	result.Content = redact(result.Content)
	return result
}

func (k *Kernel) mcpToolCaller(ctx context.Context, c *mcpBinding, tool string, discoveryMS int) func(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	init := c.InitializeResult()
	if c.source.Config.URL == "" || init == nil || init.ProtocolVersion < "2026-07-28" {
		return c.CallTool
	}
	schema := k.Store.mcpToolSchema(ctx, c.catalogKey.Current, tool)
	return func(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		result, err := plane.CallRoutedTool(ctx, c.ClientSession, params, schema)
		if !plane.IsHeaderMismatch(err) {
			return result, err
		}
		listCtx, cancel := withToolTimeout(ctx, "MCP discovery", discoveryMS)
		defer cancel()
		catalog, listErr := plane.ListCatalog(listCtx, c.ClientSession, true)
		if listErr != nil {
			if listCtx.Err() != nil {
				return result, context.Cause(listCtx)
			}
			return result, err
		}
		for _, item := range catalog.Tools {
			if item.Name == tool && item.Schema != nil {
				schema = item.Schema
				_ = k.Store.DropMCPCatalog(c.catalogKey.Current)
				return plane.CallRoutedTool(ctx, c.ClientSession, params, schema)
			}
		}
		return result, err
	}
}

func redactMCPData(data any, redact func(string) string) any {
	switch value := data.(type) {
	case string:
		return redact(value)
	case []any:
		for i, item := range value {
			value[i] = redactMCPData(item, redact)
		}
	case map[string]any:
		safe := make(map[string]any, len(value))
		for key, item := range value {
			safe[redact(key)] = redactMCPData(item, redact)
		}
		return safe
	}
	return data
}

func mcpToolResult(r *mcp.CallToolResult) ToolResult {
	var rendered mcpRendered
	for _, content := range r.Content {
		rendered.block(content)
	}
	if rendered.text.Len() == 0 && len(rendered.images) == 0 && r.StructuredContent != nil {
		data := wire.NormalizeJSONNumbers(r.StructuredContent, false)
		rendered.line(wire.EscapedJSON(data))
	}
	return ToolResult{Content: rendered.text.String(), Media: mcpImageBlocks(rendered.images), IsError: r.IsError}
}

func (k *Kernel) readMCPResource(ctx context.Context, s Scope, server, uri string) (ToolResult, error) {
	text, images, err := k.fetchMCPResource(ctx, s, server, uri)
	if err != nil {
		return ToolResult{}, err
	}
	return ToolResult{Content: text, Media: mcpImageBlocks(images)}, nil
}

func (k *Kernel) fetchMCPResource(ctx context.Context, s Scope, server, uri string) (string, []wire.Attachment, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpReadTimeout)
	defer cancel()
	c, err := k.connectMCP(ctx, s, server)
	if err != nil {
		return "", nil, err
	}
	defer c.connection.Release()
	if !providesMCPList(c.connection.InitializeResult().Capabilities, "resources") {
		return "", nil, fmt.Errorf("MCP server %s does not provide resources", server)
	}
	redact := s.Config.env.mcpRedactor(server, c.source)
	result, err := c.connection.ReadResource(ctx, c.ClientSession, uri, c.catalogKey)
	if err != nil {
		return "", nil, errors.New(redact(mcpCLIError(err).Error()))
	}
	var rendered mcpRendered
	for _, resource := range result.Contents {
		rendered.resource(resource, len(result.Contents) > 1)
	}
	return Redact(redact(rendered.text.String())), rendered.images, nil
}

func (k *Kernel) listMCPResources(ctx context.Context, s Scope, name string) ToolResult {
	rows, messages, err := k.collectMCPItems(ctx, s, "resources", name)
	if err != nil {
		return failure(err)
	}
	var out strings.Builder
	for _, row := range rows {
		fmt.Fprintf(&out, "- [%s] %s", wire.Str(row["server"]), wire.Str(row["uri"]))
		if name := wire.Str(row["name"]); name != "" {
			fmt.Fprintf(&out, " (%s)", name)
		}
		if mime := wire.Str(row["mimeType"]); mime != "" {
			fmt.Fprintf(&out, " %s", mime)
		}
		if description := wire.Str(row["description"]); description != "" {
			fmt.Fprintf(&out, ": %s", firstLine(description, 160))
		}
		out.WriteByte('\n')
	}
	if out.Len() == 0 {
		out.WriteString("No resources.\n")
	}
	if messages != "" {
		fmt.Fprintf(&out, "note: %s\n", messages)
	}
	return ToolResult{Content: out.String()}
}

func (s Scope) elicit(ctx context.Context, server string, p mcp.ElicitParams) (*mcp.ElicitResult, error) {
	declined := &mcp.ElicitResult{Action: "decline"}
	text := "MCP " + server + ": " + p.Message
	if p.URL != "" {
		if !validMCPURL(p.URL) {
			return declined, nil
		}
		text += "\n" + p.URL + "\nEnter yes after completing the action in your browser."
	} else {
		text += "\nEnter JSON matching " + wire.JSON(p.RequestedSchema)
	}
	a, err := s.ask(ctx, wire.Object{"server": server, "elicitation": p, "questions": []any{wire.Object{"question": text}}})
	if err != nil || a == nil || a["cancelled"] == true {
		return declined, err
	}
	var value any = a["content"]
	if answers := wire.Arr(a["answers"]); len(answers) > 0 {
		value = answers[0]
	}
	if p.URL != "" {
		if value == "yes" || a["action"] == "accept" {
			return &mcp.ElicitResult{Action: "accept"}, nil
		}
		return declined, nil
	}
	raw := wire.JSON(value)
	if str, ok := value.(string); ok {
		raw = str
	}
	schema, err := (TaskOptions{Schema: []byte(wire.JSON(p.RequestedSchema))}).validate()
	if err != nil || schema == nil || checkOutput(schema, raw) != nil {
		return declined, nil
	}
	return &mcp.ElicitResult{Action: "accept", Content: wire.ParseExact([]byte(raw))}, nil
}

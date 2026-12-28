package ada

import (
	"context"
	"errors"
	"fmt"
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

func (k *Kernel) discoverMCP(ctx context.Context, s Scope, servers []mcpServer, query string) ([]wire.Tool, []string) {
	type discovery struct {
		catalog plane.Catalog
		err     error
	}
	results := make([]discovery, len(servers))
	var pending sync.WaitGroup
	for i, server := range servers {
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
	if err := k.mcp.WaitForToolChanges(ctx, mcpConnectionKey(s, server)); err != nil {
		return plane.Catalog{}, nil
	}
	key := server.catalogKey(s.Config.env, s.Session.CWD)
	tools, err := k.Store.MCPTools(key)
	if len(tools) > 0 || err != nil {
		return plane.Catalog{Tools: tools}, nil
	}
	catalog, err := k.refreshMCPTools(ctx, s, server)
	if err != nil {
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
	c, err := k.connectMCPServer(ctx, s, server)
	if err != nil {
		return failure(err)
	}
	defer c.connection.Release()
	params := &mcp.CallToolParams{Name: toolName, Arguments: b.Input}
	call := k.mcpToolCaller(ctx, c, toolName)
	r, err := call(ctx, params)
	redact := s.Config.env.mcpRedactor(name, c.source)
	if err != nil {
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
	result := mcpToolResult(r)
	result.Content = redact(result.Content)
	return result
}

func (k *Kernel) mcpToolCaller(ctx context.Context, c *mcpBinding, tool string) func(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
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
		catalog, listErr := plane.ListCatalog(ctx, c.ClientSession, true)
		if listErr != nil {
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

func mcpToolResult(r *mcp.CallToolResult) ToolResult {
	var rendered mcpRendered
	for _, content := range r.Content {
		rendered.block(content)
	}
	if rendered.text.Len() == 0 && len(rendered.images) == 0 && r.StructuredContent != nil {
		data := wire.NormalizeJSONNumbers(r.StructuredContent, true)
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

package plane

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/net/http/httpguts"
)

type mcpToolChanges struct {
	mu      sync.Mutex
	pending int
	idle    chan struct{}
	closed  bool
}

func (c *mcpToolChanges) received(req *jsonrpc.Request) {
	if c == nil || req.IsCall() || req.Method != "notifications/tools/list_changed" {
		return
	}
	var params mcp.ToolListChangedParams
	if len(req.Params) != 0 && json.Unmarshal(req.Params, &params) != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if c.pending == 0 {
		c.idle = make(chan struct{})
	}
	c.pending++
}

func (c *mcpToolChanges) handled() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending > 0 {
		c.pending--
		if c.pending == 0 {
			close(c.idle)
			c.idle = nil
		}
	}
}

func (c *mcpToolChanges) disconnected(changed func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.pending > 0 {
		if changed != nil {
			changed()
		}
		close(c.idle)
		c.idle = nil
		c.pending = 0
	}
}

func (c *mcpToolChanges) wait(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	idle := c.idle
	c.mu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type Catalog struct {
	Tools    []wire.Tool
	Rejected []string
	TTL      *int64
	Scope    string
}

type catalogRequestKey struct{}

const catalogTTLMeta = "app.agili.ada/catalog-ttl-ms"
const catalogSchemaMeta = "app.agili.ada/catalog-input-schema"

// Normalize each page before the SDK decodes it and keep its TTL for Ada's cache.
func preserveMCPCatalog(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, []byte(`"ttlMs"`)) && !bytes.Contains(raw, []byte(`"resources"`)) &&
		!bytes.Contains(raw, []byte(`"prompts"`)) && !bytes.Contains(raw, []byte(`"tools"`)) &&
		!bytes.Contains(raw, []byte(`"cacheScope"`)) && !bytes.Contains(raw, []byte(`"nextCursor"`)) && !bytes.Contains(raw, []byte(`\u`)) {
		return raw
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(raw, &result) != nil {
		return raw
	}
	changed, list := false, false
	for _, key := range []string{"resources", "prompts", "tools"} {
		page := result[key]
		list = list || page != nil
		if rows := normalizeMCPCatalogList(page, key); rows != nil {
			result[key] = rows
			changed = true
		}
	}
	if dropMCPNonStrings(result, "nextCursor", "cacheScope") {
		changed = true
	}
	if result["ttlMs"] != nil && (list || result["contents"] != nil || result["supportedVersions"] != nil) {
		if ttl, ok := parseCatalogTTL(result["ttlMs"]); ok {
			var meta map[string]json.RawMessage
			_ = json.Unmarshal(result["_meta"], &meta)
			if meta == nil {
				meta = make(map[string]json.RawMessage)
			}
			meta[catalogTTLMeta] = json.RawMessage(strconv.Quote(strconv.FormatInt(ttl, 10)))
			result["_meta"], _ = json.Marshal(meta)
		}
		delete(result, "ttlMs")
		changed = true
	}
	if !changed {
		return raw
	}
	packed, err := json.Marshal(result)
	if err != nil {
		return raw
	}
	return packed
}

func normalizeMCPCatalogList(raw json.RawMessage, key string) json.RawMessage {
	return normalizeMCPArray(raw, func(raw json.RawMessage) json.RawMessage {
		var row map[string]json.RawMessage
		if json.Unmarshal(raw, &row) != nil || row == nil {
			if key == "tools" {
				// The SDK skips entries with no tool definition.
				return json.RawMessage(`null`)
			}
			// Ada displays empty fields for a non-object entry without dropping the row.
			return json.RawMessage(`{}`)
		}
		changed := dropMCPNonStrings(row, "name", "description", "title")
		switch key {
		case "resources":
			if dropMCPNonStrings(row, "uri", "mimeType") {
				changed = true
			}
		case "prompts":
			if args := normalizeMCPCatalogList(row["arguments"], "arguments"); args != nil {
				row["arguments"] = args
				changed = true
			}
		case "arguments":
			if value := string(row["required"]); value != "" && value != "true" && value != "false" {
				delete(row, "required")
				changed = true
			}
		case "tools":
			if normalizeMCPToolFields(row) {
				changed = true
			}
		}
		if !changed {
			return nil
		}
		packed, _ := json.Marshal(row)
		return packed
	})
}

func mcpTTL(meta mcp.Meta) (int64, bool) {
	value, _ := meta[catalogTTLMeta].(string)
	ttl, err := strconv.ParseInt(value, 10, 64)
	return ttl, err == nil
}

func normalizeMCPToolFields(tool map[string]json.RawMessage) bool {
	changed := false
	var annotations mcp.ToolAnnotations
	var icons []mcp.Icon
	for _, field := range []struct {
		key string
		dst any
	}{{"annotations", &annotations}, {"icons", &icons}} {
		if raw := tool[field.key]; raw != nil && json.Unmarshal(raw, field.dst) != nil {
			delete(tool, field.key)
			changed = true
		}
	}
	var meta map[string]json.RawMessage
	if raw := tool["_meta"]; raw != nil && json.Unmarshal(raw, &meta) != nil {
		delete(tool, "_meta")
		changed = true
	}
	// The SDK decodes schema numbers as float64. Keep the exact schema when
	// a value would be rounded, and reserve the marker for the adapter.
	schema := tool["inputSchema"]
	exact := wire.ParseExact(schema)
	if len(exact) > 0 && wire.JSON(exact) != wire.JSON(wire.Parse(string(schema))) {
		if meta == nil {
			meta = make(map[string]json.RawMessage)
		}
		meta[catalogSchemaMeta], _ = json.Marshal(string(schema))
	} else if _, provided := meta[catalogSchemaMeta]; provided {
		delete(meta, catalogSchemaMeta)
	} else {
		return changed
	}
	if len(meta) == 0 {
		delete(tool, "_meta")
	} else {
		tool["_meta"], _ = json.Marshal(meta)
	}
	return true
}

func parseCatalogTTL(raw json.RawMessage) (int64, bool) {
	value := string(raw)
	if value == "" || (value[0] != '-' && (value[0] < '0' || value[0] > '9')) {
		return 0, false
	}
	if !strings.ContainsAny(value, ".eE") {
		number, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return 0, true
		}
		return max(0, number), true
	}
	number, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, true
	}
	return int64(min(max(0, number), 9e18)), true
}

func ListCatalog(ctx context.Context, c *mcp.ClientSession, http bool) (Catalog, error) {
	ctx = context.WithValue(ctx, catalogRequestKey{}, true)
	var catalog Catalog
	cursor := ""
	usedInput := false
	for range 20 {
		page, err := c.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return Catalog{}, err
		}
		usedInput = usedInput || page.Meta[mcpInputUsedMeta] == true
		if ttl, set := mcpTTL(page.Meta); set && (catalog.TTL == nil || ttl < *catalog.TTL) {
			catalog.TTL = &ttl
		}
		if catalog.Scope == "" || page.CacheScope == "private" {
			catalog.Scope = page.CacheScope
		}
		for _, item := range page.Tools {
			var schema wire.Object
			raw := wire.JSON(item.InputSchema)
			if exact, ok := item.Meta[catalogSchemaMeta].(string); ok {
				raw = exact
			}
			_ = wire.UnmarshalExact([]byte(raw), &schema)
			if http && !validRoutingHeaders(schema) {
				catalog.Rejected = append(catalog.Rejected, item.Name)
				continue
			}
			catalog.Tools = append(catalog.Tools, wire.Tool{Name: item.Name, Description: item.Description, Schema: schema})
		}
		cursor = page.NextCursor
		if cursor == "" {
			break
		}
	}
	if usedInput {
		catalog.TTL, catalog.Scope = nil, ""
	}
	return catalog, nil
}

func validRoutingHeaders(schema wire.Object) bool {
	for _, v := range wire.Obj(schema["properties"]) {
		property := wire.Obj(v)
		raw, ok := property["x-mcp-header"]
		if !ok {
			continue
		}
		header := wire.Str(raw)
		if !httpguts.ValidHeaderFieldName(header) {
			return false
		}
		switch property["type"] {
		case "string", "integer", "boolean":
		default:
			return false
		}
	}
	return true
}

package plane

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPListCacheRespectsPrivatePages(t *testing.T) {
	for _, scopes := range [][2]string{{"public", "private"}, {"private", "public"}, {"private", "private"}, {"public", "public"}} {
		t.Run(strings.Join(scopes[:], "-"), func(t *testing.T) {
			var cache mcpLocalCache
			var list mcpCachedList[string]
			var reads int
			load := func(key string) {
				t.Helper()
				items, err := listMCPItems(t.Context(), &cache, &list, MCPCacheKey{Current: key}, func(_ context.Context, cursor string) ([]string, string, mcp.Meta, string, error) {
					reads++
					meta := mcp.Meta{catalogTTLMeta: "60000"}
					if cursor == "" {
						return []string{"first"}, "more", meta, scopes[0], nil
					}
					return []string{"last"}, "", meta, scopes[1], nil
				})
				if err != nil || len(items) != 2 {
					t.Fatal(items, err)
				}
			}
			load("one")
			load("one")
			if reads != 2 {
				t.Fatalf("same credentials: got %d page reads, want 2", reads)
			}
			load("two")
			want := 4
			if scopes == [2]string{"public", "public"} {
				want = 2
			}
			if reads != want {
				t.Fatalf("changed credentials: got %d page reads, want %d", reads, want)
			}
		})
	}
}

func TestMCPCatalogRefreshUsesEveryPage(t *testing.T) {
	var lists atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var message struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
			Params struct {
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if err := json.NewDecoder(req.Body).Decode(&message); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		result := wire.Object{"resultType": "complete"}
		switch message.Method {
		case "server/discover":
			result["supportedVersions"] = []string{"2026-07-28"}
			result["capabilities"] = wire.Object{"tools": wire.Object{}}
		case "tools/list":
			tool := "first"
			if message.Params.Cursor == "" {
				result["nextCursor"] = "page2"
				if lists.Add(1) > 1 {
					result["ttlMs"] = 0
				}
			} else {
				tool = "old_second"
				if lists.Load() > 1 {
					tool = "new_second"
				}
				result["ttlMs"] = 60_000
			}
			result["tools"] = []wire.Object{{"name": tool, "inputSchema": wire.Object{"type": "object"}}}
		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(wire.Object{"jsonrpc": "2.0", "id": message.ID, "result": result})
	}))
	defer srv.Close()
	pool := NewMCPWithTransport(http.DefaultTransport, "dev")
	defer pool.Close()
	conn, err := pool.Borrow("catalog-fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	ctx := context.Background()
	session, err := conn.Connect(ctx, ServerConfig{URL: srv.URL}, "catalog-fixture", t.TempDir(), nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		ttl  int64
		tool string
	}{{60_000, "old_second"}, {0, "new_second"}} {
		catalog, err := ListCatalog(ctx, session, true)
		if err != nil {
			t.Fatal(err)
		}
		if catalog.TTL == nil || *catalog.TTL != want.ttl || len(catalog.Tools) != 2 || catalog.Tools[1].Name != want.tool {
			t.Fatalf("catalog = %+v, want TTL %d and second tool %q", catalog, want.ttl, want.tool)
		}
	}
}

func TestMCPResourceAndPromptListsKeepPagesWithMalformedFields(t *testing.T) {
	pages := map[string]map[string]json.RawMessage{
		"resources/list": {
			"":      json.RawMessage(`{"resources":[{"uri":"mem://first","name":9,"description":"First"},null],"nextCursor":"empty"}`),
			"empty": json.RawMessage(`{"resources":{},"nextCursor":"last"}`),
			"last":  json.RawMessage(`{"resources":[{"uri":"mem://last","name":"Last","mimeType":[]}],"nextCursor":37,"cacheScope":false}`),
		},
		"prompts/list": {
			"":       json.RawMessage(`{"prompts":[{"name":"first","arguments":false},null],"nextCursor":"review"}`),
			"review": json.RawMessage(`{"prompts":[{"name":"review","description":[],"arguments":[{"name":"file","required":true},null,{"name":"focus","required":"true"}]}],"nextCursor":false}`),
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var message struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
			Params struct {
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if err := json.NewDecoder(req.Body).Decode(&message); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		page := pages[message.Method][message.Params.Cursor]
		if message.Method == "server/discover" {
			page = json.RawMessage(`{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{"resources":{},"prompts":{}}}`)
		}
		if page == nil {
			http.Error(w, "unexpected method or cursor", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(wire.Object{"jsonrpc": "2.0", "id": message.ID, "result": page})
	}))
	defer server.Close()
	pool := NewMCPWithTransport(http.DefaultTransport, "dev")
	defer pool.Close()
	conn, err := pool.Borrow("sparse-catalog")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	ctx := t.Context()
	session, err := conn.Connect(ctx, ServerConfig{URL: server.URL}, "sparse-catalog", t.TempDir(), nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("resources", func(t *testing.T) {
		rows, err := conn.Resources(ctx, session, MCPCacheKey{})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 3 || rows[0].URI != "mem://first" || rows[0].Name != "" || rows[0].Description != "First" ||
			rows[1] == nil || rows[1].URI != "" || rows[2].URI != "mem://last" || rows[2].Name != "Last" || rows[2].MIMEType != "" {
			t.Fatalf("resources = %s", wire.JSON(rows))
		}
	})
	t.Run("prompts", func(t *testing.T) {
		rows, err := conn.Prompts(ctx, session, MCPCacheKey{})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 3 || rows[0].Name != "first" || len(rows[0].Arguments) != 0 ||
			rows[1] == nil || rows[1].Name != "" || rows[2].Name != "review" || rows[2].Description != "" {
			t.Fatalf("prompts = %s", wire.JSON(rows))
		}
		args := rows[2].Arguments
		if len(args) != 3 || args[0].Name != "file" || !args[0].Required || args[1] == nil || args[1].Name != "" ||
			args[2].Name != "focus" || args[2].Required {
			t.Fatalf("arguments = %s", wire.JSON(args))
		}
	})
}

func TestMCPToolCatalogKeepsPagesWithMalformedMetadataAndRepeatedCursor(t *testing.T) {
	var nextPage atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var message struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
			Params struct {
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if err := json.NewDecoder(req.Body).Decode(&message); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var page json.RawMessage
		switch {
		case message.Method == "server/discover":
			page = json.RawMessage(`{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{"tools":{}}}`)
		case message.Method == "tools/list" && message.Params.Cursor == "":
			page = json.RawMessage(`{"tools":[{"name":"first","description":42,"annotations":{"readOnlyHint":"yes"},"icons":{},"inputSchema":{"type":"object"}}],"nextCursor":"more","ttlMs":60000,"cacheScope":"public"}`)
		case message.Method == "tools/list" && message.Params.Cursor == "more":
			switch nextPage.Add(1) {
			case 1:
				page = json.RawMessage(`{"tools":[{"name":"middle","inputSchema":{"type":"object"}}],"nextCursor":"more","ttlMs":25000,"cacheScope":"private"}`)
			case 2:
				page = json.RawMessage(`{"tools":[{"name":"last","inputSchema":{"type":"object","properties":{"count":{"type":"integer","maximum":9007199254740993}}}}],"nextCursor":123,"cacheScope":[],"ttlMs":40000}`)
			}
		}
		if page == nil {
			http.Error(w, "unexpected catalog page", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(wire.Object{"jsonrpc": "2.0", "id": message.ID, "result": page})
	}))
	defer server.Close()
	pool := NewMCPWithTransport(http.DefaultTransport, "dev")
	defer pool.Close()
	conn, err := pool.Borrow("tool-pages")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	session, err := conn.Connect(t.Context(), ServerConfig{URL: server.URL}, "tool-pages", t.TempDir(), nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := ListCatalog(t.Context(), session, true)
	if err != nil {
		t.Fatal(err)
	}
	if nextPage.Load() != 2 || len(catalog.Tools) != 3 || catalog.Tools[0].Name != "first" || catalog.Tools[0].Description != "" ||
		catalog.Tools[1].Name != "middle" || catalog.Tools[2].Name != "last" || catalog.TTL == nil || *catalog.TTL != 25000 || catalog.Scope != "private" {
		t.Fatalf("catalog after %d continuation requests = %s", nextPage.Load(), wire.JSON(catalog))
	}
	count := wire.Obj(wire.Obj(catalog.Tools[2].Schema["properties"])["count"])
	if got := wire.JSON(count["maximum"]); got != "9007199254740993" {
		t.Fatalf("schema maximum = %s", got)
	}
}

func TestMCPToolChangeWaitsForQueuedNotifications(t *testing.T) {
	var changes mcpToolChanges
	frames := strings.NewReader(`data: {"jsonrpc":"2.0","method":"notifications/tools/list_changed"}

event: progress
data: {"jsonrpc":"2.0","method":"notifications/tools/list_changed"}

event: message
data: {"jsonrpc":"2.0","method":"notifications/tools/list_changed","params":{}}

data: {"jsonrpc":"2.0","id":3,"result":{}}

data: {"jsonrpc":"2.0","method":"notifications/tools/list_changed"}

`)
	stream := &mcpEventStream{ReadCloser: io.NopCloser(frames), scan: bufio.NewScanner(frames), ctx: context.Background(), notifications: mcpNotifications{tools: &changes}}
	if _, err := io.ReadAll(stream); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 2 {
		if err := changes.wait(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("catalog read with a queued notification returned %v", err)
		}
		changes.handled()
	}
	if err := changes.wait(ctx); err != nil {
		t.Fatalf("catalog read after notification processing returned %v", err)
	}
}

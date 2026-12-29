package ada

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
	"golang.org/x/oauth2"
)

func TestMCPCacheSurvivesOAuthRefresh(t *testing.T) {

	for _, method := range []string{"tools/list", "resources/read", "resources/list", "prompts/list"} {
		t.Run(method, func(t *testing.T) {
			for _, expired := range []bool{true, false} {
				name := "expired"
				if !expired {
					name = "rejected"
				}
				t.Run(name, func(t *testing.T) {
					testMCPCacheSurvivesOAuthRefresh(t, method, expired)
				})
			}
		})
	}
}

func testMCPCacheSurvivesOAuthRefresh(t *testing.T, method string, expired bool) {
	t.Helper()
	const uri = "mem://fixture"
	var results, refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "fixture-refresh" {
				http.Error(w, "unexpected refresh", http.StatusBadRequest)
				return
			}
			refreshes.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"fixture-renewed","token_type":"Bearer","expires_in":3600}`))
			return
		}
		var req struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		var result wire.Object
		switch req.Method {
		case "server/discover":
			result = wire.Object{"resultType": "complete", "supportedVersions": []string{"2026-07-28"},
				"capabilities": wire.Object{"tools": wire.Object{}, "resources": wire.Object{}, "prompts": wire.Object{}}}
		case method:
			if r.Header.Get("Authorization") != "Bearer fixture-renewed" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			results.Add(1)
			result = wire.Object{"ttlMs": 60000, "cacheScope": "private"}
			switch method {
			case "tools/list":
				result["tools"] = []wire.Object{{"name": "fixture", "inputSchema": wire.Object{"type": "object"}}}
			case "resources/read":
				result["contents"] = []wire.Object{{"uri": uri, "text": "fixture"}}
			case "resources/list":
				result["resources"] = []wire.Object{{"uri": uri, "name": "fixture"}}
			case "prompts/list":
				result["prompts"] = []wire.Object{{"name": "fixture"}}
			}
		default:
			http.Error(w, "unexpected MCP method", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(wire.Object{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer server.Close()
	cwd := t.TempDir()
	resource := server.URL + "/mcp"
	keyFile := filepath.Join(cwd, "fixture-keys.json")
	t.Setenv("ADA_KEYCHAIN_FILE", keyFile)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(cwd, "cache"))
	record := oauthRecord{Resource: resource, Config: oauth2.Config{ClientID: "fixture", Endpoint: oauth2.Endpoint{
		TokenURL: server.URL + "/token", AuthStyle: oauth2.AuthStyleInParams,
	}}, Token: oauth2.Token{AccessToken: "fixture-original", RefreshToken: "fixture-refresh", TokenType: "Bearer"}}
	if expired {
		record.ExpiresAt = 1
	}
	writeConfigFixture(t, keyFile, wire.JSON(map[string]string{"mcp-oauth:fixture": wire.JSON(record)}))
	writeConfigFixture(t, filepath.Join(cwd, ".ada", "mcp.json"), wire.JSON(wire.Object{
		"servers": wire.Object{"fixture": wire.Object{"url": resource}},
	}))
	cfg, err := LoadConfigWithEnvironment(cwd, []string{"ADA_TRUST_PROJECT=1", "HOME=" + cwd, "USERPROFILE=" + cwd, "ADA_OFFLINE=1", "ADA_KEYCHAIN_FILE=" + keyFile})
	if err != nil {
		t.Fatal(err)
	}
	k, err := Open(cwd, filepath.Join(cwd, "ada.db"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	scope := Scope{Session: Session{CWD: k.CWD}, Config: k.Config}
	source, ok := k.mcpSource(scope, "fixture")
	if !ok {
		t.Fatal("MCP fixture not loaded")
	}
	for range 2 {
		var got any
		var err error
		ctx := t.Context()
		switch method {
		case "tools/list":
			var catalog plane.Catalog
			catalog, err = k.mcpToolCatalog(ctx, scope, source)
			if len(catalog.Tools) != 0 {
				got = catalog.Tools[0].Name
			}
		case "resources/read":
			var resource wire.Object
			resource, err = k.MCPRead(ctx, "fixture", uri)
			got = resource["content"]
		case "resources/list", "prompts/list":
			kind, _, _ := strings.Cut(method, "/")
			var list wire.Object
			list, err = k.MCPListItems(ctx, kind, "fixture")
			if rows, _ := list[kind].([]wire.Object); len(rows) != 0 {
				got = rows[0]["name"]
			}
		}
		if err != nil || got != "fixture" {
			t.Fatalf("%s = %v, %v", method, got, err)
		}
	}
	if results.Load() != 1 || refreshes.Load() != 1 {
		t.Fatalf("%d successful %s requests, %d refreshes, want one of each", results.Load(), method, refreshes.Load())
	}
}

func TestMCPToolDeadlines(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	var calls, cancels atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string
			ID     json.RawMessage
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", 400)
			return
		}
		var result wire.Object
		switch req.Method {
		case "server/discover":
			result = wire.Object{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": wire.Object{"tools": wire.Object{}}}
		case "tools/list":
			if r.URL.Path == "/silent" || calls.Load() == 4 {
				<-r.Context().Done()
				return
			}
			result = wire.Object{"tools": []wire.Object{{"name": "check", "inputSchema": wire.Object{"type": "object"}}}}
		case "tools/call":
			switch calls.Add(1) {
			case 1:
				<-r.Context().Done()
				return
			case 2:
				result = wire.Object{"resultType": "task", "taskId": "pending", "status": "working", "pollIntervalMs": 5000}
			case 4:
				// A routing mismatch triggers another tools/list inside the call.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(wire.Object{"jsonrpc": "2.0", "id": req.ID, "error": wire.Object{"code": -32020, "message": "HeaderMismatch"}})
				return
			default:
				result = wire.Object{"content": []wire.Object{{"type": "text", "text": "recovered"}}}
			}
		case "tasks/cancel":
			cancels.Add(1)
			<-r.Context().Done()
			return
		default:
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(wire.Object{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer server.Close()
	k, dir := mockKernel(t, `{"tool":"tool_search","input":{"query":"history_search"}}
{"tool":"tool_search","input":{"query":"check"}}
{"tools":[{"name":"mcp__live__check","input":{}},{"name":"mcp__live__check","input":{}},{"name":"mcp__live__check","input":{}}]}
{"tool":"mcp__live__check","input":{}}
{"text":"Done."}`)
	if err := k.Config.ApplyOptions([]byte(`{"mcp_discovery_timeout_ms":300,"mcp_tool_timeout_ms":500}`)); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, "project")
	writeConfigFixture(t, filepath.Join(project, ".ada", "mcp.json"), wire.JSON(wire.Object{"servers": wire.Object{
		"silent": wire.Object{"url": server.URL + "/silent"}, "live": wire.Object{"url": server.URL + "/live"},
	}}))
	session, err := k.NewSession(project)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var results []string
	r, err := k.Prompt(ctx, session.ID, Prompt{Text: "Check", Mode: "yolo", Emit: func(u Update) {
		if u.Kind == "tool_result" {
			results = append(results, u.Text)
		}
	}})
	if err != nil || r.Text != "Done." || len(results) != 6 || calls.Load() != 4 || cancels.Load() != 1 ||
		!strings.HasPrefix(results[0], "- history_search:") ||
		!strings.Contains(results[1], "silent:") || !strings.Contains(results[1], "timed out") || !strings.Contains(results[1], "mcp__live__check") ||
		!strings.Contains(results[2], "timed out") || !strings.Contains(results[3], "timed out") || !strings.Contains(results[4], "recovered") ||
		!strings.Contains(results[5], "MCP discovery timed out") {
		t.Fatalf("results %q, calls %d, cancellations %d, turn %+v, %v", results, calls.Load(), cancels.Load(), r, err)
	}
}

package ada

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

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

package plane

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPConfigRejectsPlaintextCredentials(t *testing.T) {
	for _, value := range []string{" bAsIc abc ", "Bearer abc", " sk-0123456789abcdef ", "fixtureCredential-0123456789-LongValue"} {
		var config ServerConfig
		data := `{"url":"https://example.test/mcp","headers":{"X-Fixture":"` + value + `"}}`
		if err := json.Unmarshal([]byte(data), &config); err == nil || !strings.Contains(err.Error(), "plaintext credential") {
			t.Errorf("header %q, error = %v", value, err)
		}
	}
}

func TestMCPConfigOAuthRedirectPort(t *testing.T) {
	for _, tc := range []struct {
		value   string
		port    int
		invalid bool
	}{
		{"18765.9", 18765, false},
		{"65535.9", 65535, false},
		{"-0.9", 0, false},
		{"false", 0, false},
		{"65536", 0, true},
		{"-1", 0, true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			var config ServerConfig
			data := `{"url":"https://example.test/mcp","oauth":{"redirect_port":` + tc.value + `}}`
			err := json.Unmarshal([]byte(data), &config)
			if tc.invalid {
				if err == nil || err.Error() != "oauth.redirect_port must be a port number" {
					t.Fatalf("invalid port error = %v", err)
				}
			} else if err != nil || !config.OAuth.Configured || config.OAuth.RedirectPort != tc.port {
				t.Fatalf("OAuth configuration = %+v, %v, want port %d", config.OAuth, err, tc.port)
			}
		})
	}
}

func TestMCPContentKeepsValidBlocksBesideFieldsWithWrongTypes(t *testing.T) {
	t.Run("tool result", func(t *testing.T) {
		var result mcp.CallToolResult
		raw := json.RawMessage(`{"isError":"no","content":[
			{"type":"text","text":7},
			{"type":"resource_link","uri":"mem://notes","name":{}},
			{"type":"image","mimeType":"image/png","data":[]},
			{"type":"audio","mimeType":[],"data":"ignored"},
			{"type":"image","mimeType":"image/png","data":"AQI"},
			{"type":"text","text":"keep this"}
		]}`)
		if err := json.Unmarshal(preserveMCPContent(raw), &result); err != nil {
			t.Fatal(err)
		}
		if result.IsError || len(result.Content) != 6 {
			t.Fatalf("content = %#v", result.Content)
		}
		link := result.Content[1].(*mcp.ResourceLink)
		image := result.Content[4].(*mcp.ImageContent)
		if result.Content[0].(*mcp.TextContent).Text != "" || link.URI != "mem://notes" || link.Name != "" ||
			len(result.Content[2].(*mcp.ImageContent).Data) != 0 || result.Content[3].(*mcp.AudioContent).MIMEType != "" ||
			string(image.Data) != "\x01\x02" || EncodeMCPImage(image.Data, image.Meta) != "AQI" ||
			result.Content[5].(*mcp.TextContent).Text != "keep this" {
			t.Fatalf("content = %#v", result.Content)
		}
	})
	t.Run("prompt", func(t *testing.T) {
		var result mcp.GetPromptResult
		raw := json.RawMessage(`{"description":[],"messages":[false,{"role":42,"content":[
			{"type":"resource","resource":{"uri":{},"mimeType":"text/plain","text":"embedded text"}},
			{"type":"text","text":"keep trailing text"}
		]}]}`)
		if err := json.Unmarshal(preserveMCPContent(raw), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Messages) != 2 || result.Messages[0].Content.(*mcp.TextContent).Text != "null" || result.Messages[1].Role != "" {
			t.Fatalf("messages = %#v", result.Messages)
		}
		content := PromptContent(result.Messages[1].Content)
		if len(content) != 2 || content[0].(*mcp.EmbeddedResource).Resource.Text != "embedded text" ||
			content[1].(*mcp.TextContent).Text != "keep trailing text" {
			t.Fatalf("prompt content = %#v", content)
		}
	})
	t.Run("resource read", func(t *testing.T) {
		var result mcp.ReadResourceResult
		raw := json.RawMessage(`{"cacheScope":true,"contents":[
			{"uri":null,"mimeType":[],"text":false,"blob":"AAEC"},
			{"uri":"mem://preview","mimeType":"IMAGE/PNG","blob":"AQ","_meta":{"trace":"fixture"}},
			{"uri":"mem://notes","text":"retained resource"}
		]}`)
		if err := json.Unmarshal(adaptMCPResult(raw), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Contents) != 3 || result.CacheScope != "" || result.Contents[0].MIMEType != "" ||
			string(result.Contents[0].Blob) != "\x00\x01\x02" || string(result.Contents[1].Blob) != "\x01" ||
			result.Contents[2].Text != "retained resource" {
			t.Fatalf("resources = %#v", result.Contents)
		}
		preview := result.Contents[1]
		if EncodeMCPImage(preview.Blob, preview.Meta) != "AQ" || preview.Meta["trace"] != "fixture" {
			t.Fatalf("preview = %#v", preview)
		}
	})
}

func TestMCPResponseTreatsNonArrayContentAsEmpty(t *testing.T) {
	tool := &mcp.CallToolResult{}
	const rawTool = `{"content":{"type":"text","text":"ignore"},"structuredContent":{"count":9007199254740993}}`
	if err := json.Unmarshal(adaptMCPResult(json.RawMessage(rawTool)), tool); err != nil {
		t.Fatal(err)
	}
	count, _ := tool.StructuredContent.(map[string]any)
	if len(tool.Content) != 0 || count["count"] != json.Number("9007199254740993") {
		t.Fatalf("tool result = %#v", tool)
	}
	var prompt mcp.GetPromptResult
	if err := json.Unmarshal(adaptMCPResult(json.RawMessage(`{"messages":{"role":"user"}}`)), &prompt); err != nil || len(prompt.Messages) != 0 {
		t.Fatalf("prompt result = %#v, error = %v", prompt, err)
	}
	var resource mcp.ReadResourceResult
	if err := json.Unmarshal(adaptMCPResult(json.RawMessage(`{"contents":false}`)), &resource); err != nil || len(resource.Contents) != 0 {
		t.Fatalf("resource result = %#v, error = %v", resource, err)
	}
}

func TestIdleProcessWaitsForFinalBorrower(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := NewMCPWithTransport(nil, "test")
		defer pool.Close()
		ctx := t.Context()
		local, remote := mcp.NewInMemoryTransports()
		info := &mcp.Implementation{Name: "test", Version: "1"}
		server, err := mcp.NewServer(info, nil).Connect(ctx, remote, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		client, err := mcp.NewClient(info, nil).Connect(ctx, local, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
		if err != nil {
			t.Fatal(err)
		}
		a, _ := pool.Borrow("test")
		a.stdioClosed = &atomic.Bool{}
		a.session.Store(client)
		a.discovery.Store(client.InitializeResult())
		a.Release()
		time.Sleep(pool.idleTimeout / 2)
		b, _ := pool.Borrow("test")
		time.Sleep(2 * pool.idleTimeout)
		err = client.Ping(ctx, nil)
		b.Release()
		if err != nil || a != b || b.session.Load() != client {
			t.Fatal("recycled a connection in use", err)
		}
		time.Sleep(pool.idleTimeout)
		synctest.Wait()
		if b.session.Load() != nil || client.Ping(ctx, nil) == nil {
			t.Fatal("idle transport was not closed")
		}
		next, _ := pool.Borrow("test")
		next.Release()
		if next.discovery.Load() == nil {
			t.Fatal("idle release discarded discovery data")
		}
	})
}

func TestMCPFormAndURLInput(t *testing.T) {
	count := 0
	ctx := WithElicitation(t.Context(), func(_ context.Context, server string, p mcp.ElicitParams) (*mcp.ElicitResult, error) {
		if server != "test" || p.Message == "" {
			t.Fatal(server, p)
		}
		count++
		return &mcp.ElicitResult{Action: "accept"}, nil
	})
	raw := json.RawMessage(`{"a":{"method":"elicitation/create","params":{"message":"pick","mode":"form","requestedSchema":{"type":"object"}}},"b":{"method":"elicitation/create","params":{"message":"verify","mode":"url","url":"https://example.com/"}}}`)
	got, err := fulfillMCPInputs(ctx, raw, "test", "")
	if err != nil || count != 2 || len(got) != 2 {
		t.Fatal(got, count, err)
	}
}

func TestMCPStdioHandshakeDeadline(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("test needs sleep")
	}
	pool := NewMCPWithTransport(nil, "test")
	defer pool.Close()
	conn, err := pool.Borrow("fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = conn.Connect(ctx, ServerConfig{}, "fixture", t.TempDir(), func() (*exec.Cmd, error) {
		return exec.CommandContext(t.Context(), sleep, "8"), nil
	}, nil, nil, nil)
	if err == nil || ctx.Err() != context.DeadlineExceeded || time.Since(start) > 2*time.Second {
		t.Fatalf("startup took %s, context %v, result %v", time.Since(start), ctx.Err(), err)
	}
}

func TestMCPStdioWriteDeadline(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("test needs sleep")
	}
	stdio, err := startMCPStdio(func() (*exec.Cmd, error) {
		return exec.CommandContext(t.Context(), sleep, "8"), nil
	}, mcpNotifications{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := stdio.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	stdio.stopStartup()
	params := json.RawMessage(`{"msg":"` + strings.Repeat("x", 2<<20) + `"}`)
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = conn.Write(ctx, &jsonrpc.Request{Method: "tools/call", Params: params})
	if err == nil || ctx.Err() != context.DeadlineExceeded || time.Since(start) > 2*time.Second || !stdio.closed.Load() {
		t.Fatalf("write took %s, context %v, result %v, closed %t", time.Since(start), ctx.Err(), err, stdio.closed.Load())
	}
}

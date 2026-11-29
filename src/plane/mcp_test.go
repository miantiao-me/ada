package plane

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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

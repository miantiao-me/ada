package plane

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpContentRequestKey struct{}

func preserveEmptyPromptArguments(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if params, ok := req.GetParams().(*mcp.GetPromptParams); ok && len(params.Arguments) == 0 {
			// Ada sends an empty object even when the prompt takes no arguments.
			// Override the SDK's omitempty tag at the final send, after retries.
			body := &struct {
				*mcp.GetPromptParams
				Arguments map[string]string `json:"arguments"`
			}{GetPromptParams: params, Arguments: map[string]string{}}
			req = &mcp.ClientRequest[mcp.Params]{Session: req.GetSession().(*mcp.ClientSession), Params: body, ID: req.GetID()}
		}
		return next(ctx, method, req)
	}
}

func markMCPContentRequest(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		switch method {
		case "tools/call", "tools/list", "prompts/get", "resources/read", "prompts/list", "resources/list", "server/discover":
			ctx = context.WithValue(ctx, mcpContentRequestKey{}, method)
		default:
			if ctx.Value(mcpContentRequestKey{}) != nil {
				ctx = context.WithValue(ctx, mcpContentRequestKey{}, "")
			}
		}
		return next(ctx, method, req)
	}
}

const promptArrayID = "app.agili.ada/prompt-content"

func PromptContent(content mcp.Content) []mcp.Content {
	//lint:ignore SA1019 ToolResultContent is the SDK's nested block container for normalizeMCPPrompt.
	if grouped, ok := content.(*mcp.ToolResultContent); ok && grouped.ToolUseID == promptArrayID {
		return grouped.Content
	}
	return []mcp.Content{content}
}

// Ada renders each block independently. Adapt unknown blocks and invalid
// string fields before the SDK decodes the response as one typed result.
func preserveMCPContent(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, []byte(`"content"`)) && !bytes.Contains(raw, []byte(`"messages"`)) &&
		!bytes.Contains(raw, []byte(`"contents"`)) && !bytes.Contains(raw, []byte(`"isError"`)) &&
		!bytes.Contains(raw, []byte(`"description"`)) && !bytes.Contains(raw, []byte(`\u`)) {
		return raw
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(raw, &result) != nil {
		return raw
	}
	changed := dropMCPNonStrings(result, "description")
	if value := string(result["isError"]); value != "" && value != "true" && value != "false" {
		delete(result, "isError")
		changed = true
	}
	for _, field := range []struct {
		name      string
		normalize func(json.RawMessage) json.RawMessage
	}{
		{"messages", normalizeMCPMessage},
		{"contents", normalizeMCPResource},
		{"content", normalizeMCPBlock},
	} {
		if content := normalizeMCPArray(result[field.name], field.normalize); content != nil {
			result[field.name] = content
			changed = true
		}
	}
	if !changed {
		return raw
	}
	packed, _ := json.Marshal(result)
	return packed
}

func normalizeMCPMessage(raw json.RawMessage) json.RawMessage {
	var message map[string]json.RawMessage
	_ = json.Unmarshal(raw, &message)
	if message == nil {
		message = make(map[string]json.RawMessage)
	}
	changed := dropMCPNonStrings(message, "role")
	if content := normalizeMCPPrompt(message["content"]); content != nil {
		message["content"] = content
		changed = true
	}
	if !changed {
		return nil
	}
	packed, _ := json.Marshal(message)
	return packed
}

// The SDK expects one block per prompt message. Group arrays in the SDK's
// nested content type so rendering can still recover every block in order.
func normalizeMCPPrompt(content json.RawMessage) json.RawMessage {
	if len(content) == 0 || content[0] != '[' {
		return normalizeMCPBlock(content)
	}
	if blocks := normalizeMCPArray(content, normalizeMCPBlock); blocks != nil {
		content = blocks
	}
	grouped, _ := json.Marshal(wire.Object{"type": "tool_result", "toolUseId": promptArrayID, "content": content})
	return grouped
}

func normalizeMCPArray(raw json.RawMessage, normalize func(json.RawMessage) json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var blocks []json.RawMessage
	if raw[0] != '[' || json.Unmarshal(raw, &blocks) != nil {
		return json.RawMessage(`[]`)
	}
	changed := false
	for i, block := range blocks {
		if content := normalize(block); content != nil {
			blocks[i] = content
			changed = true
		}
	}
	if !changed {
		return nil
	}
	packed, _ := json.Marshal(blocks)
	return packed
}

func normalizeMCPBlock(raw json.RawMessage) json.RawMessage {
	var block map[string]json.RawMessage
	_ = json.Unmarshal(raw, &block)
	var kind string
	_ = json.Unmarshal(block["type"], &kind)
	changed := dropMCPNonStrings(block, "text", "uri", "name", "title", "description", "mimeType", "data")
	switch kind {
	case "text", "resource_link":
	case "image", "audio":
		var mime string
		_ = json.Unmarshal(block["mimeType"], &mime)
		if kind == "image" && MCPImageType(mime) {
			changed = normalizeMCPImageData(block, "data") || changed
		} else if block["data"] != nil {
			// Labels need no data. Skip decoding bytes that won't be rendered.
			delete(block, "data")
			changed = true
		}
	case "resource":
		if resource := normalizeMCPResource(block["resource"]); resource != nil {
			block["resource"] = resource
			changed = true
		}
	default:
		var value any
		_ = wire.NewExactDecoder(bytes.NewReader(raw)).Decode(&value)
		value = wire.NormalizeJSONNumbers(value, false)
		text, _ := json.Marshal(&mcp.TextContent{Text: wire.EscapedJSON(value)})
		return text
	}
	if !changed {
		return nil
	}
	packed, _ := json.Marshal(block)
	return packed
}

func dropMCPNonStrings(object map[string]json.RawMessage, keys ...string) bool {
	changed := false
	for _, key := range keys {
		if raw := object[key]; len(raw) > 0 && raw[0] != '"' {
			delete(object, key)
			changed = true
		}
	}
	return changed
}

func MCPImageType(mime string) bool {
	switch strings.ToLower(mime) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

const mcpImageSourceMeta = "app.agili.ada/image-source"

// EncodeMCPImage returns the image data as supplied by the server.
func EncodeMCPImage(data []byte, meta mcp.Meta) string {
	if encoded, ok := meta[mcpImageSourceMeta].(string); ok {
		return encoded
	}
	return base64.StdEncoding.EncodeToString(data)
}

func normalizeMCPImageData(object map[string]json.RawMessage, field string) bool {
	var encoded string
	if json.Unmarshal(object[field], &encoded) != nil || encoded == "" {
		return false
	}
	padded := encoded
	length := len(encoded) - strings.Count(encoded, "\r") - strings.Count(encoded, "\n")
	if remainder := length % 4; (remainder == 2 || remainder == 3) && !strings.ContainsRune(encoded, '=') {
		padded += strings.Repeat("=", 4-remainder)
	}
	_, err := base64.StdEncoding.Strict().DecodeString(padded)
	if err == nil && padded == encoded && length == len(encoded) {
		return false
	}
	// Preserve the original spelling and keep invalid image data from making
	// the SDK reject other content in the same result.
	var meta map[string]json.RawMessage
	_ = json.Unmarshal(object["_meta"], &meta)
	if meta == nil {
		meta = make(map[string]json.RawMessage)
	}
	meta[mcpImageSourceMeta] = object[field]
	if err != nil {
		padded = ""
	}
	object[field], _ = json.Marshal(padded)
	object["_meta"], _ = json.Marshal(meta)
	return true
}

func normalizeMCPResource(raw json.RawMessage) json.RawMessage {
	var resource map[string]json.RawMessage
	_ = json.Unmarshal(raw, &resource)
	if resource == nil {
		return json.RawMessage(`{"blob":""}`)
	}
	changed := dropMCPNonStrings(resource, "uri", "mimeType", "text", "blob")
	text, blob := resource["text"], resource["blob"]
	switch {
	case text != nil:
		if blob != nil {
			delete(resource, "blob")
			changed = true
		}
	case blob != nil:
		var mime string
		_ = json.Unmarshal(resource["mimeType"], &mime)
		if MCPImageType(mime) {
			changed = normalizeMCPImageData(resource, "blob") || changed
		} else if normalized := normalizeMCPBinaryPlaceholder(resource, blob, mime); normalized != nil {
			return normalized
		}
	default:
		// Missing text renders as a zero-byte resource. Empty text renders as a line.
		resource["blob"] = json.RawMessage(`""`)
		changed = true
	}
	if !changed {
		return nil
	}
	packed, _ := json.Marshal(resource)
	return packed
}

func normalizeMCPBinaryPlaceholder(resource map[string]json.RawMessage, blob json.RawMessage, mime string) json.RawMessage {
	var encoded string
	if json.Unmarshal(blob, &encoded) != nil || encoded == "" {
		return nil
	}
	// The SDK strips line breaks while decoding. Ada counts the original
	// encoded bytes for binary resource labels.
	if !strings.ContainsAny(encoded, "\r\n") {
		if _, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded))); err == nil {
			return nil
		}
	}
	var uri string
	_ = json.Unmarshal(resource["uri"], &uri)
	size := base64.StdEncoding.DecodedLen(len(encoded))
	if len(encoded)%4 == 0 {
		unpadded := strings.TrimSuffix(strings.TrimSuffix(encoded, "="), "=")
		size -= len(encoded) - len(unpadded)
	}
	delete(resource, "blob")
	resource["text"], _ = json.Marshal(fmt.Sprintf("[resource %s: %s, %d bytes]", uri, cmp.Or(mime, "application/octet-stream"), size))
	packed, _ := json.Marshal(resource)
	return packed
}

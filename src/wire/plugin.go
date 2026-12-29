package wire

import (
	"encoding/json"
	"maps"
	"strings"
)

func DecodePluginMessages(values []any) ([]Message, error) {
	var decoded []struct {
		Message
		Content []any `json:"content"`
	}
	data, err := EncodeJSON(values)
	if err != nil {
		return nil, err
	}
	if err := UnmarshalExact(data, &decoded); err != nil {
		return nil, err
	}
	messages := make([]Message, len(decoded))
	for i, value := range decoded {
		blocks, err := DecodePluginContent(value.Content)
		if err != nil {
			return nil, err
		}
		messages[i] = value.Message
		messages[i].Content = blocks
	}
	return messages, nil
}

func DecodePluginContent(values []any) ([]Block, error) {
	if values == nil {
		return nil, nil
	}
	blocks := make([]Block, len(values))
	for i, value := range values {
		raw := Obj(value)
		canonical := value
		if Obj(raw["citations"]) != nil {
			// Document citation settings are an object, unlike the citations in a model reply.
			fields := maps.Clone(raw)
			delete(fields, "citations")
			canonical = fields
		}
		// Native Anthropic blocks preserve ordering and metadata in pluginInput.
		// Other providers consume the normalized tool result.
		if parts, ok := raw["content"].([]any); ok && raw["type"] == "tool_result" {
			var text strings.Builder
			var media []Block
			for _, item := range parts {
				part := Obj(item)
				switch kind := Str(part["type"]); kind {
				case "text":
					text.WriteString(Str(part["text"]))
				case "image", "document", "audio":
					media = append(media, Block{Type: kind, Title: Str(part["title"]), Name: Str(part["name"]), Source: Obj(part["source"])})
				}
			}
			result := ToolResultBlock(Str(raw["tool_use_id"]), text.String(), raw["is_error"] == true, media)
			result.pluginInput = raw
			blocks[i] = result
			continue
		}
		data, err := EncodeJSON(canonical)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &blocks[i]); err != nil {
			return nil, err
		}
		if blocks[i].Type != "" {
			blocks[i].pluginInput = raw
		}
	}
	return blocks, nil
}

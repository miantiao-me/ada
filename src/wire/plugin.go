package wire

import (
	"encoding/json"
	"maps"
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

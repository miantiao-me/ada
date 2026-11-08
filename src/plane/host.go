package plane

import (
	"errors"

	"github.com/miantiao-me/ada/src/wire"
)

const pluginTokens = 4096

func PluginModelRequest(input wire.Object, reasoning bool) (wire.Request, error) {
	request := wire.Request{
		System:    wire.Str(input["system"]),
		Effort:    wire.Str(input["effort"]),
		Stream:    true,
		MaxTokens: pluginTokens,
	}
	if reasoning {
		request.MaxTokens = 16384
	}
	tokens := wire.IntOr(input["max_tokens"], int64(request.MaxTokens))
	request.MaxTokens = int(min(max(tokens, 1), 1<<20))
	if request.Effort == "" && reasoning {
		request.Effort = "medium"
		if request.MaxTokens <= pluginTokens {
			request.Effort = "low"
		}
	}

	if prompt := wire.Str(input["prompt"]); prompt != "" {
		request.Messages = []wire.Message{{Role: "user", Content: []wire.Block{{Type: "text", Text: prompt}}}}
		return request, nil
	}
	for _, raw := range wire.Arr(input["messages"]) {
		message := wire.Obj(raw)
		role := wire.Str(message["role"])
		if role != "user" && role != "assistant" {
			return wire.Request{}, errors.New(`each message needs role "user" or "assistant"`)
		}
		content, ok := message["content"]
		if !ok {
			return wire.Request{}, errors.New("each message needs content")
		}
		var blocks []wire.Block
		switch content := content.(type) {
		case string:
			blocks = []wire.Block{{Type: "text", Text: content}}
		case []any:
			var err error
			blocks, err = wire.DecodePluginContent(content)
			if err != nil {
				return wire.Request{}, errors.New("message content must be a string or a list of content blocks")
			}
		default:
			return wire.Request{}, errors.New("message content must be a string or a list of content blocks")
		}
		request.Messages = append(request.Messages, wire.Message{Role: role, Content: blocks})
	}
	if len(request.Messages) == 0 {
		return wire.Request{}, errors.New("prompt or messages is required")
	}
	return request, nil
}

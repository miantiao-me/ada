package wire

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

func Anthropic(r Request) Object {
	inline, fallbacks := AnthropicFeatures(r.ModelRef)
	// Mock requests use this wire format even when the model has a different API.
	modelAPI := cmp.Or(r.ModelAPI, "anthropic-messages")
	tools := make([]Object, 0, len(r.Tools))
	additions := make(map[string]Object)
	for _, t := range r.Tools {
		definition := Object{"name": t.Name, "description": t.Description, "input_schema": t.Schema, "eager_input_streaming": true}
		if t.Deferred && inline {
			additions[t.Name] = definition
		} else {
			tools = append(tools, definition)
		}
	}
	messages := make([]Object, 0, len(r.Messages))
	for _, m := range r.Messages {
		if m.Role == "system" {
			blocks := make([]Object, 0, len(m.ToolAdditions))
			for _, name := range m.ToolAdditions {
				if t, ok := additions[name]; ok {
					blocks = append(blocks, Object{"type": "tool_addition", "tool": Object{"type": "tool_definition", "definition": t}})
				}
			}
			if len(blocks) > 0 {
				messages = append(messages, Object{"role": m.Role, "content": blocks})
			}
			continue
		}
		fromModel := m.modelMatcher(modelAPI, r.ModelRef)
		b := make([]any, 0, len(m.Content))
		for _, part := range m.Content {
			same := fromModel(part)
			raw := part.nativeAnthropicContent()
			if anthropicOpaque(part.Type) && (!same || raw == nil) {
				continue
			}
			if part.Type == "thinking" && (!same || part.Signature == "") {
				continue
			}
			if part.Type == "text" && part.Text == "" {
				continue
			}
			if raw != nil {
				b = append(b, anthropicNativeBlock(part, raw))
				continue
			}
			part.Opaque = nil
			part.ItemID = ""
			part.GeminiID = ""
			part.GeminiSignature = ""
			part.ReasoningField = ""
			part.providerFields = anthropicPublicFields(part.providerFields)
			if part.Type != "thinking" {
				part.Signature = ""
			}
			if part.Type == "tool_use" {
				tool := Object{"type": "tool_use", "id": anthropicToolID(part.ID), "name": part.Name, "input": part.ToolInput()}
				maps.Copy(tool, part.providerFields)
				b = append(b, tool)
				continue
			}
			if part.Type == "tool_result" {
				part.ToolID = anthropicToolID(part.ToolID)
				text, media := part.ToolResultContent()
				part.Content, part.Images, part.Attachments = text, nil, nil
				if len(media) > 0 {
					part.Content = anthropicToolResultParts(text, media)
				}
			}
			b = append(b, anthropicMedia(part))
		}
		if len(b) > 0 {
			messages = append(messages, Object{"role": m.Role, "content": b})
		}
	}
	o := Object{"model": r.Model, "messages": messages, "max_tokens": r.MaxTokens, "stream": r.Stream, "system": []Object{{"type": "text", "text": r.System}}}
	if len(r.Tools) > 0 {
		o["tools"] = tools
	}
	if r.AllowReasoning {
		o["thinking"] = Object{"type": "adaptive", "display": "summarized"}
		if r.Effort != "" {
			o["output_config"] = Object{"effort": r.Effort}
		}
	}
	if r.PromptCache != "off" {
		marker := cacheMarker(r.PromptCache)
		o["cache_control"] = marker
		o["system"] = []Object{{"type": "text", "text": r.System, "cache_control": marker}}
	}
	if fallbacks {
		o["fallbacks"] = "default"
	}
	if r.FastTier == "fast" {
		o["speed"] = "fast"
	}
	return o
}

func anthropicNativeBlock(part Block, content Object) Object {
	raw := anthropicPublicFields(content)
	switch part.Type {
	case "tool_use":
		raw["id"] = anthropicToolID(part.ID)
	case "tool_result":
		raw["tool_use_id"] = anthropicToolID(part.ToolID)
		_, images := raw["images"]
		_, attachments := raw["attachments"]
		if images || attachments {
			delete(raw, "images")
			delete(raw, "attachments")
			text := Str(part.Content)
			part.Content = nil
			_, media := part.ToolResultContent()
			raw["content"] = anthropicToolResultParts(text, media)
		}
	}
	return raw
}

func anthropicPublicFields(content Object) Object {
	raw := maps.Clone(content)
	for key := range raw {
		if strings.HasPrefix(key, "_") {
			delete(raw, key)
		}
	}
	return raw
}

func anthropicToolResultParts(text string, media []Block) []Block {
	parts := make([]Block, 0, len(media)+1)
	if text != "" {
		parts = append(parts, Block{Type: "text", Text: text})
	}
	for _, item := range media {
		if item.Type == "image" {
			item.Title = ""
		}
		parts = append(parts, anthropicMedia(item))
	}
	return parts
}

func anthropicMedia(part Block) Block {
	if part.Source != nil {
		part.Source = maps.Clone(part.Source)
		if part.Title == "" && (part.Type == "document" || part.Type == "audio") {
			part.Title = Str(part.Source["name"])
		}
		delete(part.Source, "name")
	}
	return part
}

func cacheMarker(ttl string) Object {
	marker := Object{"type": "ephemeral"}
	if ttl == "1h" {
		marker["ttl"] = ttl
	}
	return marker
}

func AnthropicFeatures(ref string) (inline, fallbacks bool) {
	switch ref {
	case "anthropic/claude-opus-5-5", "anthropic/claude-fable-5-2", "anthropic/claude-fable-5-1", "anthropic/claude-opus-5",
		"anthropic/claude-sonnet-5-5", "anthropic/claude-mythos-5-2", "anthropic/claude-mythos-5-1":
		return true, true
	case "anthropic/claude-opus-4-8", "anthropic/claude-fable-5", "anthropic/claude-mythos-5", "anthropic/claude-haiku-5-5":
		return true, false
	default:
		return false, false
	}
}

func anthropicToolID(id string) string {
	if id == "" {
		return "toolu_empty"
	}
	return cleanToolID(id[:min(len(id), 64)])
}

func (d *decoder) anthropicUsage(v Object, initial bool) {
	if speed := Str(v["speed"]); initial || speed != "" {
		d.result.Fast = speed == "fast"
	}
	if output := Int(v["output_tokens"]); initial || output > 0 {
		d.result.OutputTokens = output
	}
	if input := Int(v["input_tokens"]); initial || input > 0 {
		if initial {
			d.result.CacheRead, d.result.CacheWrite = 0, 0
		}
		d.result.CacheRead = int(IntOr(v["cache_read_input_tokens"], int64(d.result.CacheRead)))
		d.result.CacheWrite = int(IntOr(v["cache_creation_input_tokens"], int64(d.result.CacheWrite)))
		d.result.InputTokens = input + d.result.CacheRead + d.result.CacheWrite
	}
}

func anthropicOpaque(kind string) bool {
	switch kind {
	case "redacted_thinking", "fallback", "server_tool_use", "web_search_tool_result", "web_fetch_tool_result":
		return true
	default:
		return false
	}
}

type anthropicBlock struct {
	text, signature, input strings.Builder
}

func (d *decoder) handleAnthropic(o Object, stream bool) error {
	i := max(0, Int(o["index"]))
	switch Str(o["type"]) {
	case "message_start":
		message := Obj(o["message"])
		d.result.ID = Str(message["id"])
		d.model(Str(message["model"]))
		d.anthropicUsage(Obj(message["usage"]), true)
	case "content_block_start":
		if b := d.startAnthropicBlock(i, Obj(o["content_block"])); b != nil {
			if d.anthropicBlocks == nil {
				d.anthropicBlocks = make(map[int]*anthropicBlock)
			}
			part := &anthropicBlock{}
			part.text.WriteString(b.Text)
			d.anthropicBlocks[i] = part
			d.anthropicMaxIndex = max(d.anthropicMaxIndex, i)
		}
	case "content_block_delta":
		d.anthropicDelta(i, Obj(o["delta"]))
	case "content_block_stop":
		d.finishAnthropicBlock(i)
	case "message_delta":
		if stop := Str(Obj(o["delta"])["stop_reason"]); stop != "" {
			d.result.Stop = stop
		}
		d.anthropicUsage(Obj(o["usage"]), false)
	case "message_stop":
		d.done = true
	case "error":
		e := Obj(o["error"])
		kind := Str(e["type"])
		d.retryableFailure = kind == "overloaded_error"
		return fmt.Errorf("%s: %s", kind, Str(e["message"]))
	default:
		if !stream {
			d.result.ID = Str(o["id"])
			d.model(Str(o["model"]))
			for i, content := range Arr(o["content"]) {
				if b := d.startAnthropicBlock(i, Obj(content)); b != nil {
					d.emitDelta("text", b.Text)
					d.emitDelta("thinking", b.Thinking)
				}
			}
			d.result.Stop = Str(o["stop_reason"])
			d.anthropicUsage(Obj(o["usage"]), true)
		}
	}
	return nil
}

func (d *decoder) startAnthropicBlock(i int, content Object) *Block {
	if content == nil {
		return nil
	}
	d.gotOutput = true
	kind := Str(content["type"])
	delete(d.blocks, i)
	b := d.block(i, kind)
	switch kind {
	case "tool_use":
		d.flushDeltas()
		b.ID, b.Name, b.Input = Str(content["id"]), Str(content["name"]), Obj(content["input"])
	case "text":
		b.Text = Str(content["text"])
		b.Citations = slices.Clone(Arr(content["citations"]))
	case "thinking":
		b.Signature = Str(content["signature"])
		b.Thinking = Str(content["thinking"])
	default:
		b.Opaque = maps.Clone(content)
		return &b.Block
	}
	b.retainProviderFields(content)
	return &b.Block
}

func (d *decoder) anthropicDelta(i int, delta Object) {
	part := d.anthropicBlocks[i]
	if part == nil {
		if i >= d.anthropicMaxIndex {
			return
		}
		// Deltas in a gap can be shown, but only a block start can create saved content.
		part = &anthropicBlock{}
	}
	deltaType := Str(delta["type"])
	switch deltaType {
	case "text_delta", "thinking_delta":
		kind := strings.TrimSuffix(deltaType, "_delta")
		text := Str(delta[kind])
		part.text.WriteString(text)
		d.emitDelta(kind, text)
	case "input_json_delta":
		part.input.WriteString(Str(delta["partial_json"]))
	case "signature_delta":
		part.signature.WriteString(Str(delta["signature"]))
	case "citations_delta":
		if b, citation := d.blocks[i], delta["citation"]; b != nil && b.Type == "text" && citation != nil {
			b.Citations = append(b.Citations, citation)
		}
	}
}

func (d *decoder) finishAnthropicBlock(i int) {
	part := d.anthropicBlocks[i]
	if part == nil {
		return
	}
	b := d.blocks[i]
	switch b.Type {
	case "text":
		b.Text = part.text.String()
	case "thinking":
		b.Thinking = part.text.String()
		if part.signature.Len() != 0 {
			b.Signature = part.signature.String()
		}
	case "tool_use", "server_tool_use":
		var input Object
		if raw := part.input.String(); strings.Trim(raw, " \t\r\n") != "" {
			input = parseToolArguments(raw)
			if input == nil {
				id := b.ID
				if b.Type == "server_tool_use" {
					id = Str(b.Opaque["id"])
				}
				d.invalidToolInput(id, raw)
			}
		}
		if b.Type == "server_tool_use" {
			b.Opaque["input"] = argumentObject(input)
		} else {
			b.Input = argumentObject(input)
		}
	}
	*part = anthropicBlock{}
}

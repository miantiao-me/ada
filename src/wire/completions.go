package wire

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

func Completions(r Request) Object {
	messages := []Object{{"role": "system", "content": r.System}}
	idLimit := 64
	if r.OpenAIChat {
		idLimit = 40
	}
	for _, m := range r.Messages {
		switch m.Role {
		case "user":
			messages = appendCompletionsUser(messages, m.Content, idLimit)
		case "assistant":
			if next := completionsAssistant(m, r.ModelRef, idLimit); next != nil {
				messages = append(messages, next)
			}
		}
	}
	o := Object{"model": r.Model, "messages": messages, "stream": r.Stream, "max_completion_tokens": r.MaxTokens}
	if r.Stream {
		o["stream_options"] = Object{"include_usage": true}
	}
	tools := make([]Object, 0, len(r.Tools))
	for _, t := range r.Tools {
		tools = append(tools, Object{"type": "function", "function": Object{"name": t.Name, "description": t.Description, "parameters": t.Schema}})
	}
	if len(tools) > 0 {
		o["tools"] = tools
	}
	return o
}

func completionsAssistant(m Message, ref string, idLimit int) Object {
	msg := Object{"role": "assistant", "content": nil}
	fromModel := m.modelMatcher("openai-completions", ref)
	var text strings.Builder
	var calls []Object
	for _, b := range m.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "thinking":
			if fromModel(b) {
				switch b.ReasoningField {
				case "reasoning_content", "reasoning", "reasoning_text":
					msg[b.ReasoningField] = b.Thinking
				}
			}
		case "tool_use":
			calls = append(calls, Object{"id": toolID(b.ID, idLimit), "type": "function", "function": Object{"name": b.Name, "arguments": EscapeJSONControls(JSON(b.ToolInput()))}})
		}
	}
	if text.Len() == 0 && len(calls) == 0 {
		return nil
	}
	if text.Len() > 0 {
		msg["content"] = text.String()
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	return msg
}

func appendCompletionsUser(messages []Object, blocks []Block, idLimit int) []Object {
	var text strings.Builder
	var media, toolMedia []Object
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if text.Len() > 0 {
				text.WriteString("\n\n")
			}
			text.WriteString(b.Text)
		case "tool_result":
			id := toolID(b.ToolID, idLimit)
			output, attached := b.ToolResultContent()
			if b.IsError {
				output = "[tool error]\n" + output
			}
			if len(attached) > 0 {
				noun := "image"
				if len(b.Attachments) > 0 || len(b.Images) == 0 && slices.ContainsFunc(attached, func(part Block) bool {
					return part.Type != "image"
				}) {
					noun = "attachment"
				}
				if len(attached) > 1 {
					noun += "s"
				}
				output += fmt.Sprintf("\n[%d %s attached in the next message]", len(attached), noun)
				toolMedia = append(toolMedia, Object{"type": "text", "text": "Media returned by tool call " + id + ":"})
				for _, part := range attached {
					if item := completionsMedia(part); item != nil {
						toolMedia = append(toolMedia, item)
					}
				}
			}
			messages = append(messages, Object{"role": "tool", "tool_call_id": id, "content": output})
		default:
			if item := completionsMedia(b); item != nil {
				media = append(media, item)
			}
		}
	}
	if len(toolMedia) > 0 {
		messages = append(messages, Object{"role": "user", "content": toolMedia})
	}
	prompt := text.String()
	if len(media) > 0 {
		if prompt != "" {
			media = append([]Object{{"type": "text", "text": prompt}}, media...)
		}
		messages = append(messages, Object{"role": "user", "content": media})
	} else if prompt != "" {
		messages = append(messages, Object{"role": "user", "content": prompt})
	}
	return messages
}

func completionsMedia(b Block) Object {
	switch b.inlineMediaKind() {
	case "image":
		return Object{"type": "image_url", "image_url": Object{"url": imageURL(b)}}
	case "document":
		return Object{"type": "file", "file": Object{"filename": documentName(b), "file_data": imageURL(b)}}
	case "audio":
		if format := audioFormat(b); format != "" {
			return Object{"type": "input_audio", "input_audio": Object{"data": b.Source["data"], "format": format}}
		}
	}
	return nil
}

// MarkCompletionsCache sets explicit cache points for Claude-compatible proxies.
func MarkCompletionsCache(messages []Object, ttl string) {
	if len(messages) == 0 {
		return
	}
	marker := cacheMarker(ttl)
	mark := func(msg Object) {
		if content, ok := msg["content"].(string); ok {
			msg["content"] = []Object{{"type": "text", "text": content, "cache_control": marker}}
		}
	}
	mark(messages[0])
	for i := len(messages) - 1; i > 0; i-- {
		if messages[i]["role"] == "user" {
			mark(messages[i])
			break
		}
	}
}

func (d *decoder) handleCompletions(o Object, stream bool) {
	d.result.ID = cmp.Or(d.result.ID, Str(o["id"]))
	d.model(Str(o["model"]))
	d.completionsUsage(Obj(o["usage"]))
	d.completionsTier(o)
	for _, v := range Arr(o["choices"]) {
		c := Obj(v)
		d.completionsUsage(Obj(c["usage"]))
		b := Obj(c["message"])
		if stream {
			b = Obj(c["delta"])
		}
		for _, field := range [...]string{"reasoning_content", "reasoning", "reasoning_text"} {
			if reasoning := Str(b[field]); reasoning != "" {
				d.text(-2, "thinking", reasoning)
				d.blocks[-2].ReasoningField = field
				break
			}
		}
		d.text(-1, "text", Str(b["content"]))
		for n, t := range Arr(b["tool_calls"]) {
			t := Obj(t)
			f := Obj(t["function"])
			if stream {
				index := IntOr(t["index"], int64(d.nextCompletionsCall))
				n = int(min(max(index, 0), 1<<16))
				d.nextCompletionsCall = min(max(d.nextCompletionsCall, n+1), 1<<16)
			}
			name := Str(f["name"])
			if prior := d.blocks[n]; name != "" && (prior == nil || prior.Name == "") {
				d.toolStart()
			}
			d.tool(n, Str(t["id"]), name, Str(f["arguments"]), nil)
		}
		finish := Str(c["finish_reason"])
		if finish == "" {
			continue
		}
		d.done = true
		switch finish {
		case "length":
			d.result.Stop = "max_tokens"
		case "content_filter":
			d.result.Stop = "refusal"
		case "tool_calls", "function_call":
			d.result.Stop = "tool_use"
		default:
			d.result.Stop = "end_turn"
		}
	}
}

func (d *decoder) completionsUsage(usage Object) {
	input := Int(usage["prompt_tokens"])
	output := Int(usage["completion_tokens"])
	if input == 0 && output == 0 {
		return
	}
	d.result.InputTokens = input
	d.result.OutputTokens = output
	cached := 0
	if details := Obj(usage["prompt_tokens_details"]); details != nil {
		cached = Int(details["cached_tokens"])
		d.result.CacheWrite = Int(details["cache_write_tokens"])
	}
	if cached == 0 {
		cached = Int(usage["prompt_cache_hit_tokens"])
	}
	d.result.CacheRead = cached
	if cost, ok := Float(usage["cost"]); ok {
		d.result.Cost = cost
	}
}

func (d *decoder) completionsTier(o Object) {
	if tier := Str(o["service_tier"]); tier != "" {
		d.result.Fast = tier == "priority" || tier == "fast" || tier == "ultrafast"
		return
	}
	gateway := Obj(Obj(o["provider_metadata"])["gateway"])
	if speed := Str(Obj(gateway["routing"])["speed"]); speed != "" {
		d.result.Fast = speed == "fast"
	} else if tier := Str(gateway["serviceTier"]); tier != "" {
		d.result.Fast = tier == "priority"
	}
}

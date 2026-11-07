package wire

import (
	"cmp"
	"fmt"
	"strings"
)

func Responses(r Request) Object {
	o := Object{"model": r.Model, "instructions": r.System, "input": responsesInput(r), "stream": r.Stream, "max_output_tokens": r.MaxTokens, "store": false, "parallel_tool_calls": true}
	if r.CacheKey != "" {
		o["prompt_cache_key"] = r.CacheKey
	}
	tools := make([]Object, 0, len(r.Tools))
	for _, t := range r.Tools {
		tools = append(tools, Object{"type": "function", "name": t.Name, "description": t.Description, "parameters": t.Schema, "strict": false})
	}
	if len(tools) > 0 {
		o["tools"] = tools
		o["tool_choice"] = "auto"
	}
	if r.AllowReasoning {
		o["include"] = []string{"reasoning.encrypted_content"}
		if !r.SkipReasoningEffort {
			reasoning := Object{"summary": "auto"}
			if r.Effort != "" {
				reasoning["effort"] = r.Effort
			}
			o["reasoning"] = reasoning
		}
	}
	if r.FastTier != "" {
		o["service_tier"] = r.FastTier
	}
	return o
}

func responsesInput(r Request) []Object {
	input := make([]Object, 0)
	for _, m := range r.Messages {
		switch m.Role {
		case "user":
			var parts []Object
			for _, b := range m.Content {
				switch b.Type {
				case "tool_result":
					input = append(input, Object{"type": "function_call_output", "call_id": toolID(b.ToolID, 64), "output": responsesToolOutput(b)})
				case "text":
					parts = append(parts, Object{"type": "input_text", "text": b.Text})
				case "image", "document":
					if part := responsesMedia(b); part != nil {
						parts = append(parts, part)
					}
				}
			}
			if len(parts) > 0 {
				input = append(input, Object{"role": "user", "content": parts})
			}
		case "assistant":
			fromModel := m.modelMatcher("openai-responses", r.ModelRef)
			for _, b := range m.Content {
				same := fromModel(b)
				var item Object
				switch b.Type {
				case "thinking":
					if same && len(b.Opaque) > 0 {
						input = append(input, b.Opaque)
					}
					continue
				case "text":
					if b.Text == "" {
						continue
					}
					item = Object{"type": "message", "role": "assistant", "content": []Object{{"type": "output_text", "text": b.Text}}, "status": "completed"}
				case "tool_use":
					item = Object{"type": "function_call", "call_id": toolID(b.ID, 64), "name": b.Name, "arguments": EscapeJSONControls(JSON(b.ToolInput()))}
				default:
					continue
				}
				if same && b.ItemID != "" {
					item["id"] = b.ItemID
				}
				input = append(input, item)
			}
		}
	}
	return input
}

func responsesToolOutput(b Block) any {
	content, media := b.ToolResultContent()
	if b.IsError {
		content = "[tool error]\n" + content
	}
	var items []Object
	for _, b := range media {
		if item := responsesMedia(b); item != nil {
			items = append(items, item)
		}
	}
	if len(items) == 0 {
		return content
	}
	if content != "" {
		items = append([]Object{{"type": "input_text", "text": content}}, items...)
	}
	return items
}

func responsesMedia(b Block) Object {
	switch b.inlineMediaKind() {
	case "image":
		return Object{"type": "input_image", "image_url": imageURL(b)}
	case "document":
		return Object{"type": "input_file", "filename": documentName(b), "file_data": imageURL(b)}
	}
	return nil
}

type responseItem struct {
	kind, callID, name string
	text, args         strings.Builder
}

func (d *decoder) responseItem(idx int) *responseItem {
	if d.responseItems == nil {
		d.responseItems = make(map[int]*responseItem)
	}
	if d.responseItems[idx] == nil {
		d.responseItems[idx] = &responseItem{}
	}
	return d.responseItems[idx]
}

func (d *decoder) handleResponses(o Object, stream bool) error {
	typ := Str(o["type"])
	switch typ {
	case "response.completed", "response.incomplete", "response.done":
		d.done = true
		return d.finishResponses(Obj(o["response"]), stream)
	case "response.failed":
		return d.responseFailure(Obj(o["response"])["error"], "unknown error")
	case "error":
		// A gateway diagnostic can follow the failed response without changing its retry classification.
		code, ok := o["code"].(string)
		if !ok {
			code = "error"
		}
		d.modelNotFound = d.modelNotFound || code == "model_not_found"
		return fmt.Errorf("%s: %s", code, Str(o["message"]))
	}
	if !stream {
		// A standalone delta cannot complete a request or be emitted before a retry.
		return d.finishResponses(o, false)
	}
	idx := min(max(Int(o["output_index"]), 0), 1<<20)
	switch typ {
	case "response.created", "response.in_progress":
		response := Obj(o["response"])
		d.result.ID = cmp.Or(Str(response["id"]), d.result.ID)
		d.result.Model = cmp.Or(Str(response["model"]), d.result.Model)
	case "response.output_text.delta", "response.refusal.delta":
		d.gotOutput = true
		text := Str(o["delta"])
		d.responseItem(idx).text.WriteString(text)
		d.emitDelta("text", text)
		if typ == "response.refusal.delta" {
			d.result.Stop = "refusal"
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		d.gotOutput = true
		text := Str(o["delta"])
		d.responseItem(idx).text.WriteString(text)
		d.emitDelta("thinking", text)
	case "response.reasoning_summary_part.done":
		d.responseItem(idx).text.WriteString("\n\n")
	case "response.output_item.added":
		item := Obj(o["item"])
		pending := d.responseItem(idx)
		pending.kind, pending.callID, pending.name = Str(item["type"]), Str(item["call_id"]), Str(item["name"])
		if pending.kind == "function_call" {
			d.toolStart()
		}
	case "response.output_item.done":
		d.finishResponsesItem(idx, Obj(o["item"]), true)
	case "response.function_call_arguments.delta":
		d.responseItem(idx).args.WriteString(Str(o["delta"]))
	}
	return nil
}

func (d *decoder) responseFailure(value any, fallback string) error {
	problem := Obj(value)
	message, ok := problem["message"].(string)
	if !ok {
		message = fallback
	}
	code := Str(problem["code"])
	d.retryableFailure = code == "server_error"
	d.modelNotFound = code == "model_not_found"
	return fmt.Errorf("response failed: %s", message)
}

func (d *decoder) finishResponses(response Object, stream bool) error {
	status := Str(response["status"])
	problem := response["error"]
	// A terminal event can carry failure metadata after sending a completed item.
	if status == "failed" && (!stream || len(d.blocks) == 0 && Str(Obj(problem)["code"]) == "model_not_found") {
		return d.responseFailure(problem, cmp.Or(Str(problem), "unknown error"))
	}
	if !stream {
		output := Arr(response["output"])
		if status != "completed" && status != "incomplete" && (status != "" || len(output) == 0) {
			// Without a terminal status, gateways can still return a complete output array.
			d.retryableFailure = true
			return errIncompleteResponseStream
		}
		for idx, item := range output {
			d.finishResponsesItem(idx, Obj(item), false)
		}
		d.result.ID = cmp.Or(d.result.ID, Str(response["id"]))
		d.model(Str(response["model"]))
	}
	d.result.Fast = response["service_tier"] == "priority"
	if raw, ok := response["usage"]; ok {
		usage := Obj(raw)
		d.result.InputTokens = Int(usage["input_tokens"])
		d.result.OutputTokens = Int(usage["output_tokens"])
		d.result.CacheRead = Int(Obj(usage["input_tokens_details"])["cached_tokens"])
	}
	d.responseStatus = status
	d.responseReason = Str(Obj(response["incomplete_details"])["reason"])
	return nil
}

func (d *decoder) finishResponsesItem(idx int, item Object, stream bool) {
	pending := d.responseItem(idx)
	pending.kind = cmp.Or(pending.kind, Str(item["type"]))
	// Deltas arriving later must not change the item already saved by this event.
	text, args := pending.text.String(), pending.args.String()
	pending.text.Reset()
	pending.args.Reset()
	var b Block
	switch pending.kind {
	case "reasoning":
		b = Block{Type: "thinking", Thinking: strings.Trim(text, " \t\r\n"), Opaque: item}
		if !stream {
			for _, p := range Arr(item["summary"]) {
				part := Str(Obj(p)["text"])
				b.Thinking += part
				d.emitDelta("thinking", part)
			}
		}
	case "message":
		b = Block{Type: "text", Text: text, ItemID: Str(item["id"])}
		if text == "" {
			var content strings.Builder
			for _, p := range Arr(item["content"]) {
				part := Obj(p)
				value, refusal := Str(part["text"]), Str(part["refusal"])
				content.WriteString(value)
				content.WriteString(refusal)
				if !stream {
					d.emitDelta("text", value)
					d.emitDelta("text", refusal)
				}
			}
			b.Text = content.String()
		}
	case "function_call":
		b = Block{Type: "tool_use", ItemID: Str(item["id"]), ID: cmp.Or(Str(item["call_id"]), pending.callID),
			Name: cmp.Or(Str(item["name"]), pending.name)}
		args = cmp.Or(Str(item["arguments"]), args)
		if strings.Trim(args, " \t\r\n") != "" {
			b.Input = parseToolArguments(args)
			if b.Input == nil {
				d.invalidToolInput(b.ID, args)
			}
		}
		b.Input = argumentObject(b.Input)
	default:
		return
	}
	d.blocks[idx] = &decodedBlock{Block: b}
}

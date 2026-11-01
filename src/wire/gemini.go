package wire

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
)

func Gemini(r Request) Object {
	contents := make([]Object, 0)
	names := map[string]string{}
	geminiIDs := map[string]string{}
	for _, m := range r.Messages {
		if m.Role == "system" {
			continue
		}
		role := m.Role
		if role == "assistant" {
			role = "model"
		}
		fromModel := m.modelMatcher("google-generative-ai", r.ModelRef)
		parts := make([]Object, 0)
		for _, b := range m.Content {
			same := fromModel(b)
			signature := ""
			if same {
				signature = cmp.Or(b.GeminiSignature, b.Signature)
			}
			switch b.Type {
			case "text":
				if b.Text == "" {
					continue
				}
				part := Object{"text": b.Text}
				if signature != "" {
					part["thoughtSignature"] = signature
				}
				parts = append(parts, part)
			case "thinking":
				if signature != "" {
					parts = append(parts, Object{"text": b.Thinking, "thought": true, "thoughtSignature": signature})
				}
			case "image", "document", "audio":
				if b.hasInlineMedia() {
					parts = append(parts, Object{"inlineData": Object{"mimeType": b.Source["media_type"], "data": b.Source["data"]}})
				}
			case "tool_use":
				names[b.ID] = b.Name
				call := Object{"name": b.Name, "args": b.ToolInput()}
				if same && b.GeminiID != "" {
					call["id"] = b.GeminiID
					geminiIDs[b.ID] = b.GeminiID
				} else {
					delete(geminiIDs, b.ID)
				}
				part := Object{"functionCall": call}
				part["thoughtSignature"] = cmp.Or(signature, "skip_thought_signature_validator")
				parts = append(parts, part)
			case "tool_result":
				text, media := b.ToolResultContent()
				key := "output"
				if b.IsError {
					key = "error"
				}
				name, ok := names[b.ToolID]
				if !ok {
					name = "tool"
				}
				response := Object{"name": name, "response": Object{key: text}}
				if id := geminiIDs[b.ToolID]; id != "" {
					response["id"] = id
				}
				parts = append(parts, Object{"functionResponse": response})
				for _, part := range media {
					parts = append(parts, Object{"inlineData": Object{"mimeType": part.Source["media_type"], "data": part.Source["data"]}})
				}
			}
		}
		if len(parts) > 0 {
			contents = append(contents, Object{"role": role, "parts": parts})
		}
	}
	o := Object{"systemInstruction": Object{"parts": []Object{{"text": r.System}}}, "contents": contents, "generationConfig": Object{"maxOutputTokens": r.MaxTokens}}
	tools := make([]Object, 0, len(r.Tools))
	for _, t := range r.Tools {
		tools = append(tools, Object{"name": t.Name, "description": t.Description, "parametersJsonSchema": cleanGeminiSchema(t.Schema)})
	}
	if len(tools) > 0 {
		o["tools"] = []Object{{"functionDeclarations": tools}}
	}
	return o
}

func cleanGeminiSchema(value any) any {
	switch schema := value.(type) {
	case Object:
		if schema == nil {
			return schema
		}
		out := make(Object, len(schema))
		for key, child := range schema {
			switch key {
			case "$schema", "$id", "$comment":
				continue
			}
			out[key] = cleanGeminiSchema(child)
		}
		properties := Obj(out["properties"])
		var kept []string
		keep := func(name string) {
			if _, declared := properties[name]; declared {
				kept = append(kept, name)
			}
		}
		switch required := out["required"].(type) {
		case []string:
			for _, name := range required {
				keep(name)
			}
		case []any:
			for _, item := range required {
				if name, ok := item.(string); ok {
					keep(name)
				}
			}
		default:
			return out
		}
		if len(kept) == 0 {
			delete(out, "required")
		} else {
			out["required"] = kept
		}
		return out
	case []any:
		out := slices.Clone(schema)
		for i, child := range out {
			out[i] = cleanGeminiSchema(child)
		}
		return out
	case []Object:
		out := slices.Clone(schema)
		for i, child := range out {
			out[i] = cleanGeminiSchema(child).(Object)
		}
		return out
	default:
		return value
	}
}

func (d *decoder) handleGemini(o Object) {
	d.result.ID = cmp.Or(d.result.ID, Str(o["responseId"]))
	d.model(Str(o["modelVersion"]))
	if Str(Obj(o["promptFeedback"])["blockReason"]) != "" {
		d.done = true
		d.result.Stop = "refusal"
	}
	if value, present := o["usageMetadata"]; present {
		usage := Obj(value)
		d.result.InputTokens = Int(usage["promptTokenCount"])
		d.result.CacheRead = Int(usage["cachedContentTokenCount"])
		d.result.OutputTokens = Int(usage["candidatesTokenCount"]) + Int(usage["thoughtsTokenCount"])
	}
	for _, v := range Arr(o["candidates"]) {
		c := Obj(v)
		for _, p := range Arr(Obj(c["content"])["parts"]) {
			d.geminiPart(Obj(p))
		}
		if finish := Str(c["finishReason"]); finish != "" {
			d.done = true
			d.geminiFinishReason = finish
		}
	}
}

func (d *decoder) geminiPart(part Object) {
	index := len(d.blocks)
	signature := Str(part["thoughtSignature"])
	if value, present := part["functionCall"]; present {
		call := Obj(value)
		d.toolStart()
		d.geminiCalls++
		name, nativeID := Str(call["name"]), Str(call["id"])
		id := nativeID
		if id == "" {
			id = fmt.Sprintf("call_%s_%d", name, d.geminiCalls)
		}
		d.tool(index, id, name, "", Obj(call["args"]))
		b := d.blocks[index]
		b.GeminiID = nativeID
		b.GeminiSignature = signature
		return
	}
	kind := "text"
	if part["thought"] == true {
		kind = "thinking"
	}
	if previous := d.blocks[index-1]; previous != nil && previous.Type == kind {
		index--
	}
	b := d.block(index, kind)
	if text, ok := part["text"]; ok {
		d.gotOutput = true
		d.text(index, kind, Str(text))
	}
	if signature != "" {
		b.GeminiSignature = signature
	}
}

func (d *decoder) finishGemini() error {
	for i, b := range d.blocks {
		if b.Type != "tool_use" && b.Text == "" && b.Thinking == "" && b.GeminiSignature == "" {
			delete(d.blocks, i)
		}
	}
	if d.result.Stop == "refusal" {
		return nil
	}
	switch d.geminiFinishReason {
	case "MAX_TOKENS":
		d.result.Stop = "max_tokens"
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "BLOCKLIST", "SPII":
		d.result.Stop = "refusal"
	case "MALFORMED_FUNCTION_CALL":
		return errors.New("the model produced a malformed function call")
	}
	return nil
}

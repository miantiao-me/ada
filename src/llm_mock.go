package ada

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
	"unicode/utf8"

	"github.com/miantiao-me/ada/src/wire"
)

func (l *LLM) loadMockScript() error {
	path := l.env.get("ADA_MOCK_SCRIPT")
	if path == "" {
		return errors.New("provider=mock needs ADA_MOCK_SCRIPT")
	}
	const mockScriptLimit = (64 << 20) - 1
	data, err := readFileLimited(path, mockScriptLimit)
	if err != nil {
		return fmt.Errorf("cannot read mock script %s", path)
	}
	l.mock = []json.RawMessage{}
	for raw := range bytes.SplitSeq(data, []byte{'\n'}) {
		if line := bytes.Trim(raw, " \t\r\n"); len(line) != 0 && !bytes.HasPrefix(line, []byte("//")) {
			l.mock = append(l.mock, json.RawMessage(line))
		}
	}
	l.used = make([]bool, len(l.mock))
	l.record = l.env.get("ADA_MOCK_RECORD")
	return nil
}

func (l *LLM) completeMock(ctx context.Context, agent string, r wire.Request, emit wire.Emit, yield func(bool), hookSettled bool) (wire.Response, error) {
	// Ada has already admitted a step when its model hook or compaction continuation settles.
	if err := ctx.Err(); err != nil && !r.Compaction && !hookSettled {
		return wire.Response{}, err
	}
	api := apiKind(mockFallbackSpec.API)
	if r.Decision != nil {
		api = "decisions"
	}
	plan, err := wire.EncodeProvider(ctx, wire.ProviderRequest{API: api, Request: r})
	if err != nil {
		return wire.Response{}, err
	}
	req := wire.EscapedJSON(plan.Body)
	l.mu.Lock()
	// Recording is best-effort so filesystem failures do not change the scripted response.
	if l.record != "" {
		f, err := os.OpenFile(l.record, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err == nil {
			_, _ = fmt.Fprintln(f, req)
			_ = f.Close()
		}
	}
	var fixture wire.Object
	idx := -1
	for i, data := range l.mock {
		if l.used[i] {
			continue
		}
		var candidate wire.Object
		if err := wire.UnmarshalExact(data, &candidate); err != nil {
			candidate = nil
		}
		if wire.Str(candidate["agent"]) != agent {
			continue
		}
		idx = i
		fixture = candidate
		l.used[i] = true
		l.mockCalls++
		break
	}
	call := l.mockCalls
	l.mu.Unlock()
	if idx < 0 {
		if agent != "" {
			return wire.Response{}, fmt.Errorf("mock script exhausted (agent %s)", agent)
		}
		return wire.Response{}, errors.New("mock script exhausted")
	}
	if fixture == nil {
		return wire.Response{RequestBytes: len(req)}, fmt.Errorf("mock script line %d is not valid", idx+1)
	}
	if detail := wire.Str(fixture["error"]); detail != "" {
		status := int(min(max(wire.IntOr(fixture["status"], 400), 0), 599))
		if status == 0 {
			detail = "HTTP 0: " + detail
		}
		return wire.Response{RequestBytes: len(req)}, &modelHTTPError{
			status: status, detail: detail, overflow: overflowMessage(status, detail),
		}
	}
	if r.Decision != nil {
		return wire.Decode("decisions", bytes.NewReader(l.mock[idx]), false, nil)
	}
	stop := wire.Str(fixture["stop_reason"])
	response := wire.Response{
		ID: fmt.Sprintf("msg_mock_%d", call), Model: "mock", Stop: cmp.Or(stop, "end_turn"),
		InputTokens: len(req) / 4, OutputTokens: len(l.mock[idx]) / 4, RequestBytes: len(req),
	}
	if text := wire.Str(fixture["text"]); text != "" {
		response.Content = append(response.Content, wire.Block{Type: "text", Text: text})
	}
	toolIndex := 0
	add := func(name string, input any) {
		b := wire.Block{Type: "tool_use", ID: fmt.Sprintf("toolu_mock_%d_%d", call, toolIndex), Name: name}
		if input == nil {
			input = wire.Object{}
		}
		b.SetToolInput(input)
		response.Content = append(response.Content, b)
		toolIndex++
	}
	if tool := wire.Str(fixture["tool"]); tool != "" {
		add(tool, fixture["input"])
	}
	for _, item := range wire.Arr(fixture["tools"]) {
		tool := wire.Obj(item)
		add(wire.Str(tool["name"]), tool["input"])
	}
	for _, item := range wire.Arr(fixture["content"]) {
		block := decodeStoredBlock([]byte(wire.JSON(item)))
		if block.Type == "" {
			raw := wire.Obj(item)
			if wire.Str(raw["type"]) != "text" {
				continue
			}
			// Ada reads fixture text as a string, keeping empty blocks between replies.
			block = wire.Block{Type: "text", Text: wire.Str(raw["text"])}
		}
		response.Content = append(response.Content, block)
	}
	if invalid := wire.Str(fixture["invalid_input"]); invalid != "" {
		response.InvalidInputs = map[string]string{}
		// The fixture can describe the failure separately from the recorded input.
		for _, block := range response.Content {
			if block.Type == "tool_use" {
				response.InvalidInputs[block.ID] = invalid
			}
		}
	}
	for _, b := range response.Content {
		if b.Type == "tool_use" && stop == "" {
			response.Stop = "tool_use"
		}
		if emit != nil && b.Type == "text" {
			for chunk := b.Text; len(chunk) > 0; {
				n := min(len(chunk), 12)
				for n < len(chunk) && !utf8.RuneStart(chunk[n]) {
					n++
				}
				emit("text", chunk[:n])
				chunk = chunk[n:]
			}
		}
	}
	delay := wire.IntOr(fixture["delay_ms"], 0)
	if yield != nil {
		// An undelayed response can continue synchronously to its tool batch.
		yield(delay > 0)
	}
	if delay > 0 && ctx.Err() == nil {
		// Check cancellation between Ada's 50 ms sleep steps so other ready responses can settle first.
		const step = 50 * time.Millisecond
		steps := 1 + (delay-1)/int64(step/time.Millisecond)
		ticks := time.NewTicker(step)
		defer ticks.Stop()
		for range steps {
			<-ticks.C
			if ctx.Err() != nil {
				break
			}
		}
	}
	return response, nil
}

package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func providerBody(api string) func(Request) Object {
	return func(r Request) Object {
		plan, err := EncodeProvider(context.Background(), ProviderRequest{Request: r, API: api})
		if err != nil {
			panic(err)
		}
		return plan.Body
	}
}

var (
	Anthropic   = providerBody("anthropic")
	Completions = providerBody("completions")
	Gemini      = providerBody("gemini")
	Responses   = providerBody("responses")
)

func objects(value any) []Object {
	var values []Object
	for _, v := range Arr(value) {
		values = append(values, Obj(v))
	}
	return values
}

func TestIntOr(t *testing.T) {
	for _, tc := range []struct {
		input any
		want  int64
	}{
		{json.Number("9223372036854775807"), 9223372036854775807},
		{json.Number("-9223372036854775808"), -9223372036854775808},
		{json.Number("9223372036854775808"), 8},
		{json.Number("-9223372036854775809"), 8},
		{json.Number("1e30"), 9e18},
		{json.Number("1e400"), 8},
		{json.Number("-3.9"), -3},
		{float64(-1e30), -9e18},
		{"5", 8},
		{true, 8},
		{nil, 8},
	} {
		if got := IntOr(tc.input, 8); got != tc.want {
			t.Errorf("IntOr(%T(%v), 8) = %d, want %d", tc.input, tc.input, got, tc.want)
		}
	}
}

func TestAnthropicRequestUsesDeclaredReasoning(t *testing.T) {
	for _, test := range []struct {
		reasoning bool
		effort    string
	}{
		{false, "high"},
		{true, ""},
		{true, "none"},
	} {
		body := Anthropic(Request{Model: "claude-opus-5-5", AllowReasoning: test.reasoning, Effort: test.effort})
		if thinking := Str(Obj(body["thinking"])["type"]); (thinking == "adaptive") != test.reasoning {
			t.Errorf("reasoning=%t with effort %q: thinking = %q", test.reasoning, test.effort, thinking)
		}
		want := ""
		if test.reasoning {
			want = test.effort
		}
		if got := Str(Obj(body["output_config"])["effort"]); got != want {
			t.Errorf("reasoning=%t with effort %q: sent effort %q, want %q", test.reasoning, test.effort, got, want)
		}
	}
}

func TestSSEBatchesDeltasAtBodyReadsAndToolStarts(t *testing.T) {
	frame := func(v Object) string { return "data: " + JSON(v) + "\n\n" }
	start := func(index int, kind string) string {
		b := Object{"type": kind}
		if kind == "tool_use" {
			b["id"], b["name"], b["input"] = "fixture_call", "read", Object{"path": "fixture.txt"}
		}
		return frame(Object{"type": "content_block_start", "index": index, "content_block": b})
	}
	delta := func(index int, kind, text string) string {
		return frame(Object{"type": "content_block_delta", "index": index, "delta": Object{"type": kind + "_delta", kind: text}})
	}
	stop := func(index int) string { return frame(Object{"type": "content_block_stop", "index": index}) }
	long := strings.Repeat("a", 600)
	first := start(0, "thinking") + delta(0, "thinking", "Think ") + delta(0, "thinking", "first.") + stop(0) +
		start(1, "text") + delta(1, "text", "First ") + delta(1, "text", "read.")
	second := delta(1, "text", long) + delta(1, "text", long) + delta(1, "text", "Before tool.") + stop(1) +
		start(2, "tool_use") + stop(2) + start(3, "text") + delta(3, "text", "After tool.") + stop(3) +
		frame(Object{"type": "message_stop"})
	var got []string
	_, err := Decode("anthropic", io.MultiReader(strings.NewReader(first), strings.NewReader(second)), true, func(kind, text string) {
		got = append(got, kind+": "+text)
	})
	want := []string{"thinking: Think first.", "text: First read.", "text: " + long + long, "text: Before tool.", "text: After tool."}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("stream updates = %q, want %q, error = %v", got, want, err)
	}
}

func TestSSEFlushesAtDeltaAndReadByteLimits(t *testing.T) {
	delta := func(text string) string {
		return "data: " + JSON(Object{"type": "response.output_text.delta", "delta": text}) + "\n\n"
	}
	prefix := strings.Repeat("字", 341) // 1023 bytes
	first := delta(prefix) + delta("!") + delta("before")
	// End the first 16 KiB read just after a complete event.
	stream := ":" + strings.Repeat(" ", (16<<10)-len(first)-2) + "\n" + first + delta("after") + `data: {"type":"response.done"}`
	var got []string
	_, err := Decode("responses", strings.NewReader(stream), true, func(_, text string) { got = append(got, text) })
	if want := []string{prefix + "!", "before", "after"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("stream updates = %q, want %q, error = %v", got, want, err)
	}
}

func TestAnthropicStreamCachedUsage(t *testing.T) {
	for _, tc := range []struct {
		name, initialCache, updatedCache string
		read, written                    int
	}{
		{"retain unspecified counters", `25`, `"unspecified"`, 25, 5},
		{"preserve exact starting counter", `9007199254740993`, `null`, 9007199254740993, 5},
		{"preserve exact updated counters", `25`, `9007199254740993,"cache_creation_input_tokens":9007199254740995`, 9007199254740993, 9007199254740995},
		{"retain last representable counter", `25`, `9223372036854775808`, 25, 5},
		{"accept explicit zero", `25`, `0,"cache_creation_input_tokens":0`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sse := `data: {"type":"message_start","message":{"id":"msg_fixture","model":"claude-test","usage":{"input_tokens":10,"cache_read_input_tokens":` + tc.initialCache + `,"cache_creation_input_tokens":5}}}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":12,"output_tokens":6,"cache_read_input_tokens":` + tc.updatedCache + `}}

data: {"type":"message_stop"}

`
			result, err := Decode("anthropic", strings.NewReader(sse), true, nil)
			if err != nil {
				t.Fatal(err)
			}
			if result.ID != "msg_fixture" || result.Model != "claude-test" || result.InputTokens != 12+tc.read+tc.written || result.CacheRead != tc.read || result.CacheWrite != tc.written || result.OutputTokens != 6 {
				t.Fatalf("unexpected completion usage: %+v", result)
			}
		})
	}
}

func TestStreamCompletionAndInterruption(t *testing.T) {
	cases := []struct {
		api, delta, done string
	}{
		{"anthropic", `{"type":"content_block_start","content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"reply"}}

data: {"type":"content_block_stop"}`, `{"type":"message_stop"}`},
		{"completions", `{"choices":[{"delta":{"content":"reply"}}]}`, `{"choices":[{"finish_reason":"stop"}]}`},
		{"completions", `{"choices":[{"delta":{"content":"reply"}}]}`, "[DONE]"},
		{"responses", `{"type":"response.output_text.delta","delta":"reply"}`, `{"type":"response.output_item.done","item":{"type":"message"}}

data: {"type":"response.done"}`},
		{"gemini", `{"candidates":[{"content":{"parts":[{"text":"reply"}]}}]}`, `{"candidates":[{"finishReason":"STOP"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.api, func(t *testing.T) {
			delta := "data: " + tc.delta + "\n\n"
			_, err := Decode(tc.api, strings.NewReader("data: {}\n\ndata: ping\n\n"), true, nil)
			if !RetryableStreamError(err) {
				t.Fatalf("empty interrupted stream should retry: %v", err)
			}
			_, err = Decode(tc.api, strings.NewReader(delta), true, nil)
			if err == nil || RetryableStreamError(err) {
				t.Fatalf("partial stream should fail without retry: %v", err)
			}
			result, err := Decode(tc.api, strings.NewReader(delta+"data: ping\n\ndata: []\n\ndata: "+tc.done+"\n\n"), true, nil)
			if err != nil || len(result.Content) != 1 || result.Content[0].Text != "reply" {
				t.Fatalf("finished stream did not return the reply: %+v, %v", result, err)
			}
		})
	}
}

func TestCompletionsKeepsCompletedStreamWhenHTTPBodyEndsEarly(t *testing.T) {
	const reply = `data: {"choices":[{"delta":{"content":"Reply."}}]}

`
	for _, finish := range []bool{false, true} {
		body := reply
		if finish {
			body += `data: {"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":8}}`
		}
		reader := io.MultiReader(strings.NewReader(body), iotest.ErrReader(io.ErrUnexpectedEOF))
		result, err := Decode("completions", reader, true, nil)
		if !finish {
			if err != errIncompleteResponseStream {
				t.Fatalf("unfinished stream: %v", err)
			}
			continue
		}
		if err != nil || result.InputTokens != 11 || result.OutputTokens != 8 || len(result.Content) != 1 || result.Content[0].Text != "Reply." {
			t.Fatalf("completed stream: %+v, %v", result, err)
		}
	}
}

func TestSSEReadsALargeEventOnOneLine(t *testing.T) {
	stream := io.MultiReader(
		strings.NewReader(`data: {"choices":[{"delta":{"content":"Reply."}}],"metadata":"`),
		strings.NewReader(strings.Repeat("x", 16<<20)),
		strings.NewReader("\"}\n\ndata: [DONE]\n\n"),
	)
	result, err := Decode("completions", stream, true, nil)
	if err != nil || len(result.Content) != 1 || result.Content[0].Text != "Reply." {
		t.Fatalf("large provider event: %+v, %v", result, err)
	}
}

func TestSSEJoinsDataLinesAfterRemovingCarriageReturns(t *testing.T) {
	const stream = "\ufeffdata: {\"choices\":[\r\ndata\r\n" +
		"data: {\"delta\":{\"content\":\"Reply.\"}}]}\r\r\r\n\r\r\r\n" +
		"data:\ndata: \ndata: [DONE]"
	result, err := Decode("completions", iotest.OneByteReader(strings.NewReader(stream)), true, nil)
	if err != nil || len(result.Content) != 1 || result.Content[0].Text != "Reply." {
		t.Fatalf("multiline provider event: %+v, %v", result, err)
	}
}

func TestSSEUsesEventLabelOnlyForResponses(t *testing.T) {
	const anthropic = `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"index":0,"delta":{"type":"text_delta","text":"Label only. "}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Reply."}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_stop"}`
	const responses = `event: response.output_item.done
data: {"item":{"type":"message","content":[{"type":"output_text","text":"Reply."}]}}

event: response.completed
data: {}`
	for _, tc := range []struct{ api, stream string }{{"anthropic", anthropic}, {"responses", responses}} {
		result, err := Decode(tc.api, strings.NewReader(tc.stream), true, nil)
		if err != nil || len(result.Content) != 1 || result.Content[0].Text != "Reply." {
			t.Errorf("%s provider event: %+v, %v", tc.api, result, err)
		}
	}
}

func TestAnthropicCommitsContentAtBlockStop(t *testing.T) {
	const stream = `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"seed","signature":"seed_sig"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"reasoning"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"new_sig"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":"Seed "}}

data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"reply."}}

data: {"type":"content_block_stop","index":1}

data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" Late."}}

data: {"type":"content_block_start","index":3,"content_block":{"type":"text","text":"Saved prefix."}}

data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":" Gap."}}

data: {"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":" Partial."}}

data: {"type":"message_stop"}

`
	var text, thinking strings.Builder
	res, err := Decode("anthropic", strings.NewReader(stream), true, func(kind, delta string) {
		if kind == "thinking" {
			thinking.WriteString(delta)
		} else {
			text.WriteString(delta)
		}
	})
	if err != nil || len(res.Content) != 3 {
		t.Fatalf("unexpected result: %+v, %v", res, err)
	}
	if text.String() != "reply. Late. Gap. Partial." || thinking.String() != "reasoning" {
		t.Fatalf("live text = %q, thinking = %q", text.String(), thinking.String())
	}
	if res.Content[0].Thinking != "reasoning" || res.Content[0].Signature != "new_sig" ||
		res.Content[1].Text != "Seed reply." || res.Content[2].Text != "Saved prefix." {
		t.Fatalf("unexpected stored blocks: %+v", res.Content)
	}
}

func TestAnthropicReplaysAuxiliaryContent(t *testing.T) {
	const native = `{"type":"container_upload","file_id":"file_fixture","_local":"omit"}`
	const stream = `data: {"type":"content_block_start","content_block":` + native + `}

data: {"type":"content_block_stop"}

data: {"type":"message_stop"}

`
	result, err := Decode("anthropic", strings.NewReader(stream), true, nil)
	if err != nil || len(result.Content) != 1 || result.Content[0].Opaque["file_id"] != "file_fixture" {
		t.Fatalf("unexpected result: %+v, %v", result, err)
	}
	var blocks []Block
	if err := json.Unmarshal([]byte(JSON(result.Content)), &blocks); err != nil {
		t.Fatal(err)
	}
	ref := "fixture/claude"
	wire := Anthropic(Request{ModelRef: ref, Messages: []Message{{Role: "assistant", Source: "anthropic-messages|" + ref, Content: blocks}}})
	request := Parse(JSON(wire))
	messages := Arr(request["messages"])
	const want = `[{"file_id":"file_fixture","type":"container_upload"}]`
	if len(messages) != 1 || JSON(Obj(messages[0])["content"]) != want {
		t.Fatalf("unexpected Anthropic history: %s", JSON(messages))
	}
}

func TestAnthropicReplaysMetadataOnSavedAssistantBlocks(t *testing.T) {
	const stream = `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","display":"summarized"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Consider the fixture."}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"fixture-signature"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":"Original","annotations":[{"label":"fixture"}],"_local":"history only"}}

data: {"type":"content_block_stop","index":1}

data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_fixture","name":"glob","caller":{"type":"direct"},"input":{}}}

data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"pattern\":\"*.txt\"}"}}

data: {"type":"content_block_stop","index":2}

data: {"type":"message_stop"}`
	result, err := Decode("anthropic", strings.NewReader(stream), true, nil)
	if err != nil || len(result.Content) != 3 {
		t.Fatalf("saved assistant blocks: %+v, %v", result, err)
	}
	result.Content[1].Text = "Edited"
	var blocks []Block
	if err := json.Unmarshal([]byte(JSON(result.Content)), &blocks); err != nil {
		t.Fatal(err)
	}
	blocks[2].SetToolInput(Object{"pattern": "notes.txt"})
	ref := "fixture/claude"
	req := Request{ModelRef: ref, Messages: []Message{{Role: "assistant", Source: "anthropic-messages|" + ref, Content: blocks}}}
	content := Obj(Arr(Parse(JSON(Anthropic(req)))["messages"])[0])["content"]
	const want = `[{"display":"summarized","signature":"fixture-signature","thinking":"Consider the fixture.","type":"thinking"},` +
		`{"annotations":[{"label":"fixture"}],"text":"Edited","type":"text"},` +
		`{"caller":{"type":"direct"},"id":"toolu_fixture","input":{"pattern":"notes.txt"},"name":"glob","type":"tool_use"}]`
	if got := JSON(content); got != want {
		t.Fatalf("resumed Anthropic history = %s, want %s", got, want)
	}
	for _, build := range []func(Request) Object{Gemini, Responses, Completions} {
		if got := JSON(build(req)); strings.Contains(got, `"caller"`) || strings.Contains(got, `"annotations"`) {
			t.Fatalf("foreign provider received Anthropic metadata: %s", got)
		}
	}
}

func TestStreamFieldsAndProviderErrors(t *testing.T) {
	const responses = `event: response.failed
event
data: {"response":{"error":{"message":"cleared"}}}

data: {"type":"response.output_item.done","item":{"type":"message","content":[{"text":"Reply."}]}}

data: {"type":"response.completed"}

`
	res, err := Decode("responses", strings.NewReader(responses), true, nil)
	if err != nil || len(res.Content) != 1 || res.Content[0].Text != "Reply." {
		t.Fatalf("bare event field did not clear the name: %+v, %v", res, err)
	}
	const gemini = `data: {"error":null}

data: {"candidates":[{"content":{"parts":[{"text":"Later text."}]},"finishReason":"STOP"}]}

`
	var emitted strings.Builder
	_, err = Decode("gemini", strings.NewReader(gemini), true, func(_, text string) { emitted.WriteString(text) })
	if err == nil || err.Error() != "error: " || emitted.String() != "Later text." {
		t.Fatalf("provider error = %v, streamed text = %q", err, emitted.String())
	}
}

func TestStreamErrorsPreserveProviderDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		api, event, message string
		retry               bool
	}{
		{"completions", `{"error":{"message":"Invalid option"}}`, "provider error: Invalid option", false},
		{"gemini", `{"error":{"status":"INVALID_ARGUMENT","message":"Invalid option"}}`, "INVALID_ARGUMENT: Invalid option", false},
		{"responses", `{"type":"error","code":"invalid_argument","message":"Invalid option"}`, "invalid_argument: Invalid option", false},
		{"responses", `{"type":"error","code":"invalid_argument","message":"Invalid option","error":{"message":"Envelope detail"}}`, "invalid_argument: Invalid option", false},
		{"responses", `{"type":"error","code":"","message":"Invalid option"}`, ": Invalid option", false},
		{"responses", `{"type":"response.failed","response":{"error":{"code":"invalid_argument","message":""}}}`, "response failed: ", false},
		{"responses", `{"type":"response.failed","response":{"error":"Invalid option"}}`, "response failed: unknown error", false},
		{"anthropic", `{"type":"error"}`, ": ", false},
		{"anthropic", `{"type":"error","error":{"type":"overloaded_error","message":"Capacity reached"}}`, "overloaded_error: Capacity reached", true},
		{"responses", `{"type":"response.failed","response":{"error":{"code":"server_error","message":"Capacity reached"}}}`, "response failed: Capacity reached", true},
	} {
		t.Run(tc.api, func(t *testing.T) {
			_, err := Decode(tc.api, strings.NewReader("data: "+tc.event+"\n\n"), true, nil)
			if err == nil || err.Error() != tc.message || RetryableStreamError(err) != tc.retry {
				t.Fatalf("got %v (retryable %t), want %q (retryable %t)", err, RetryableStreamError(err), tc.message, tc.retry)
			}
		})
	}
}

func TestStreamErrorsUseProviderEventTypes(t *testing.T) {
	const diagnostic = `{"error":{"message":"Untyped diagnostic."}}`
	for _, tc := range []struct {
		api, delta, completion string
	}{
		{"anthropic",
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\n",
			`{"type":"message_stop","error":{"message":"Terminal metadata."}}`},
		{"responses",
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Partial reply.\"}\n\n",
			`{"type":"response.completed","response":{"status":"completed"},"error":{"message":"Terminal metadata."}}`},
	} {
		t.Run(tc.api, func(t *testing.T) {
			stream := "data: " + diagnostic + "\n\n"
			_, err := Decode(tc.api, strings.NewReader(stream), true, nil)
			if !errors.Is(err, errIncompleteResponseStream) || !RetryableStreamError(err) {
				t.Fatalf("error before output = %v, retryable = %t", err, RetryableStreamError(err))
			}
			_, err = Decode(tc.api, strings.NewReader(tc.delta+stream), true, nil)
			if !errors.Is(err, errIncompleteResponseStream) || RetryableStreamError(err) {
				t.Fatalf("error after output = %v, retryable = %t", err, RetryableStreamError(err))
			}
			_, err = Decode(tc.api, strings.NewReader(stream+"data: "+tc.completion+"\n\n"), true, nil)
			if err != nil {
				t.Fatalf("clean completion with unrelated diagnostics: %v", err)
			}
			_, err = Decode(tc.api, strings.NewReader(diagnostic), false, nil)
			if err == nil || err.Error() != "Untyped diagnostic." {
				t.Fatalf("standalone JSON error = %v", err)
			}
		})
	}
}

func TestResponsesRetryPreservesFailureClassificationAfterGatewayDiagnostic(t *testing.T) {
	const transient = `{"type":"response.failed","response":{"error":{"code":"server_error","message":"Try again"}}}`
	const permanent = `{"type":"response.failed","response":{"error":{"code":"invalid_request","message":"Invalid input"}}}`
	const diagnostic = `{"type":"error","code":"gateway_error","message":"Gateway diagnostic"}`
	const output = `{"type":"response.output_text.delta","delta":"Partial reply."}`
	for _, test := range []struct {
		name   string
		frames []string
		retry  bool
	}{
		{"transient failure", []string{transient, diagnostic}, true},
		{"permanent failure", []string{permanent, diagnostic}, false},
		{"last failure is permanent", []string{transient, permanent, diagnostic}, false},
		{"output already started", []string{transient, output, diagnostic}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream := "data: " + strings.Join(test.frames, "\n\ndata: ") + "\n\n"
			_, err := Decode("responses", strings.NewReader(stream), true, nil)
			if err == nil || err.Error() != "gateway_error: Gateway diagnostic" || RetryableStreamError(err) != test.retry {
				t.Fatalf("error = %v, retryable = %t, want gateway diagnostic, retryable = %t", err, RetryableStreamError(err), test.retry)
			}
		})
	}
}

func TestStreamRetryUsesProviderOutputStart(t *testing.T) {
	const transient = `{"type":"response.failed","response":{"error":{"code":"server_error","message":"retry"}}}`
	for _, tc := range []struct {
		name, api string
		frames    []string
		retry     bool
	}{
		{"Chat buffers arguments before the tool name", "completions", []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"arguments":"{"}}]}}]}`,
		}, true},
		{"Chat starts output with the tool name", "completions", []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read"}}]}}]}`,
		}, false},
		{"Responses buffers arguments before an item starts", "responses", []string{
			`{"type":"response.function_call_arguments.delta","delta":"{"}`, transient,
		}, true},
		{"Responses starts output with a function call item", "responses", []string{
			`{"type":"response.output_item.added","item":{"type":"function_call","name":"read"}}`, transient,
		}, false},
		{"Responses finalizes an unannounced call without streaming it", "responses", []string{
			`{"type":"response.output_item.done","item":{"type":"function_call","name":"read","arguments":"{}"}}`, transient,
		}, true},
		{"Responses starts output with an empty text delta", "responses", []string{
			`{"type":"response.output_text.delta","delta":""}`, transient,
		}, false},
		{"Responses starts output with an empty reasoning delta", "responses", []string{
			`{"type":"response.reasoning_summary_text.delta","delta":""}`, transient,
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := "data: " + strings.Join(tc.frames, "\n\ndata: ") + "\n\n"
			_, err := Decode(tc.api, strings.NewReader(stream), true, nil)
			if err == nil || RetryableStreamError(err) != tc.retry {
				t.Fatalf("error = %v, retryable = %t, want retryable = %t", err, RetryableStreamError(err), tc.retry)
			}
		})
	}
}

func TestResponsesKeepsFinalItemWithoutEmittingItAsDelta(t *testing.T) {
	const stream = `event: response.output_item.done
data: {"output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"Final reasoning"}],"encrypted_content":"opaque"}}

event: response.output_item.done
data: {"output_index":1,"item":{"type":"message","id":"msg_1","content":[{"text":"Final "},{"text":"answer."}]}}

event: response.completed
data: {"response":{"status":"completed"}}

`
	result, err := Decode("responses", strings.NewReader(stream), true, func(kind, value string) {
		t.Errorf("emitted %s delta %q from a finished item", kind, value)
	})
	if err != nil || result.Stop != "end_turn" || len(result.Content) != 2 {
		t.Fatalf("unexpected result: %+v, %v", result, err)
	}
	if thought := result.Content[0]; thought.Type != "thinking" || thought.Thinking != "" ||
		Obj(thought.providerFields["_openai_item"])["encrypted_content"] != "opaque" || JSON(Obj(thought.providerFields["_openai_item"])["summary"]) != `[{"text":"Final reasoning","type":"summary_text"}]` {
		t.Errorf("reasoning item lost its provider data: %+v", thought)
	}
	if answer := result.Content[1]; answer.Text != "Final answer." || answer.providerFields["_openai_id"] != "msg_1" {
		t.Errorf("final message item = %+v", answer)
	}
}

func TestCompletionsUsesLastFinishReason(t *testing.T) {
	const stream = `data: {"choices":[{"delta":{"content":"Answer."},"finish_reason":"length"}]}

data: {"choices":[{"delta":{},"finish_reason":"stop"}]}

data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2}}

`
	result, err := Decode("completions", strings.NewReader(stream), true, nil)
	if err != nil || result.Stop != "end_turn" || result.OutputTokens != 2 || len(result.Content) != 1 || result.Content[0].Text != "Answer." {
		t.Fatalf("unexpected result: %+v, %v", result, err)
	}
}

func TestCompletionsCachesSystemAndLastUserMessage(t *testing.T) {
	req := Request{System: "system", Messages: []Message{
		{Role: "user", Content: []Block{{Type: "text", Text: "first"}}},
		{Role: "assistant", Content: []Block{{Type: "text", Text: "reply"}}},
		{Role: "user", Content: []Block{{Type: "text", Text: "last"}}},
		{Role: "assistant", Content: []Block{{Type: "text", Text: "end"}}},
	}}
	plan, err := EncodeProvider(t.Context(), ProviderRequest{Request: req, API: "completions", CacheControl: true})
	if err != nil {
		t.Fatal(err)
	}
	messages := objects(plan.Body["messages"])
	if len(messages) != 5 || messages[1]["content"] != "first" || messages[4]["content"] != "end" {
		t.Fatalf("message order changed: %s", JSON(messages))
	}
	for _, i := range []int{0, 3} {
		parts := objects(messages[i]["content"])
		if len(parts) != 1 || parts[0]["cache_control"] == nil {
			t.Errorf("missing cache marker: %s", JSON(messages[i]))
		}
	}
}

func TestCompletionsPreservesSavedUserTextBoundaries(t *testing.T) {
	request := Completions(Request{Messages: []Message{
		{Role: "user", Content: []Block{{Type: "text"}}},
		{Role: "user", Content: []Block{
			{Type: "text"},
			{Type: "text", Text: "First paragraph."},
			{Type: "text"},
			{Type: "text", Text: "Second paragraph."},
			{Type: "text"},
		}},
	}})
	messages := objects(request["messages"])
	const want = "First paragraph.\n\n\n\nSecond paragraph.\n\n"
	if len(messages) != 2 || messages[1]["content"] != want {
		t.Fatalf("expected one user message containing %q, got %s", want, JSON(messages))
	}
}

func TestCompletionsValidatesToolArgumentsBeforeRecording(t *testing.T) {
	const duplicate = `{"path":"first.txt","path":"second.txt"}`
	for _, tc := range []struct {
		name, raw, input string
		invalid          bool
	}{
		{"empty object", `{}`, `{}`, false},
		{"only JSON whitespace", " \t\r\n", `{}`, false},
		{"nonbreaking space", "\u00a0", `{}`, true},
		{"vertical tab", "\v", `{}`, true},
		{"duplicate key", duplicate, `{}`, true},
		{"escaped duplicate key in an array", `{"extra":[{"name":1,"n\u0061me":2}]}`, `{}`, true},
		{"duplicate key in quoted JSON", JSON(duplicate), `{}`, true},
		{"same key in distinct objects", `{"a":{"id":9007199254740993},"b":{"id":2}}`, `{"a":{"id":9007199254740993},"b":{"id":2}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chunk := Object{"choices": []Object{{
				"delta":         Object{"tool_calls": []Object{{"id": "call_fixture", "function": Object{"name": "read", "arguments": tc.raw}}}},
				"finish_reason": "tool_calls",
			}}}
			result, err := Decode("completions", strings.NewReader("data: "+JSON(chunk)+"\n\n"), true, nil)
			if err != nil || len(result.Content) != 1 || result.Stop != "tool_use" {
				t.Fatalf("tool call result: %+v, %v", result, err)
			}
			if raw, marked := result.InvalidInputs["call_fixture"]; marked != tc.invalid || marked && raw != tc.raw {
				t.Errorf("invalid arguments = %v, want marked=%t with %q", result.InvalidInputs, tc.invalid, tc.raw)
			}
			stored := ParseExact([]byte(JSON(result.Content[0])))
			if got := JSON(stored["input"]); got != tc.input {
				t.Errorf("stored argument object = %s, want %s", got, tc.input)
			}
		})
	}
}

func TestCompletionsKeepsInterleavedToolArgumentsAndText(t *testing.T) {
	stream := `data: {"choices":[{"delta":{"reasoning_content":"Check ","content":"Reading ","tool_calls":[{"index":0,"id":"call_first","function":{"name":"read","arguments":"{\"path\":\"first"}}]}}]}

data: {"choices":[{"delta":{"reasoning_content":"both files.","content":"two files.","tool_calls":[{"index":1,"id":"call_second","function":{"name":"read","arguments":"{\"path\":\"second"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":".txt\"}"}},{"index":0,"function":{"arguments":".txt\"}"}}]},"finish_reason":"tool_calls"}]}

`
	result, err := Decode("completions", strings.NewReader(stream), true, nil)
	if err != nil || result.Stop != "tool_use" || len(result.Content) != 4 || len(result.InvalidInputs) != 0 {
		t.Fatalf("stream result = %+v, error = %v", result, err)
	}
	if result.Content[0].Thinking != "Check both files." || result.Content[1].Text != "Reading two files." {
		t.Fatalf("text and thinking blocks = %+v", result.Content[:2])
	}
	for i, name := range []string{"first", "second"} {
		b := result.Content[i+2]
		if b.ID != "call_"+name || b.Name != "read" || Str(b.Input["path"]) != name+".txt" {
			t.Errorf("%s tool call = %+v", name, b)
		}
	}
}

func TestCompletionsUsesTheNextCallForAnOutOfRangeIndex(t *testing.T) {
	const stream = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"first","function":{"name":"read","arguments":"{\"path\":\"alpha.txt\"}"}},{"index":-9223372036854775809,"id":"second","function":{"name":"read","arguments":"{\"path\":\"beta.txt\"}"}}]},"finish_reason":"tool_calls"}]}`
	result, err := Decode("completions", strings.NewReader(stream), true, nil)
	if err != nil || result.Stop != "tool_use" || len(result.Content) != 2 || len(result.InvalidInputs) != 0 {
		t.Fatalf("tool calls with an out-of-range index: %+v, %v", result, err)
	}
	for i, want := range []struct{ id, path string }{{"first", "alpha.txt"}, {"second", "beta.txt"}} {
		call := result.Content[i]
		if call.ID != want.id || call.Name != "read" || Str(call.Input["path"]) != want.path {
			t.Errorf("tool call %d = %+v, want %s reading %s", i, call, want.id, want.path)
		}
	}
}

func TestResponsesOutputLimitDiscardsUnfinishedItems(t *testing.T) {
	sse := `data: {"type":"response.output_text.delta","output_index":0,"delta":"saved"}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1"}}

data: {"type":"response.output_text.delta","output_index":1,"delta":"partial text"}

data: {"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","call_id":"call_2","name":"read"}}

data: {"type":"response.function_call_arguments.delta","output_index":2,"delta":"{\"path\":\"fixture.txt\"}"}

data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message","id":"msg_1"},{"type":"message","status":"incomplete"},{"type":"function_call","call_id":"call_2","name":"read","status":"in_progress"}]}}

`
	result, err := Decode("responses", strings.NewReader(sse), true, nil)
	if err != nil || result.Stop != "max_tokens" || len(result.Content) != 1 || result.Content[0].Text != "saved" || result.Content[0].providerFields["_openai_id"] != "msg_1" {
		t.Fatalf("unexpected completed output: %+v, %v", result, err)
	}
}

func TestResponsesUsesFinalItemsAndTheLastCompletionStatus(t *testing.T) {
	const delta = `{"type":"response.output_text.delta","output_index":-1,"delta":"Saved reply."}`
	const seal = `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1"}}`
	const late = `{"type":"response.output_text.delta","output_index":0,"delta":"Late text."}`
	const revision = `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"Corrected reply."}]}}`
	const limited = `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`
	const complete = `{"type":"response.completed","response":{"status":"completed"}}`
	for _, tc := range []struct {
		name           string
		events         []string
		text, stop     string
		streamedOutput string
	}{
		{"late delta", []string{delta, seal, late, limited, complete}, "Saved reply.", "end_turn", "Saved reply.Late text."},
		{"revised item", []string{delta, seal, revision, complete, limited}, "Corrected reply.", "max_tokens", "Saved reply."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sse := "data: " + strings.Join(tc.events, "\n\ndata: ") + "\n\n"
			var streamed strings.Builder
			result, err := Decode("responses", strings.NewReader(sse), true, func(_, text string) { streamed.WriteString(text) })
			if err != nil || result.Stop != tc.stop || len(result.Content) != 1 || result.Content[0].Text != tc.text {
				t.Fatalf("completed response = %+v, error = %v", result, err)
			}
			if got := streamed.String(); got != tc.streamedOutput {
				t.Fatalf("streamed text = %q, want %q", got, tc.streamedOutput)
			}
		})
	}
}

func TestResponsesSeparatesReasoningPartsOnlyInCommittedText(t *testing.T) {
	const sse = `data: {"type":"response.reasoning_summary_text.delta","delta":"  First"}

data: {"type":"response.reasoning_summary_part.done"}

data: {"type":"response.reasoning_text.delta","delta":"Second\t"}

data: {"type":"response.output_item.done","item":{"type":"reasoning"}}

data: {"type":"response.done"}`
	var got []string
	result, err := Decode("responses", strings.NewReader(sse), true, func(kind, text string) {
		got = append(got, kind+":"+text)
	})
	if err != nil || len(result.Content) != 1 || result.Content[0].Thinking != "First\n\nSecond" {
		t.Fatalf("reasoning = %+v, error = %v", result, err)
	}
	if !slices.Equal(got, []string{"thinking:  FirstSecond\t"}) {
		t.Fatalf("reasoning updates = %q", got)
	}
}

func TestResponsesRevisesToolWithFreshArgumentDeltas(t *testing.T) {
	const sse = `data: {"type":"response.output_item.added","output_index":1048577,"item":{"type":"function_call","call_id":"call_1","name":"read"}}

data: {"type":"response.function_call_arguments.delta","output_index":1048576,"delta":"{\"path\":\"old\"}"}

data: {"type":"response.output_item.done","output_index":1048576,"item":{"id":"fc_1"}}

data: {"type":"response.in_progress","response":{"id":"resp_1"}}

data: {"type":"response.function_call_arguments.delta","output_index":1048576,"delta":"{\"path\":\"new\"}"}

data: {"type":"response.output_item.done","output_index":1048576,"item":{"id":"fc_2"}}

data: {"type":"response.function_call_arguments.delta","output_index":1048576,"delta":"late"}

data: {"type":"response.done"}`
	result, err := Decode("responses", strings.NewReader(sse), true, func(kind, text string) {
		t.Errorf("tool emitted %s delta %q", kind, text)
	})
	if err != nil || result.ID != "resp_1" || result.Stop != "tool_use" || len(result.Content) != 1 || len(result.InvalidInputs) != 0 {
		t.Fatalf("revised response = %+v, error = %v", result, err)
	}
	call := result.Content[0]
	if call.ID != "call_1" || call.Name != "read" || call.Input["path"] != "new" || call.providerFields["_openai_id"] != "fc_2" {
		t.Fatalf("revised tool call = %+v", call)
	}
}

func TestResponsesFinishesACompletedToolAfterAnOutputLimit(t *testing.T) {
	const sse = `data: {"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_1","name":"read"}}

data: {"type":"response.function_call_arguments.delta","delta":"{\"path\":\"notes.txt\"}"}

data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}

data: {"type":"response.output_item.done","item":{"type":"function_call","id":"tool_1"}}

`
	result, err := Decode("responses", strings.NewReader(sse), true, nil)
	if err != nil || result.Stop != "tool_use" || len(result.Content) != 1 {
		t.Fatalf("completed tool response = %+v, error = %v", result, err)
	}
	call := result.Content[0]
	if call.ID != "call_1" || call.Name != "read" || call.Input["path"] != "notes.txt" {
		t.Fatalf("completed tool call = %+v", call)
	}
}

func TestResponsesTerminalUpdatesUsageWithoutSettingIdentity(t *testing.T) {
	const complete = `data: {"type":"response.completed","response":{"id":"resp_1","model":"fixture","status":"completed","usage":{"input_tokens":25,"output_tokens":5,"input_tokens_details":{"cached_tokens":15}}}}

`
	result, err := Decode("responses", strings.NewReader(complete), true, nil)
	if err != nil || result.ID != "" || result.Model != "" || result.InputTokens != 25 || result.CacheRead != 15 {
		t.Fatalf("terminal usage and identity = %+v, error = %v", result, err)
	}
	const cleared = `data: {"type":"response.done","response":{"status":"completed","usage":null}}

`
	result, err = Decode("responses", strings.NewReader(complete+cleared), true, nil)
	if err != nil || result.InputTokens != 0 || result.OutputTokens != 0 || result.CacheRead != 0 {
		t.Fatalf("cleared terminal usage = %+v, error = %v", result, err)
	}
}

func TestResponsesJSONDecodesCompleteOutput(t *testing.T) {
	reply := `{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"A "},{"type":"output_text","text":"reply"}]}]}`
	var got []string
	result, err := Decode("responses", strings.NewReader(reply), false, func(kind, text string) {
		got = append(got, kind+":"+text)
	})
	if err != nil || result.ID != "resp_1" || result.Stop != "end_turn" || len(result.Content) != 1 || result.Content[0].Text != "A reply" {
		t.Fatalf("unexpected JSON output: %+v, %v", result, err)
	}
	if !slices.Equal(got, []string{"text:A ", "text:reply"}) {
		t.Fatalf("JSON updates = %q", got)
	}
}

func TestResponsesRetriesUnfinishedJSON(t *testing.T) {
	for _, tc := range []struct{ name, reply string }{
		{"queued", `{"id":"resp_1","object":"response","status":"queued","error":null,"output":[]}`},
		{"in progress", `{"id":"resp_1","object":"response","status":"in_progress","error":null,"output":[{"type":"message","status":"in_progress","content":[{"type":"output_text","text":"Unfinished reply."}]}]}`},
		{"gateway envelope", `{"service":"gateway","message":"Service warming up."}`},
		{"creation event", `{"type":"response.created","response":{"id":"resp_1"}}`},
		{"standalone delta", `{"type":"response.output_text.delta","delta":"Unfinished reply."}`},
		{"truncated JSON", `{"object":"response","status":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var emitted []string
			result, err := Decode("responses", strings.NewReader(tc.reply), false, func(_, text string) {
				emitted = append(emitted, text)
			})
			if !errors.Is(err, errIncompleteResponseStream) || !RetryableStreamError(err) || len(emitted) != 0 || len(result.Content) != 0 {
				t.Fatalf("unfinished response = %+v, emitted = %q, error = %v, retryable = %t",
					result, emitted, err, RetryableStreamError(err))
			}
		})
	}
}

func TestResponsesRejectsFailedJSON(t *testing.T) {
	for _, tc := range []struct {
		name, reply, message string
		retry                bool
	}{
		{"without error details", `{"status":"failed","output":[]}`, "response failed: unknown error", false},
		{"with error details", `{"status":"failed","error":{"code":"server_error","message":"Capacity reached"}}`, "response failed: Capacity reached", true},
		{"with error text", `{"status":"failed","error":"Model unavailable"}`, "response failed: Model unavailable", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decode("responses", strings.NewReader(tc.reply), false, nil)
			if err == nil || err.Error() != tc.message || RetryableStreamError(err) != tc.retry {
				t.Fatalf("error = %v, retryable = %t, want %q, retryable = %t", err, RetryableStreamError(err), tc.message, tc.retry)
			}
		})
	}
}

func TestResponsesTerminalEventKeepsCompletedItemsAndUsage(t *testing.T) {
	const item = `data: {"type":"response.output_item.done","item":{"type":"message","content":[{"text":"Completed reply."}]}}

`
	const terminal = `data: {"response":{"status":"failed","error":{"code":"%s","message":"Backend diagnostic"},"usage":{"input_tokens":12,"output_tokens":4}}}

`
	for _, event := range []string{"response.done", "response.completed", "response.incomplete"} {
		for _, code := range []string{"server_error", "model_not_found"} {
			t.Run(event+"/"+code, func(t *testing.T) {
				stream := item + "event: " + event + "\n" + fmt.Sprintf(terminal, code)
				result, err := Decode("responses", strings.NewReader(stream), true, nil)
				if err != nil || result.Stop != "end_turn" || result.InputTokens != 12 || result.OutputTokens != 4 ||
					len(result.Content) != 1 || result.Content[0].Text != "Completed reply." {
					t.Fatalf("completed response = %+v, error = %v", result, err)
				}
			})
		}
	}
}

func TestInterruptedStreamRetainsReportedUsage(t *testing.T) {
	sse := `data: {"usage":{"prompt_tokens":15,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":5},"cost":0.02}}

data: {"error":{"message":"stream interrupted"}}

`
	result, err := Decode("completions", strings.NewReader(sse), true, nil)
	if err == nil || result.InputTokens != 15 || result.OutputTokens != 4 || result.CacheRead != 5 || result.Cost != 0.02 {
		t.Fatalf("reported usage lost after stream failure: %+v, %v", result, err)
	}
}

func TestCompletionsUsesChoiceUsageAndKeepsReportedCost(t *testing.T) {
	sse := `data: {"usage":{"prompt_tokens":100,"completion_tokens":10,"cost":0.0123}}

data: {"choices":[{"delta":{"content":"reply"},"finish_reason":"stop","usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_cache_hit_tokens":30,"prompt_tokens_details":{"cache_write_tokens":10}}}],"provider_metadata":{"gateway":{"serviceTier":"default","routing":{"speed":"fast"}}}}

data: {"usage":{"prompt_tokens":0,"completion_tokens":0}}

`
	result, err := Decode("completions", strings.NewReader(sse), true, nil)
	if err != nil || !result.Fast || result.Cost != 0.0123 || result.InputTokens != 100 ||
		result.OutputTokens != 20 || result.CacheRead != 30 || result.CacheWrite != 10 {
		t.Fatalf("unexpected reported usage: %+v, %v", result, err)
	}
}

func TestGeminiUsesTheLatestUsageSnapshot(t *testing.T) {
	const initial = "data: {\"usageMetadata\":{\"promptTokenCount\":60,\"candidatesTokenCount\":10,\"thoughtsTokenCount\":4,\"cachedContentTokenCount\":8}}\n\n"
	for _, tc := range []struct {
		name, usage          string
		input, output, cache int
	}{
		{"new snapshot", `,"usageMetadata":{"promptTokenCount":60,"thoughtsTokenCount":7}`, 60, 7, 0},
		{"usage absent", "", 60, 14, 8},
		{"usage null", `,"usageMetadata":null`, 0, 0, 0},
		{"usage wrong type", `,"usageMetadata":[]`, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			final := "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]" + tc.usage + "}\n\n"
			result, err := Decode("gemini", strings.NewReader(initial+final), true, nil)
			if err != nil || result.InputTokens != tc.input || result.OutputTokens != tc.output || result.CacheRead != tc.cache {
				t.Fatalf("unexpected reported usage: %+v, %v", result, err)
			}
		})
	}
}

func TestGeminiSkipsAmbiguousStreamFrames(t *testing.T) {
	const malformed = `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"read","args":{"path":"first.txt","p\u0061th":"second.txt"}}}]}}]}`
	const valid = `{"candidates":[{"content":{"parts":[{"text":"Recovered reply."}]},"finishReason":"STOP"}]}`
	result, err := Decode("gemini", strings.NewReader("data: "+malformed+"\n\n"+"data: "+valid+"\n\n"), true, nil)
	if err != nil || result.Stop != "end_turn" || len(result.Content) != 1 || result.Content[0].Text != "Recovered reply." {
		t.Fatalf("ambiguous call appeared in the result: %+v, %v", result, err)
	}
	if _, err := Decode("gemini", strings.NewReader(malformed), false, nil); err == nil {
		t.Fatal("accepted an ambiguous call in a JSON response")
	}
}

func TestGeminiReturnsTheResultOfAnUnnamedCall(t *testing.T) {
	sse := "data: {\"candidates\":[{\"content\":{\"parts\":[{\"functionCall\":null}]},\"finishReason\":\"STOP\"}]}\n\n"
	result, err := Decode("gemini", strings.NewReader(sse), true, nil)
	if err != nil || result.Stop != "tool_use" || len(result.Content) != 1 {
		t.Fatalf("expected a tool call in the result: %+v, %v", result, err)
	}
	call := result.Content[0]
	if got := ParseExact([]byte(JSON(call))); call.Type != "tool_use" || call.ID != "call__1" || got["name"] != "" || JSON(got["input"]) != "{}" {
		t.Fatalf("unexpected stored call: %v", got)
	}
	contents := objects(Gemini(Request{Messages: []Message{
		{Role: "assistant", Content: result.Content},
		{Role: "user", Content: []Block{{Type: "tool_result", ToolID: call.ID, IsError: true, Content: "unknown tool"}}},
	}})["contents"])
	response := Obj(objects(contents[1]["parts"])[0]["functionResponse"])
	if response["name"] != "" || Obj(response["response"])["error"] != "unknown tool" {
		t.Fatalf("unexpected function error response: %v", response)
	}
}

func TestGeminiKeepsSegmentsAndLateSignaturesInOrder(t *testing.T) {
	chunks := [][]Object{
		{{"text": "First "}, {"text": "reply."}, {"thoughtSignature": "text-1"}},
		{{"text": "Reasoning.", "thought": true}, {"thought": true, "thoughtSignature": "thought-1"}},
		{{"functionCall": Object{"id": "call-1", "name": "read", "args": Object{}}, "thoughtSignature": "call-sig"}},
		{{"text": "Second reply.", "thoughtSignature": "text-2"}},
		{{"thought": true, "thoughtSignature": "thought-2"}},
	}
	var stream strings.Builder
	for i, parts := range chunks {
		candidate := Object{"content": Object{"parts": parts}}
		if i == len(chunks)-1 {
			candidate["finishReason"] = "STOP"
		}
		stream.WriteString("data: " + JSON(Object{"candidates": []Object{candidate}}) + "\n\n")
	}
	decoded, err := Decode("gemini", strings.NewReader(stream.String()), true, nil)
	if err != nil || decoded.Stop != "tool_use" || len(decoded.Content) != 5 {
		t.Fatalf("unexpected reply: %+v, %v", decoded, err)
	}
	saved := JSON(decoded.Content)
	if !strings.Contains(saved, `"thinking":""`) {
		t.Fatalf("missing text field in the signed reasoning block: %s", saved)
	}
	var replayed []Block
	if err := json.Unmarshal([]byte(saved), &replayed); err != nil {
		t.Fatal(err)
	}
	req := Request{ModelRef: "gemini/test", Messages: []Message{{Role: "assistant", Model: "gemini/test", Content: replayed}}}
	got := objects(Gemini(req)["contents"])[0]["parts"]
	want := []Object{
		{"text": "First reply.", "thoughtSignature": "text-1"},
		{"text": "Reasoning.", "thought": true, "thoughtSignature": "thought-1"},
		{"functionCall": Object{"id": "call-1", "name": "read", "args": Object{}}, "thoughtSignature": "call-sig"},
		{"text": "Second reply.", "thoughtSignature": "text-2"},
		{"text": "", "thought": true, "thoughtSignature": "thought-2"},
	}
	if JSON(got) != JSON(want) {
		t.Fatalf("replayed parts got %s, want %s", JSON(got), JSON(want))
	}
}

func TestGeminiCopiesAndCleansToolSchema(t *testing.T) {
	schema := Object{
		"$schema": "fixture", "type": "object", "required": []string{"name", "unknown"},
		"properties": Object{
			"name": Object{"type": "string", "$comment": "fixture"},
			"nested": Object{"type": "object", "required": []any{"ghost"},
				"anyOf": []any{Object{"$id": "fixture", "type": "integer"}}},
		},
	}
	original := JSON(schema)
	body := Gemini(Request{Tools: []Tool{{Name: "example", Schema: schema}}})
	decl := objects(objects(body["tools"])[0]["functionDeclarations"])[0]
	want := `{"properties":{"name":{"type":"string"},"nested":{"anyOf":[{"type":"integer"}],"type":"object"}},"required":["name"],"type":"object"}`
	if got := JSON(decl["parametersJsonSchema"]); got != want {
		t.Errorf("Gemini schema got %s, want %s", got, want)
	}
	if JSON(schema) != original {
		t.Fatalf("provider conversion mutated the saved tool schema: %s", JSON(schema))
	}
}

func TestResponsesRejectsUnavailableModels(t *testing.T) {
	const failed = "event: response.failed\ndata: {\"response\":{\"error\":{\"code\":\"model_not_found\",\"message\":\"Model unavailable.\"}}}\n\n"
	const failedBody = `{"status":"failed","error":{"code":"model_not_found","message":"Model unavailable."}}`
	const done = "event: response.done\ndata: " + `{"response":` + failedBody + `}` + "\n\n"
	const diagnostic = "data: {\"type\":\"error\",\"code\":\"model_not_found\",\"message\":\"Model unavailable.\"}\n\n"
	const partial = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Partial reply.\"}\n\n"
	for _, tc := range []struct {
		name, body string
		stream     bool
	}{
		{"response failed", failed, true},
		{"gateway diagnostic", diagnostic, true},
		{"failed JSON response", failedBody, false},
		{"failed terminal event", done, true},
		{"after a text delta", partial + failed, true},
		{"terminal event after a text delta", partial + done, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decode("responses", strings.NewReader(tc.body), tc.stream, nil)
			if err == nil || RetryableStreamError(err) {
				t.Fatalf("expected a non-retryable model rejection, got %v", err)
			}
		})
	}
}

func TestProviderStopReasons(t *testing.T) {
	cases := []struct {
		name, api, event, stop string
	}{
		{"filtered chat completion", "completions", `{"choices":[{"finish_reason":"content_filter"}]}`, "refusal"},
		{"blocked Gemini prompt", "gemini", `{"promptFeedback":{"blockReason":"SAFETY"}}`, "refusal"},
		{"filtered Gemini reply", "gemini", `{"candidates":[{"finishReason":"SPII"}]}`, "refusal"},
		{"Anthropic stop without a reason", "anthropic", `{"type":"message_stop"}`, ""},
		{"Responses output limit", "responses", `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}}`, "max_tokens"},
		{"unrecognized Responses condition", "responses", `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"unknown"}}}`, "end_turn"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := Decode(tc.api, strings.NewReader("data: "+tc.event+"\n\n"), true, nil)
			if err != nil || result.Stop != tc.stop {
				t.Fatalf("got stop=%q, error=%v, want %q", result.Stop, err, tc.stop)
			}
			if got := JSON(result.Content); got != "[]" {
				t.Fatalf("completed response without items returned %s", got)
			}
		})
	}
}

func TestCompletionsReplaysProviderReasoningField(t *testing.T) {
	fields := []string{"reasoning_content", "reasoning", "reasoning_text"}
	for _, field := range fields {
		t.Run(field, func(t *testing.T) {
			chunk := Object{"choices": []Object{{
				"delta": Object{field: "plan", "content": "reply"}, "finish_reason": "stop",
			}}}
			result, err := Decode("completions", strings.NewReader("data: "+JSON(chunk)+"\n\n"), true, nil)
			if err != nil {
				t.Fatal(err)
			}
			var blocks []Block
			if err := json.Unmarshal([]byte(JSON(result.Content)), &blocks); err != nil {
				t.Fatal(err)
			}
			req := Request{ModelRef: "provider/model", Messages: []Message{
				{Role: "assistant", Model: "provider/model", Content: blocks},
			}}
			same := objects(Completions(req)["messages"])[1]
			if same[field] != "plan" {
				t.Fatalf("stored reasoning was lost: %v", same)
			}
			req.ModelRef = "another/model"
			other := objects(Completions(req)["messages"])[1]
			for _, key := range fields {
				if _, ok := other[key]; ok {
					t.Fatalf("reasoning was sent to a different model: %v", other)
				}
			}
		})
	}
}

func TestDeepSeekToolRoundTripRetainsReasoningForSameModel(t *testing.T) {
	req := Request{
		Model: "deepseek-flash", ModelRef: "deepseek/deepseek-flash", AllowReasoning: true,
		Messages: []Message{{Role: "assistant", Model: "deepseek/deepseek-flash", Content: []Block{
			{Type: "thinking", Thinking: "Use the read tool.", providerFields: Object{"_reasoning_field": "reasoning_content"}},
			{Type: "tool_use", ID: "call_0", Name: "read", Input: Object{"path": "probe.txt"}},
		}}},
	}
	same := objects(Completions(req)["messages"])
	if got := same[1]["reasoning_content"]; got != "Use the read tool." {
		t.Fatalf("reasoning was lost: %v", got)
	}
	req.Model, req.ModelRef = "another-model", "another/another-model"
	different := objects(Completions(req)["messages"])
	if _, ok := different[1]["reasoning_content"]; ok {
		t.Fatal("reasoning leaked across model switch")
	}
}

func TestToolCallAndResultIDsMatchProviderLimits(t *testing.T) {
	id := "call|é:" + strings.Repeat("x", 76)
	req := Request{Messages: []Message{
		{Role: "assistant", Content: []Block{{Type: "tool_use", ID: id, Name: "read"}}},
		{Role: "user", Content: []Block{{Type: "tool_result", ToolID: id, Content: "file contents"}}},
	}}
	openAI, err := EncodeProvider(t.Context(), ProviderRequest{API: "completions", BaseURL: "https://api.openai.com/v1", Request: req})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, id string
		body     Object
	}{
		{"OpenAI Chat Completions", "call____" + strings.Repeat("x", 23) + "_b5cb2445", openAI.Body},
		{"compatible Chat Completions", "call____" + strings.Repeat("x", 47) + "_b5cb2445", Completions(req)},
		{"Responses", "call____" + strings.Repeat("x", 47) + "_b5cb2445", Responses(req)},
		{"Messages", "call____" + strings.Repeat("x", 56), Anthropic(req)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := JSON(tc.body)
			if strings.Count(body, JSON(tc.id)) != 2 {
				t.Errorf("want matching ID %q on the call and result: %s", tc.id, body)
			}
		})
	}
}

func TestToolCallArgumentsUseAdaJSONEscapes(t *testing.T) {
	req := Request{Messages: []Message{{Role: "assistant", Content: []Block{{
		Type: "tool_use", ID: "call_fixture", Name: "read",
		Input: Object{"comment": "\b\f\x7f<ok>", "literal": `\b`, "path": "note.txt"},
	}}}}}

	responses := objects(Responses(req)["input"])
	chat := objects(Completions(req)["messages"])
	calls := objects(chat[1]["tool_calls"])
	want := `{"comment":"\u0008\u000c\u007f<ok>","literal":"\\b","path":"note.txt"}`
	if got := responses[0]["arguments"]; got != want {
		t.Errorf("Responses arguments = %q, want %q", got, want)
	}
	if got := Obj(calls[0]["function"])["arguments"]; got != want {
		t.Errorf("Chat Completions arguments = %q, want %q", got, want)
	}
}

func TestGeminiReplaysOnlyTheSameModelsNativeCallID(t *testing.T) {
	cases := []struct{ name, nativeID, target, want string }{
		{"same model", "gemini-native", "gemini/first", "gemini-native"},
		{"different model", "gemini-native", "gemini/second", ""},
		{"provider omitted ID", "", "gemini/first", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			call := Object{"name": "read"}
			if tc.nativeID != "" {
				call["id"] = tc.nativeID
			}
			reply := Object{"candidates": []Object{{
				"content": Object{"parts": []Object{{"functionCall": call}}}, "finishReason": "STOP",
			}}}
			decoded, err := Decode("gemini", strings.NewReader(JSON(reply)), false, nil)
			if err != nil || len(decoded.Content) != 1 || decoded.Content[0].ID == "" {
				t.Fatalf("missing local tool call: %+v, %v", decoded, err)
			}
			var saved []Block
			if err := json.Unmarshal([]byte(JSON(decoded.Content)), &saved); err != nil {
				t.Fatal(err)
			}
			req := Request{ModelRef: tc.target, Messages: []Message{
				{Role: "assistant", Model: "gemini/first", Content: saved},
				{Role: "user", Content: []Block{{Type: "tool_result", ToolID: saved[0].ID, Content: "file contents"}}},
			}}
			content := objects(Gemini(req)["contents"])
			fn := Obj(objects(content[0]["parts"])[0]["functionCall"])
			result := Obj(objects(content[1]["parts"])[0]["functionResponse"])
			if Str(fn["id"]) != tc.want || Str(result["id"]) != tc.want || result["name"] != "read" {
				t.Errorf("unexpected call and result: %v, %v", fn, result)
			}
		})
	}
}

func TestProviderMetadataDoesNotMutateHistory(t *testing.T) {
	raw := Object{"type": "tool_use", "id": "call", "name": "lookup", "input": Object{"id": json.Number("9007199254740993")}}
	blocks, err := DecodePluginContent([]any{raw})
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Messages: []Message{
		{Role: "assistant", Content: blocks},
		{Role: "user", Content: []Block{ToolResultBlock("call", "", false, nil)}},
	}}
	history := JSON(req.Messages)
	for _, api := range []string{"responses", "completions", "gemini", "anthropic"} {
		plan, err := EncodeProvider(t.Context(), ProviderRequest{API: api, Request: req})
		if err != nil {
			t.Fatal(api, err)
		}
		body := JSON(plan.Body)
		if !strings.Contains(body, "9007199254740993") || strings.Contains(body, `"_native"`) || strings.Contains(body, `"_media"`) {
			t.Fatalf("%s request: %s", api, body)
		}
		if JSON(req.Messages) != history {
			t.Fatalf("%s modified recorded tool calls", api)
		}
	}
}

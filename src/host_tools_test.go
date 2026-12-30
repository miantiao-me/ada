package ada

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/miantiao-me/ada/src/wire"
)

func TestHostRequestPreCanceled(t *testing.T) {
	var out bytes.Buffer
	r := rpc{out: json.NewEncoder(&out)}
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errors.New("host deadline"))
	got := r.callHost(ctx, "s", wire.Block{Name: "fixture"})
	if !got.IsError || got.Content != "host deadline" || out.Len() != 0 || len(r.toolReplies) != 0 {
		t.Fatalf("canceled tool returned %+v, output %q, pending %d", got, out.String(), len(r.toolReplies))
	}
	if _, err := r.question(ctx, wire.Object{"sessionId": "s"}); err != context.Canceled {
		t.Fatalf("question returned %v", err)
	}
	var call, stop wire.Object
	dec := json.NewDecoder(&out)
	if dec.Decode(&call) != nil || dec.Decode(&stop) != nil || call["method"] != "_ada/question" || stop["method"] != "$/cancel_request" || wire.Obj(stop["params"])["requestId"] != call["id"] || len(r.toolReplies) != 0 {
		t.Fatalf("question %v, cancel %v, pending %d", call, stop, len(r.toolReplies))
	}
	r.answer(call["id"], wire.Object{"answer": "late"})
}

func TestHostAndQuestionReplies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		r := rpc{out: json.NewEncoder(&out)}
		var tool ToolResult
		var reply wire.Object
		var err error
		go func() { tool = r.callHost(t.Context(), "s", wire.Block{Name: "fixture"}) }()
		synctest.Wait()
		go func() { reply, err = r.question(t.Context(), wire.Object{"sessionId": "s"}) }()
		synctest.Wait()
		var call, question wire.Object
		dec := json.NewDecoder(&out)
		if dec.Decode(&call) != nil || dec.Decode(&question) != nil || call["method"] != "_ada/tool" || question["method"] != "_ada/question" || len(r.toolReplies) != 2 {
			t.Fatalf("call %v, question %v, pending %d", call, question, len(r.toolReplies))
		}
		r.answer(question["id"], wire.Object{"answer": "first"})
		r.answer(question["id"], wire.Object{"answer": "duplicate"})
		r.answer(call["id"], nil)
		synctest.Wait()
		if !tool.IsError || tool.Content != "host tool failed" || err != nil || reply["answer"] != "first" || len(r.toolReplies) != 0 {
			t.Fatalf("tool %+v, reply %v, error %v, pending %d", tool, reply, err, len(r.toolReplies))
		}
	})
}

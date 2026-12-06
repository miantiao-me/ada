#!/usr/bin/env python3
"""Local stand-in for four LLM wire APIs, speaking their real SSE formats:

  POST /v1/messages                                Anthropic Messages
  POST /v1/responses                               OpenAI Responses
  POST /v1/chat/completions                        OpenAI Chat Completions
  POST /v1beta/models/<id>:streamGenerateContent   Gemini (alt=sse)

Stateless script per protocol: if the request already carries a tool result
the model answers in text; otherwise it reasons, says a line and calls
`read {"path": "data.txt"}` (arguments streamed in fragments). The Anthropic
route rate-limits its very first request once (429). Every request (path,
auth headers, body) is appended to the log as one JSON line.

usage: fake_llm.py <port> <log.jsonl>"""
import json, sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

port, log_path = int(sys.argv[1]), sys.argv[2]
state = {"limited": False}
AUTH = ("x-api-key", "authorization", "x-goog-api-key", "anthropic", "x-session-id", "x-opencode-session")


def sse(data, event=None):
    head = f"event: {event}\n" if event else ""
    return (head + "data: " + (data if isinstance(data, str) else json.dumps(data)) + "\n\n").encode()


def has_tool_result(path, body):
    if path.endswith("/messages"):
        return any(b.get("type") == "tool_result" for m in body["messages"] if isinstance(m["content"], list) for b in m["content"])
    if path.endswith("/responses"):
        return any(i.get("type") == "function_call_output" for i in body["input"])
    if path.endswith("/chat/completions"):
        return any(m["role"] == "tool" for m in body["messages"])
    return any("functionResponse" in p for c in body["contents"] for p in c["parts"])


class H(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *a):
        pass

    def do_GET(self):
        self.send_response(200); self.send_header("content-length", "2"); self.end_headers(); self.wfile.write(b"ok")

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["content-length"])))
        hdrs = {k.lower(): v for k, v in self.headers.items() if k.lower().startswith(AUTH)}
        with open(log_path, "a") as f:
            f.write(json.dumps({"path": self.path, "headers": hdrs, "body": body}) + "\n")
        path = self.path.split("?")[0]
        if body.get("model") == "interrupted-history":
            pending = set()
            invalid = False
            for msg in body["messages"]:
                if msg["role"] == "tool":
                    call = msg["tool_call_id"]
                    invalid |= call not in pending
                    pending.discard(call)
                elif msg["role"] != "system":
                    invalid |= bool(pending)
                    pending.update(c["id"] for c in msg.get("tool_calls", []))
            if invalid or pending:
                payload = b'{"error":{"message":"tool history is missing a matching result"}}'
                self.send_response(400); self.send_header("content-type", "application/json"); self.send_header("content-length", str(len(payload))); self.end_headers()
                self.wfile.write(payload)
                return
        if path.endswith("/messages") and not state["limited"]:
            state["limited"] = True
            payload = b'{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}'
            self.send_response(429); self.send_header("content-type", "application/json"); self.send_header("content-length", str(len(payload))); self.end_headers()
            self.wfile.write(payload)
            return
        final = has_tool_result(path, body)
        self.send_response(200); self.send_header("content-type", "text/event-stream"); self.send_header("connection", "close"); self.end_headers()
        w = self.wfile.write
        if path.endswith("/messages"):
            self.anthropic(w, body, final)
        elif path.endswith("/responses"):
            self.openai_responses(w, body, final)
        elif path.endswith("/chat/completions"):
            self.completions(w, body, final)
        else:
            self.gemini(w, final)
        self.close_connection = True

    # --- Anthropic -----------------------------------------------------------
    def anthropic(self, w, body, final):
        if body["model"] in ("fixture-fallback", "fixture-pause"):
            self.anthropic_server_turn(w, body)
            return
        usage = {"input_tokens": 1200, "cache_read_input_tokens": 800, "output_tokens": 1}
        if body.get("speed") == "fast":
            usage["speed"] = "fast"  # as the Claude API reports fast mode
        w(sse({"type": "message_start", "message": {"id": "msg_a", "model": body["model"], "usage": usage}}, "message_start"))
        if not final:
            w(sse({"type": "content_block_start", "index": 0, "content_block": {"type": "thinking", "thinking": ""}}, "content_block_start"))
            thoughts = ["Need to look ", "at the file."]
            for t in thoughts:
                w(sse({"type": "content_block_delta", "index": 0, "delta": {"type": "thinking_delta", "thinking": t}}, "content_block_delta"))
            w(sse({"type": "content_block_delta", "index": 0, "delta": {"type": "signature_delta", "signature": "c2lnLXRlc3Q="}}, "content_block_delta"))
            w(sse({"type": "content_block_stop", "index": 0}, "content_block_stop"))
            w(b": ping comment\n\n")
            w(sse({"type": "content_block_start", "index": 1, "content_block": {"type": "text", "text": ""}}, "content_block_start"))
            for part in ["Let me ", "check ", "the file."]:
                w(sse({"type": "content_block_delta", "index": 1, "delta": {"type": "text_delta", "text": part}}, "content_block_delta"))
            w(sse({"type": "content_block_stop", "index": 1}, "content_block_stop"))
            w(sse({"type": "content_block_start", "index": 2, "content_block": {"type": "tool_use", "id": "toolu_fake_1", "name": "read", "input": {}}}, "content_block_start"))
            for frag in ['{"pa', 'th": "da', 'ta.txt","ticket":9007199', '254740993}']:
                w(sse({"type": "content_block_delta", "index": 2, "delta": {"type": "input_json_delta", "partial_json": frag}}, "content_block_delta"))
            w(sse({"type": "content_block_stop", "index": 2}, "content_block_stop"))
            w(sse({"type": "message_delta", "delta": {"stop_reason": "tool_use"}, "usage": {"output_tokens": 42}}, "message_delta"))
        else:
            w(sse({"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}}, "content_block_start"))
            w(sse({"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": "The file says hello."}}, "content_block_delta"))
            w(sse({"type": "content_block_stop", "index": 0}, "content_block_stop"))
            w(sse({"type": "message_delta", "delta": {"stop_reason": "end_turn"}, "usage": {"output_tokens": 7}}, "message_delta"))
        w(sse({"type": "message_stop"}, "message_stop"))

    def anthropic_server_turn(self, w, body):
        def emit(kind, **fields):
            w(sse(dict(type=kind, **fields), kind))

        def block(index, initial, *deltas):
            emit("content_block_start", index=index, content_block=initial)
            for delta in deltas:
                emit("content_block_delta", index=index, delta=delta)
            emit("content_block_stop", index=index)

        emit("message_start", message={"model": body["model"], "usage": {"input_tokens": 10}})
        continued = any(message["role"] == "assistant" for message in body["messages"])
        if continued:
            block(0, {"type": "text", "text": "The server turn continued."})
            stop = "end_turn"
        else:
            block(0, {"type": "tool_use", "id": "declined", "name": "read", "input": {}},
                  {"type": "input_json_delta", "partial_json": '{"path":"declined.txt"}'})
            block(1, {"type": "fallback", "model": "secondary-fixture"})
            block(2, {"type": "redacted_thinking", "data": "mock-encrypted-data"})
            block(3, {"type": "thinking", "thinking": ""},
                  {"type": "thinking_delta", "thinking": "Continue on the secondary model."},
                  {"type": "signature_delta", "signature": "part-one-"},
                  {"type": "signature_delta", "signature": "part-two"})
            block(4, {"type": "server_tool_use", "id": "srv_search", "name": "web_search", "input": {}},
                  {"type": "input_json_delta", "partial_json": '{"query":'},
                  {"type": "input_json_delta", "partial_json": '"fixture"}'})
            block(5, {"type": "web_search_tool_result", "tool_use_id": "srv_search", "content": [
                {"type": "web_search_result", "url": "https://example.invalid/fixture", "title": "Fixture", "encrypted_content": "mock"}
            ]})
            block(6, {"type": "text", "text": "Found a reference."},
                  {"type": "citations_delta", "citation": {"type": "web_search_result_location", "url": "https://example.invalid/fixture"}})
            if body["model"] == "fixture-fallback":
                block(7, {"type": "tool_use", "id": "active", "name": "read", "input": {}},
                      {"type": "input_json_delta", "partial_json": '{"path":"data.txt"}'})
            stop = "pause_turn" if body["model"] == "fixture-pause" else "tool_use"
        emit("message_delta", delta={"stop_reason": stop}, usage={"output_tokens": 5})
        emit("message_delta", usage={"output_tokens": 6})
        emit("message_stop")

    # --- OpenAI Responses ------------------------------------------------------
    def openai_responses(self, w, body, final):
        def ev(d):
            w(sse(d, d["type"]))
        ev({"type": "response.created", "response": {"id": "resp_1", "model": body["model"], "status": "in_progress"}})
        if not final:
            rs = {"type": "reasoning", "id": "rs_1", "summary": [], "encrypted_content": "ENCRYPTED-REASONING-1"}
            ev({"type": "response.output_item.added", "output_index": 0, "item": {"type": "reasoning", "id": "rs_1", "summary": []}})
            for t in ["Need the ", "file."]:
                ev({"type": "response.reasoning_summary_text.delta", "output_index": 0, "summary_index": 0, "delta": t})
            ev({"type": "response.reasoning_summary_part.done", "output_index": 0, "summary_index": 0})
            ev({"type": "response.output_item.done", "output_index": 0, "item": dict(rs, summary=[{"type": "summary_text", "text": "Need the file."}])})
            ev({"type": "response.output_item.added", "output_index": 1, "item": {"type": "message", "id": "msg_1", "role": "assistant", "content": []}})
            for t in ["Checking ", "it."]:
                ev({"type": "response.output_text.delta", "output_index": 1, "content_index": 0, "delta": t})
            ev({"type": "response.output_item.done", "output_index": 1, "item": {"type": "message", "id": "msg_1", "role": "assistant", "content": [{"type": "output_text", "text": "Checking it."}]}})
            ev({"type": "response.output_item.added", "output_index": 2, "item": {"type": "function_call", "id": "fc_1", "call_id": "call_RESP_1", "name": "read", "arguments": ""}})
            for frag in ['{"path":', ' "data.txt","ticket":9007199254740993}']:
                ev({"type": "response.function_call_arguments.delta", "output_index": 2, "delta": frag})
            ev({"type": "response.output_item.done", "output_index": 2, "item": {"type": "function_call", "id": "fc_1"}})
            ev({"type": "response.output_item.added", "output_index": 3, "item": {"type": "function_call", "id": "fc_2", "call_id": "call_RESP_2", "name": "read"}})
            ev({"type": "response.function_call_arguments.delta", "output_index": 3, "delta": '{"path": "data.txt"}'})
        else:
            ev({"type": "response.output_item.added", "output_index": 0, "item": {"type": "message", "id": "msg_2", "role": "assistant", "content": []}})
            ev({"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "delta": "Responses says hello."})
            ev({"type": "response.output_item.done", "output_index": 0, "item": {"type": "message", "id": "msg_2", "role": "assistant", "content": [{"type": "output_text", "text": "Responses says hello."}]}})
        ev({"type": "response.completed", "response": {"id": "resp_1", "status": "completed", "service_tier": "default", "usage": {"input_tokens": 900, "input_tokens_details": {"cached_tokens": 300}, "output_tokens": 50}}})

    # --- OpenAI Chat Completions ----------------------------------------------
    def completions(self, w, body, final):
        def chunk(delta, finish=None, usage=None):
            c = {"id": "chatcmpl-1", "model": body["model"], "choices": [{"index": 0, "delta": delta, "finish_reason": finish}]}
            if usage is not None:
                c = {"id": "chatcmpl-1", "model": body["model"], "choices": [], "usage": usage}
            w(sse(c))
        if self.path.startswith("/chat-tool-stream/"):
            self.completions_tool_stream(chunk, body)
        elif body["model"] == "interrupted-history":
            if final:
                chunk({"content": "Continued after the interrupted call."}, "stop")
            else:
                chunk({"tool_calls": [
                    {"index": i, "id": f"interrupted_{name}", "function": {"name": "read", "arguments": '{"path":"data.txt"}'}}
                    for i, name in enumerate(("first", "second"))
                ]}, "tool_calls")
        elif body["model"] == "affinity-free":
            child = any("child affinity fixture" in str(m["content"]) for m in body["messages"] if m["role"] == "user")
            if final or child:
                chunk({"content": "Affinity fixture done."}, "stop")
            else:
                args = json.dumps({"description": "Check the fixture", "task": "child affinity fixture"})
                chunk({"tool_calls": [{"index": 0, "id": "call_agent", "function": {"name": "agent", "arguments": args}}]}, "tool_calls")
        elif body["model"] == "tool-args":
            if not final:
                encoded = json.dumps(json.dumps({"path": "repair.txt", "offset": "2", "limit": "1"}))
                truncated = '{"path":"must-not-exist.txt","content":"unfinished"'
                chunk({"tool_calls": [
                    {"index": 0, "id": "call_encoded", "type": "function", "function": {"name": "read", "arguments": encoded[:14]}},
                    {"index": 1, "id": "call_truncated", "type": "function", "function": {"name": "write", "arguments": truncated}},
                ]})
                chunk({"tool_calls": [{"index": 0, "function": {"arguments": encoded[14:]}}]}, "tool_calls")
            else:
                chunk({"content": "Recovered from a bad call."}, "stop")
        elif not final:
            chunk({"role": "assistant", "reasoning_content": "Thinking about "})
            chunk({"reasoning_content": "the file."})
            chunk({"content": "Reading "})
            chunk({"content": "now."})
            chunk({"tool_calls": [{"index": 0, "id": "call_chat_1", "type": "function", "function": {"name": "read", "arguments": ""}}]})
            chunk({"tool_calls": [{"index": 0, "function": {"arguments": '{"path"'}}]})
            chunk({"tool_calls": [{"index": 0, "function": {"arguments": ': "data.txt","ticket":9007199254740993}'}}]})
            chunk({}, "tool_calls")
        else:
            chunk({"content": "Chat says hello."})
            chunk({}, "stop")
        chunk(None, usage={"prompt_tokens": 700, "completion_tokens": 30, "prompt_tokens_details": {"cached_tokens": 100, "cache_write_tokens": 25}, "cost": 0.0123})
        w(b"data: [DONE]\n\n")

    def completions_tool_stream(self, chunk, body):
        results = {message["tool_call_id"] for message in body["messages"] if message["role"] == "tool"}
        if not results:
            chunk({"reasoning_content": "Read the first two files."})
            chunk({"tool_calls": [
                {"id": "call_first", "function": {"name": "read", "arguments": '{"path":"first.txt"}'}},
                {"function": {"name": "read", "arguments": '{"path":"second.txt"}'}},
            ]}, "stop")
        elif "call_third" not in results:
            for fragment in ('{"path":', '"third.txt"}'):
                chunk({"tool_calls": [{"index": 0, "id": "call_third", "function": {"name": "read", "arguments": fragment}}]})
            chunk({}, "tool_calls")
        else:
            chunk({"content": "Inspected the three files."}, "stop")

    # --- Gemini ----------------------------------------------------------------
    def gemini(self, w, final):
        def chunk(parts, finish=None, usage=False):
            c = {"candidates": [{"content": {"role": "model", "parts": parts}, "index": 0}], "modelVersion": "gemini-fake", "responseId": "gem_1"}
            if finish:
                c["candidates"][0]["finishReason"] = finish
            if usage:
                c["usageMetadata"] = {"promptTokenCount": 600, "cachedContentTokenCount": 200, "candidatesTokenCount": 20, "thoughtsTokenCount": 10}
            w(sse(c))
        if self.path.startswith("/gemini-tool-media/"):
            if final:
                chunk([{"text": "Gemini handled the tool response."}], "STOP", True)
            else:
                chunk([{"functionCall": {"id": "file_call", "name": "read", "args": {"path": "guide.pdf"}},
                        "thoughtSignature": "R0VNLUNBTEw="}], "STOP", True)
        elif not final:
            chunk([{"text": "Considering ", "thought": True}])
            chunk([{"text": "the file.", "thought": True, "thoughtSignature": "R0VNLVRIT1VHSFQ="}])
            chunk([{"text": "Gemini reads."}])
            chunk([{"functionCall": {"id": "gemini-native-1", "name": "read", "args": {"path": "data.txt", "ticket": 9007199254740993}}, "thoughtSignature": "R0VNLUNBTEw="}])
            chunk([{"text": " Waiting for the result.", "thoughtSignature": "R0VNLVRFWFQ="}])
            chunk([{"thought": True, "thoughtSignature": "R0VNLVBBVVNF"}], "STOP", True)
        else:
            chunk([{"text": "Gemini says hello."}], "STOP", True)


server = ThreadingHTTPServer(("127.0.0.1", port), H)
if port == 0:
    print(server.server_port, flush=True)
server.serve_forever()

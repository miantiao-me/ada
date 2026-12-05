#!/usr/bin/env python3
"""Drives `ada acp` like an ACP v2 client: prompt (messageId, then state
updates), answer a permission request, spawn a sub-agent (child session),
resume with history replay, config options, error codes."""
import json, subprocess, sys
from datetime import datetime, timezone

ada, cwd = sys.argv[1], sys.argv[2]
p = subprocess.Popen([ada, "acp"], cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, bufsize=1)
nid = 0
log = []  # every notification, in order: (outer sessionId, update)

def send(obj):
    p.stdin.write(json.dumps(obj) + "\n"); p.stdin.flush()

def pump_until(pred):
    """Reads messages until pred(msg) is true; records updates, answers permissions."""
    while True:
        msg = json.loads(p.stdout.readline())
        if msg.get("method") == "session/update":
            log.append((msg["params"]["sessionId"], msg["params"]["update"]))
        elif msg.get("method") == "session/request_permission":
            print("permission asked:", msg["params"]["title"], "| subject:", msg["params"]["subject"]["type"])
            send({"jsonrpc": "2.0", "id": msg["id"], "result": {"outcome": {"outcome": "selected", "optionId": "allow"}}})
        if pred(msg):
            return msg

def call(method, params):
    global nid
    nid += 1; my = nid
    send({"jsonrpc": "2.0", "id": my, "method": method, "params": params})
    return pump_until(lambda m: m.get("id") == my and "method" not in m)

def idle(sid):
    return lambda m: m.get("method") == "session/update" and m["params"]["sessionId"] == sid \
        and m["params"]["update"].get("sessionUpdate") == "state_update" and m["params"]["update"]["state"] == "idle"

p.stdin.write(" \t\nnull\n{\n[]\n")
p.stdin.flush()
for code, text in ((-32700, "parse error"), (-32600, "batches are not supported")):
    assert json.loads(p.stdout.readline()) == {"jsonrpc": "2.0", "id": None, "error": {"code": code, "message": text}}

for frame in (r'{"id":1,"method":"initialize","meth\u006fd":"session/list"}',
              r'{"id":1,"method":"initialize","params":{"protocolVersion":1,"protocolVersion":2}}',
              r'{"id":1,"method":"initialize","params":{"unused":"\ud800"}}'):
    p.stdin.write(frame + "\n"); p.stdin.flush()
    assert json.loads(p.stdout.readline()) == {"jsonrpc": "2.0", "id": None, "error": {"code": -32700, "message": "parse error"}}

send({"jsonrpc": "2.0", "method": "fixture/notification"})
large_id = 9223372036854775807
send({"jsonrpc": "2.0", "id": large_id, "method": "fixture/unknown", "ID": 1, "METHOD": "initialize"})
assert json.loads(p.stdout.readline()) == {"jsonrpc": "2.0", "id": large_id,
    "error": {"code": -32601, "message": "method not found: fixture/unknown"}}

r = call("session/new", {"cwd": cwd})
print("before initialize:", r["error"]["code"])
r = call("initialize", {"protocolVersion": 0, "info": {"name": "t", "version": "0"}})
print("v0 initialize:", r["error"]["code"], r["error"]["data"])
print("invalid initialize:", call("initialize", {"protocolVersion": 1.5})["error"]["code"])
assert call("initialize", {"protocolVersion": 2.0})["error"]["code"] == -32602
print("ACP framing keeps request IDs and distinguishes parse errors from unsupported batches")
r = call("initialize", {"protocolVersion": 3, "info": {"name": "t", "version": "0"}, "capabilities": {}})
print("initialize:", r["result"]["protocolVersion"], r["result"]["info"]["name"], "session" in r["result"]["capabilities"])
r = call("session/new", {"cwd": cwd})
sid = r["result"]["sessionId"]
print("config options:", [c["configId"] for c in r["result"]["configOptions"]])

start = len(log)
prompt = [{"type": "text", "text": "write a file"}, {"type": "resource_link", "name": "notes", "uri": "file:///docs/notes.md"}]
params = {"sessionId": sid, "prompt": prompt, "idempotencyKey": "k-1"}
r = call("session/prompt", params)
mid = r["result"]["messageId"]
pump_until(idle(sid))
if not any(s == sid and u.get("title") == "Write acp.txt" for s, u in log[start:]):
    pump_until(lambda m: m.get("method") == "session/update" and m["params"]["sessionId"] == sid
               and m["params"]["update"].get("title") == "Write acp.txt")
ups = [u for s, u in log[start:] if s == sid]
kinds = [u["sessionUpdate"] for u in ups]
states = [u["state"] for u in ups if u["sessionUpdate"] == "state_update"]
print("messageId:", mid.startswith("e_"), "| states:", states, "| stop:", [u.get("stopReason") for u in ups if u["sessionUpdate"] == "state_update"][-1])
print("updates:", sorted(set(kinds)), "chunks:", kinds.count("agent_message_chunk"))
print("tool statuses:", [u.get("status") for u in ups if u["sessionUpdate"] == "tool_call_update"])
print("user_message:", any(u["sessionUpdate"] == "user_message" and u["messageId"] == mid for u in ups))
assert [u["content"] for u in ups if u["sessionUpdate"] == "user_message"] == [prompt], ups
assert not any(u["sessionUpdate"] == "agent_thought_chunk" for u in ups), ups
live = {}
for u in ups:
    if u["sessionUpdate"] == "agent_message_chunk":
        key = (u["sessionUpdate"].removesuffix("_chunk"), u["messageId"])
        live[key] = live.get(key, "") + u["content"]["text"]
print("usage:", [("cost" in u and "size" in u) for u in ups if u["sessionUpdate"] == "usage_update"])
print("titles:", [u.get("title") for u in ups if u["sessionUpdate"] == "session_info_update"])
r = call("session/prompt", params)
print("idempotent retry:", r["result"]["messageId"] == mid)

# a sub-agent: announced on the parent before any update carries its id
start = len(log)
call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "ask an explorer"}]})
pump_until(idle(sid))
child = None; order_ok = True; child_kinds = []; link = False
for s, u in log[start:]:
    if u["sessionUpdate"] == "subagent_update" and s == sid and child is None:
        child = u["sessionId"]
    elif s not in (sid,):
        if child is None or s != child: order_ok = False
        child_kinds.append(u["sessionUpdate"])
    if s == sid and u["sessionUpdate"] == "tool_call_update" and any(c.get("type") == "session" for c in u.get("content") or []):
        link = True
print("subagent announced first:", child is not None and order_ok)
print("child updates:", sorted(set(child_kinds)))
print("parent links child:", link)
r = call("session/prompt", {"sessionId": child, "prompt": [{"type": "text", "text": "x"}]})
print("prompt to child:", r["error"]["code"])

start = len(log)
r = call("session/resume", {"sessionId": sid, "cwd": cwd, "replayFrom": {"type": "start"}})
print("replayed:", [u["sessionUpdate"] for s, u in log[start:] if s == sid][:3], "complete:", any(u["sessionUpdate"] == "replay_complete" for s, u in log[start:]))
history = [u for s, u in log[start:] if s == sid]
assert history[0]["messageId"] == mid and isinstance(history[0]["content"], list), history[0]
saved = {(u["sessionUpdate"], u["messageId"]): u["content"][0]["text"] for u in history if u["sessionUpdate"] in ("agent_message", "agent_thought")}
assert live and all(saved.get(k) == v for k, v in live.items()), (live, saved)
assert any(kind == "agent_thought" and text == "The fixture needs updating."
           for (kind, _), text in saved.items()), saved
tool = next(u for u in history if u["sessionUpdate"] == "tool_call_update" and u.get("rawInput", {}).get("path") == "acp.txt")
assert (tool["name"], tool["kind"], tool["title"], tool["status"]) == ("write", "edit", "write acp.txt", "pending"), tool
assert tool["rawInput"]["ticket"] == 9007199254740993, tool
assert any(s == sid and u.get("toolCallId") == tool["toolCallId"] and u.get("status") == "in_progress"
           and u.get("rawInput") == tool["rawInput"] for s, u in log[:start]), tool
marker = next(i for i, u in enumerate(history) if u["sessionUpdate"] == "replay_complete")
assert any(u.get("sessionId") == child and u.get("state") == {"state": "idle"} for u in history[marker+1:]), history
assert history[-1] == {"sessionUpdate": "state_update", "state": "idle", "background": []}, history[-1]
print("v2 replay preserves message IDs, tool metadata and child state")
r = call("session/resume", {"sessionId": "s_nope", "cwd": cwd})
print("resume unknown:", r["error"]["code"])
for invalid in ("s_nope", sid[:-1]):
    expected = {"code": -32002, "message": "unknown or inactive session", "data": {"sessionId": invalid}}
    for method, extra in (
        ("session/resume", {}),
        ("session/prompt", {"prompt": [{"type": "text", "text": "unexpected"}]}),
        ("session/set_config_option", {"configId": "mode", "value": "yolo"}),
    ):
        reply = call(method, dict(sessionId=invalid, **extra))
        assert reply.get("error") == expected, reply
    assert call("session/close", {"sessionId": invalid})["result"] == {}
assert call("session/prompt", params)["result"]["messageId"] == mid
assert call("session/prompt", {"sessionId": sid})["error"]["message"] == "prompt is required"
assert call("session/prompt", {"sessionId": sid, "prompt": None})["error"]["message"] == "prompt must be a non-empty array of content blocks"
print("v2 requires full session IDs and leaves the session active after a shortened close")
r = call("session/list", {})
ids = [s["sessionId"] for s in r["result"]["sessions"]]
print("list:", sid in ids and child not in ids)
print("listed title:", [x.get("title") for x in r["result"]["sessions"] if x["sessionId"] == sid])
listed = next(x for x in r["result"]["sessions"] if x["sessionId"] == sid)
last_activity = datetime.strptime(listed["updatedAt"], "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=timezone.utc)
print("listed activity:", 0 <= (datetime.now(timezone.utc) - last_activity).total_seconds() < 60)
r = call("_ada/tree", {"sessionId": sid})
print(r["result"]["tree"].strip().splitlines()[-1])
catalog = call("_ada/models", {})["result"]
assert [m["modelId"] for m in catalog["models"][:4]] == [
    "anthropic/claude-opus-5-5", "anthropic/claude-fable-5-2",
    "anthropic/claude-sonnet-5-5", "anthropic/claude-haiku-5-5",
]
model = next(m for m in catalog["models"] if m["modelId"] == "openai/gpt-6.2-sol")
assert model == {
    "modelId": "openai/gpt-6.2-sol", "name": "GPT-6.2 Sol",
    "api": "openai-responses", "context": 1050000,
}, model
r = call("session/set_config_option", {"sessionId": sid, "configId": "model", "type": "id", "value": model["modelId"]})
print("set model:", [c["currentValue"] for c in r["result"]["configOptions"] if c["configId"] == "model"][0])
assert call("_ada/models", {})["result"] == catalog
print("model catalog exposes protocol fields in catalog order")
start = len(log)
assert call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "Use the selected model."}]})["result"]["messageId"]
pump_until(idle(sid))
assert any(u.get("content", {}).get("text") == "Switched."
           for s, u in log[start:] if s == sid and u["sessionUpdate"] == "agent_message_chunk")
r = call("session/set_config_option", {"sessionId": sid, "configId": "model", "type": "id", "value": "nope/x"})
print("set model bad:", r["error"]["code"])
r = call("nope", {})
print("unknown method error:", r["error"]["code"])
assert call("session/close", {"sessionId": sid})["result"] == {}
error = call("session/prompt", params)["error"]
assert error == {"code": -32002, "message": "unknown or inactive session", "data": {"sessionId": sid}}, error
p.stdin.close(); p.wait(timeout=10)
print("exit:", p.returncode)

p = subprocess.Popen([ada, "acp"], cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, bufsize=1)
try:
    call("initialize", {"protocolVersion": 2, "capabilities": {}})
    mark = len(log)
    call("session/resume", {"sessionId": sid, "cwd": cwd})
    assert not any(u["sessionUpdate"] in ("user_message", "agent_message", "replay_complete") for _, u in log[mark:]), log[mark:]
    retry = call("session/prompt", params)
    assert retry.get("result", {}).get("messageId") == mid, retry
    print("idempotent retry after reconnect")
finally:
    p.stdin.close(); p.wait(timeout=10)

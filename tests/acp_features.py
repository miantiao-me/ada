"""ACP checks for the harness features: commands advertised, image
prompts, approval with a diff and an "always" rule that is saved."""
import base64
import hashlib
import json
import os
import subprocess
import sys
from pathlib import Path

ada, cwd = sys.argv[1], sys.argv[2]
p = subprocess.Popen([ada, "rpc"], cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, bufsize=1)
nid = 0
perms = []
updates = []

def send(obj):
    p.stdin.write(json.dumps(obj) + "\n"); p.stdin.flush()

def pump_until(pred):
    while True:
        msg = json.loads(p.stdout.readline())
        if msg.get("method") == "session/update":
            updates.append(msg["params"])
        if msg.get("method") == "session/request_permission":
            perms.append(msg["params"])
            pick = "always" if any(o["optionId"] == "always" for o in msg["params"]["options"]) else "allow"
            send({"jsonrpc": "2.0", "id": msg["id"], "result": {"outcome": {"outcome": "selected", "optionId": pick}}})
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

r = call("initialize", {"protocolVersion": 2, "info": {"name": "t", "version": "0"}, "capabilities": {}})
print("image capability:", "image" in r["result"]["capabilities"]["session"]["prompt"])
print("audio capability:", "audio" in r["result"]["capabilities"]["session"]["prompt"])
r = call("session/new", {"cwd": cwd})
sid = r["result"]["sessionId"]
print("commands:", sorted(c["name"] for c in r["result"]["availableCommands"]))
png = "iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAYAAABytg0kAAAAEUlEQVR4nGP4z8DwH4QZYAwAR8oH+WdZbrcAAAAASUVORK5CYII="
wav = "UklGRiQAAABXQVZFZm10IBAAAAABAAEARKwAAIhYAQACABAAZGF0YQAAAAA="
pdf = "JVBERi0xLjQKMSAwIG9iajw8Pj5lbmRvYmoKJSVFT0YK"
raw_bin = "UEsDBAoAAAAAAP//AAAAAAAAAAAAAAAAAA=="
r = call("session/prompt", {"sessionId": sid, "prompt": [
    {"type": "text", "text": "edit it"},
    {"type": "image", "mimeType": "image/png", "data": png},
    {"type": "audio", "mimeType": "audio/wav", "data": wav},
    {"type": "resource", "resource": {"uri": "file:///docs/spec.pdf", "mimeType": "application/pdf", "blob": pdf}},
    {"type": "resource", "resource": {"uri": "file:///docs/data.zip", "mimeType": "application/zip", "blob": raw_bin}},
    {"type": "resource", "resource": {"uri": "file:///docs/notes.txt", "text": "Editor notes.", "data": "editor metadata"}},
    {"type": "resource", "resource": {"uri": 'file:///docs/"draft"\b\f\x7f.txt', "text": "Draft notes."}},
    {"type": "resource", "resource": {"uri": "file:///docs/blank.txt", "text": "Unused fallback text.", "blob": " \t\r\n"}},
]})
assert "result" in r, r
print("prompt accepted:", "result" in r)
pump_until(idle(sid))
bad = call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "x"}, {"type": "image", "mimeType": "image/png", "data": "aGVsbG8="}]})
print("bad image rejected:", bad.get("error", {}).get("message", ""))
bad_audio = call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "x"}, {"type": "audio", "mimeType": "audio/wav", "data": "aGVsbG8="}]})
print("bad audio rejected:", bad_audio.get("error", {}).get("message", ""))
for q in perms:
    tc = q["subject"].get("toolCall", {})
    diff = "".join(c["content"]["text"] for c in tc.get("content", []))
    print("permission:", q["title"], "| always:", [o["name"] for o in q["options"] if o["optionId"] == "always"], "| diff:", "+new line" in diff)

checkpoint = call("_ada/checkpoint/export", {"sessionId": sid})["result"]
first = next(event for event in checkpoint["events"] if event["kind"] == "user")
assert first["payload"]["text"] == (
    'edit it\n\n<resource uri="file:///docs/notes.txt">\nEditor notes.\n</resource>\n\n'
    r'<resource uri="file:///docs/\"draft\"\u0008\u000c\u007f.txt">' '\nDraft notes.\n</resource>'
), first
start = first["id"]
head = checkpoint["session"]["head"]
edited = (Path(cwd) / "a.txt").resolve()
for event, params, restored, text in (
    (start, {"files": False}, [], "new line\n"),
    (head, {"files": False}, [], "new line\n"),
    (start, {}, [str(edited)], "old line\n"),
    (head, {}, [str(edited)], "new line\n"),
):
    reply = call("_ada/rewind", {"eventId": event[-8:], **params})
    assert reply.get("result") == {
        "sessionId": sid, "head": event, "restored": restored, "conflicts": [], "failed": [],
    }, reply
    assert edited.read_text() == text
assert call("_ada/rewind", {"eventId": "missing-event"})["error"] == {
    "code": -32602, "message": "unknown eventId",
}
print("rewind finds the owning session and restores file snapshots")

saved_project = Path(cwd) / "saved-project"
relocated_project = Path(cwd) / "relocated-project"
for mode, expected in (("saved", saved_project), ("relocated", relocated_project)):
    sid = f"s_acp_checkpoint_{mode}"
    event_id = f"e_acp_checkpoint_{mode}"
    assistant_id = f"{event_id}_reply"
    start_id = f"{event_id}_start"
    stamp = 1797123456789012345
    counter = 9007199254740993
    content = b"checkpoint snapshot\n"
    digest = hashlib.sha256(content).hexdigest()
    recorded = saved_project / "value.txt"
    checkpoint = {
        "format": "ada-checkpoint", "version": 2, "children": [],
        "session": {"id": sid, "cwd": str(saved_project), "title": mode, "head": assistant_id},
        "blobs": {digest: base64.b64encode(content).decode()},
        "events": [{"id": start_id, "ts_ns": stamp - 1, "kind": "user", "payload": {"text": "Create a file."}},
        {"id": event_id, "parent_id": start_id, "ts_ns": stamp, "kind": "tool_result", "payload": {
            "counter": counter, "files": [{"path": str(recorded), "rel": "value.txt", "before": None, "after": digest}],
        }}, {"id": assistant_id, "parent_id": event_id, "ts_ns": stamp + 1, "kind": "assistant", "payload": {
            "content": [{"type": "tool_use", "id": "toolu_fixture", "name": "lookup", "input": {"id": counter}}],
        }}],
    }
    params = {"checkpoint": checkpoint}
    if mode == "relocated":
        params["cwd"] = str(relocated_project)
    response = call("_ada/checkpoint/import", params)
    assert response.get("result", {}).get("sessionId") == sid, response
    exported = call("_ada/checkpoint/export", {"sessionId": sid})
    assert exported["result"]["format"] == "ada-checkpoint" and exported["result"]["version"] == 2, exported
    assert exported["result"]["session"]["cwd"] == str(expected), exported
    event = next(event for event in exported["result"]["events"] if event["id"] == event_id)
    assert event["ts_ns"] == stamp and event["payload"]["counter"] == counter, event
    assert event["payload"]["files"][0]["path"] == str(recorded), event
    expected.mkdir(exist_ok=True)
    restored_file = expected / "value.txt"
    restored_path = str(restored_file.resolve())
    restored_file.write_bytes(content)
    if mode == "relocated":
        recorded.write_bytes(b"local changes in the original project\n")
    reply = call("_ada/rewind", {"eventId": start_id})
    assert reply.get("result", {}).get("restored") == [restored_path] and not restored_file.exists(), reply
    reply = call("_ada/rewind", {"eventId": assistant_id})
    assert reply.get("result", {}).get("restored") == [restored_path] and restored_file.read_bytes() == content, reply
    if mode == "relocated":
        assert recorded.read_bytes() == b"local changes in the original project\n"
    start = len(updates)
    resumed = call("session/resume", {"sessionId": sid, "replayFrom": {"type": "start"}})
    assert "result" in resumed, resumed
    tool, = [u["update"] for u in updates[start:] if u["sessionId"] == sid and u["update"].get("toolCallId") == "toolu_fixture"]
    assert tool["rawInput"] == {"id": counter}, tool
print("checkpoint import preserves or relocates the project")

sid = call("session/new", {"cwd": cwd})["result"]["sessionId"]
size = 32 << 20
resource = {"uri": "file:///docs/readings.bin", "mimeType": "application/octet-stream",
            "blob": base64.b64encode(bytes(size)).decode()}
prompt = [{"type": "text", "text": "Read the fixture metadata."}, {"type": "resource", "resource": resource}]
assert call("session/prompt", {"sessionId": sid, "prompt": prompt})["result"]["messageId"]
ended = pump_until(idle(sid))["params"]["update"]
assert ended["stopReason"] == "end_turn", ended
uploads = list((Path(os.environ["XDG_DATA_HOME"]) / "ada" / "uploads").rglob("readings.bin"))
assert len(uploads) == 1 and uploads[0].stat().st_size == size
resource["blob"] = base64.b64encode(bytes(size + 1)).decode()
error = call("session/prompt", {"sessionId": sid, "prompt": prompt})["error"]
assert error == {"code": -32602, "message": "resource 1: file is larger than 32 MB"}, error
assert any(session["sessionId"] == sid for session in call("session/list", {})["result"]["sessions"])
print("ACP accepts a 32 MB resource and rejects a larger one without disconnecting")
p.stdin.close(); p.wait(timeout=10)

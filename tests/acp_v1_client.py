"""Drives `ada acp` like an ACP v1 client: prompt (answered with the stop
reason), a permission request for a tool call announced first, a sub-agent
kept out of view (no `subagents` capability), session/load replay, modes,
config options, cancel. A second connection advertises `subagents` and
`session.notices` and sees the child session.

usage: acp_v1_client.py ADA CWD MOCK_FOR_SECOND_CONNECTION"""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time

ada, cwd, mock2 = sys.argv[1], sys.argv[2], sys.argv[3]

class Conn:
    def __init__(self, env=None, binary=ada):
        self.p = subprocess.Popen([binary, "acp"], cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, bufsize=1, env=env)
        self.nid = 0
        self.log = []    # every session/update, in order: (sessionId, update)
        self.perms = []  # (index into log when asked, params)

    def send(self, obj):
        self.p.stdin.write(json.dumps(obj) + "\n"); self.p.stdin.flush()

    def pump_until(self, pred):
        while True:
            msg = json.loads(self.p.stdout.readline())
            if msg.get("method") == "session/update":
                self.log.append((msg["params"]["sessionId"], msg["params"]["update"]))
            elif msg.get("method") == "session/request_permission":
                self.perms.append((len(self.log), msg["params"]))
                self.send({"jsonrpc": "2.0", "id": msg["id"], "result": {"outcome": {"outcome": "selected", "optionId": "allow"}}})
            if pred(msg):
                return msg

    def call(self, method, params):
        self.nid += 1; my = self.nid
        self.send({"jsonrpc": "2.0", "id": my, "method": method, "params": params})
        return self.pump_until(lambda m: m.get("id") == my and "method" not in m)

    def close(self):
        self.p.stdin.close(); self.p.wait(timeout=10)
        return self.p.returncode

c = Conn()
r = c.call("session/new", {"cwd": cwd, "mcpServers": []})
print("before initialize:", r["error"]["code"])
r = c.call("initialize", {"protocolVersion": 0})
print("v0 initialize:", r["error"]["code"], r["error"]["data"])
r = c.call("initialize", {"protocolVersion": 1, "clientCapabilities": {"fs": {"readTextFile": False, "writeTextFile": False}, "terminal": False}, "clientInfo": {"name": "t", "version": "0"}})
res = r["result"]; caps = res["agentCapabilities"]
print("initialize:", res["protocolVersion"], res["agentInfo"]["name"], caps["loadSession"], caps["promptCapabilities"]["image"], sorted(caps["sessionCapabilities"]), [(m["id"], m.get("type")) for m in res["authMethods"]])
assert caps["promptCapabilities"]["audio"] is True, caps["promptCapabilities"]
r = c.call("authenticate", {"methodId": "ada"})
print("authenticate:", r["result"], "| bad:", c.call("authenticate", {"methodId": "none"})["error"]["code"], c.call("authenticate", {"methodId": "login-codex"})["error"]["code"], c.call("authenticate", {})["error"]["code"])
for params, message in (
    ({}, "methodId is required"),
    ({"methodId": ""}, "methodId is required"),
    ({"methodId": None}, "methodId must be a string"),
    ({"methodId": "unknown"}, "unknown auth methodId"),
    ({"methodId": "login-grok"}, "terminal auth methods must be run in a terminal, not via authenticate"),
):
    error = c.call("authenticate", params)["error"]
    assert error == {"code": -32602, "message": message}, error
print("v1 distinguishes terminal authentication and malformed method IDs")
start = len(c.log)
r = c.call("session/new", {"cwd": cwd, "mcpServers": []})
sid = r["result"]["sessionId"]
print("config options:", [o["id"] for o in r["result"]["configOptions"]], "| mode:", r["result"]["modes"]["currentModeId"], [m["id"] for m in r["result"]["modes"]["availableModes"]])
c.pump_until(lambda m: m.get("method") == "session/update" and m["params"]["update"]["sessionUpdate"] == "available_commands_update")
print("commands update:", any(u["sessionUpdate"] == "available_commands_update" and any(x["name"] == "compact" for x in u["availableCommands"]) for s, u in c.log[start:]))

c.call("session/set_mode", {"sessionId": sid, "modeId": "ask"})  # writes ask
start = len(c.log)
r = c.call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "write a file"}]})
print("stopReason:", r["result"]["stopReason"])
ups = [u for s, u in c.log[start:] if s == sid]
kinds = [u["sessionUpdate"] for u in ups]
print("updates:", sorted(set(kinds)))
print("tool lifecycle:", [(u["sessionUpdate"], u.get("status")) for u in ups if u["sessionUpdate"].startswith("tool_call")])
at, pp = c.perms[-1]
announced = [u for s, u in c.log[:at] if u["sessionUpdate"] == "tool_call" and u["toolCallId"] == pp["toolCall"]["toolCallId"]]
print("permission names an announced call:", len(announced) == 1 and announced[0]["status"] == "pending", "| title:", announced[0]["title"] if announced else None)

# a sub-agent: the client did not advertise `subagents`, so only the parent shows
start = len(c.log)
r = c.call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "ask an explorer"}]})
print("subagent prompt:", r["result"]["stopReason"])
print("only the parent session:", {s for s, u in c.log[start:]} == {sid}, "| no subagent_update:", not any(u["sessionUpdate"] == "subagent_update" for s, u in c.log[start:]))
print("no session content:", not any(x.get("type") == "session" for s, u in c.log[start:] for x in (u.get("content") or []) if isinstance(x, dict)))

start = len(c.log)
r = c.call("session/load", {"sessionId": sid, "cwd": cwd, "mcpServers": []})
replayed = [u["sessionUpdate"] for s, u in c.log[start:] if s == sid]
print("load replayed:", replayed[:4], "| result:", sorted(r["result"]))
print("replay chunk content is a block:", all(isinstance(u["content"], dict) for s, u in c.log[start:] if u["sessionUpdate"].endswith("_chunk")))
assert {u["messageId"] for u in ups if u["sessionUpdate"] == "agent_message_chunk"} <= {
    u["messageId"] for s, u in c.log[start:] if s == sid and u["sessionUpdate"] == "agent_message_chunk"
}
r = c.call("session/load", {"sessionId": "s_nope", "cwd": cwd, "mcpServers": []})
print("load unknown:", r["error"]["code"])
short = sid[:-1]
error = c.call("session/load", {"sessionId": short})["error"]
assert error == {"code": -32002, "message": "unknown or inactive session", "data": {"sessionId": short}}, error
r = c.call("session/resume", {"sessionId": sid, "cwd": cwd})
print("resume:", sorted(r["result"]))

r = c.call("session/set_mode", {"sessionId": sid, "modeId": "read-only"})
c.pump_until(lambda m: m.get("method") == "session/update" and m["params"]["update"]["sessionUpdate"] == "config_option_update")
opts = [u for s, u in c.log if u["sessionUpdate"] == "config_option_update"][-1]["configOptions"]
print("set_mode:", r["result"], [o["currentValue"] for o in opts if o["id"] == "mode"])
r = c.call("session/set_mode", {"sessionId": sid, "modeId": "nope"})
print("set_mode bad:", r["error"]["code"])
r = c.call("session/set_config_option", {"sessionId": sid, "configId": "mode", "value": "ask"})
print("mode via config option:", [o["currentValue"] for o in r["result"]["configOptions"] if o["id"] == "mode"], [u["currentModeId"] for s, u in c.log if u["sessionUpdate"] == "current_mode_update"][-1:])
r = c.call("session/set_config_option", {"sessionId": sid, "configId": "model", "value": "openai/gpt-6.2-sol"})
print("set model:", next(o["currentValue"] for o in r["result"]["configOptions"] if o["id"] == "model"))
r = c.call("session/list", {})
print("list:", sid in [s["sessionId"] for s in r["result"]["sessions"]])

# cancel a slow turn: the prompt still answers, with cancelled
c.nid += 1; my = c.nid
c.send({"jsonrpc": "2.0", "id": my, "method": "session/prompt", "params": {"sessionId": sid, "prompt": [{"type": "text", "text": "slow"}]}})
time.sleep(0.5)
c.send({"jsonrpc": "2.0", "method": "session/cancel", "params": {"sessionId": sid}})
r = c.pump_until(lambda m: m.get("id") == my and "method" not in m)
print("cancelled:", r["result"]["stopReason"])
print("no state_update:", not any(u["sessionUpdate"] == "state_update" for s, u in c.log))
r = c.call("nope", {})
print("unknown method error:", r["error"]["code"])
print("exit:", c.close())

# a client that knows sub-agent sessions, notices and terminal auth
env = dict(os.environ, ADA_MOCK_SCRIPT=mock2)
c = Conn(env)
r = c.call("initialize", {"protocolVersion": 1, "clientCapabilities": {"subagents": {}, "session": {"notices": {}}, "auth": {"terminal": True}}})
print("terminal authMethods:", [(m["id"], m.get("type"), m.get("args"), "_meta" in m) for m in r["result"]["authMethods"]])
sid = c.call("session/new", {"cwd": cwd, "mcpServers": []})["result"]["sessionId"]
start = len(c.log)
r = c.call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "ask an explorer"}]})
child = None; order_ok = True
for s, u in c.log[start:]:
    if u["sessionUpdate"] == "subagent_update" and s == sid and child is None:
        child = u["sessionId"]
    elif s != sid and (child is None or s != child):
        order_ok = False
print("v1 subagents: announced first:", child is not None and order_ok, "| child updates:", sorted({u["sessionUpdate"] for s, u in c.log[start:] if s == child}))
print("v1 subagents: linked:", any(x.get("type") == "session" for s, u in c.log[start:] if s == sid for x in (u.get("content") or []) if isinstance(x, dict)))
print("exit:", c.close())

# ACP registry validator handshake (_meta["terminal-auth"]: true)
c = Conn(env)
r = c.call("initialize", {"protocolVersion": 1, "clientCapabilities": {"terminal": True, "fs": {"readTextFile": True, "writeTextFile": True}, "_meta": {"terminal_output": True, "terminal-auth": True}}, "clientInfo": {"name": "ACP Registry Validator", "version": "1.0.0"}})
meta_auth = [(m["id"], m.get("type"), m.get("_meta", {}).get("terminal-auth", {}).get("args")) for m in r["result"]["authMethods"]]
print("registry authMethods:", meta_auth)
methods = [m for m in r["result"]["authMethods"] if m.get("type") == "terminal"]
assert {m['id'] for m in methods} == {'login-codex', 'login-grok', 'login-magpie'}, methods
for method in methods:
    terminal = method["_meta"]["terminal-auth"]
    assert terminal["label"] == method["name"] and method["description"], method
    assert terminal["args"] == method["args"], method
    command = subprocess.check_output([terminal["command"], "--version"], cwd=cwd, env=env, text=True)
    assert command.startswith("ada "), command
print("registry terminal auth exposes runnable commands and labels")
print("exit:", c.close())

with tempfile.TemporaryDirectory(prefix="ada-registry-auth-") as directory:
    helper = os.path.join(directory, "subscription helper" + (".exe" if os.name == "nt" else ""))
    shutil.copy2(ada, helper)
    default_env = env.copy()
    default_env.pop("ADA_SANDBOX_HELPER", None)
    for binary, configured, label in (
        (helper, default_env, "the launched binary"),
        (ada, dict(default_env, ADA_SANDBOX_HELPER=helper), "the configured helper"),
    ):
        c = Conn(configured, binary)
        try:
            reply = c.call("initialize", {"protocolVersion": 1, "clientCapabilities": {"_meta": {"terminal-auth": True}}})
            commands = {method["id"]: method["_meta"]["terminal-auth"] for method in reply["result"]["authMethods"]
                        if method.get("type") == "terminal"}
            assert set(commands) == {"login-codex", "login-grok", "login-magpie"}, commands
            for provider in ("codex", "grok", "magpie"):
                terminal = commands["login-" + provider]
                assert os.path.samefile(terminal["command"], helper) and terminal["args"] == ["login", provider], terminal
            output = subprocess.check_output([terminal["command"], "--version"], cwd=cwd, env=configured, text=True)
            assert output.startswith("ada "), output
        finally:
            assert c.close() == 0
        print(f"registry terminal auth uses {label}")

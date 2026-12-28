"""Drives `ada rpc` with MCP servers from the client (ACP mcpServers): the
capability, a stdio and an HTTP server whose credentials stay out of the
updates and the model context, a stdio server running in the session's
cwd, servers kept to the session that was given them, a second session and
a resume, and the -32602 rejections. Then the same over ACP v1 (untyped
stdio servers, session/load)."""
import json
import os
import re
import socket
import subprocess
import sys
import time
from pathlib import Path

ada, cwd, root, record = sys.argv[1:5]
STDIO_TOKEN, HTTP_KEY = "tok-acp-stdio-0123456789", "k-acp-http-0123456789"

s = socket.socket(); s.bind(("127.0.0.1", 0)); port = s.getsockname()[1]; s.close()
http = subprocess.Popen([sys.executable, "-I", os.path.join(root, "tests/fixtures/mcp_http.py"), str(port), cwd + ".http.log", HTTP_KEY], stderr=subprocess.DEVNULL)
for _ in range(50):
    try:
        socket.create_connection(("127.0.0.1", port), 0.2).close(); break
    except OSError:
        time.sleep(0.1)

p = subprocess.Popen([ada, "rpc"], cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, bufsize=1)
nid = 0
raw = []      # every line ada wrote
updates = []  # (sessionId, update)

def send(obj):
    p.stdin.write(json.dumps(obj) + "\n"); p.stdin.flush()

def pump_until(pred):
    while True:
        line = p.stdout.readline()
        raw.append(line)
        msg = json.loads(line)
        if msg.get("method") == "session/update":
            updates.append((msg["params"]["sessionId"], msg["params"]["update"]))
        elif msg.get("method") == "session/request_permission":
            send({"jsonrpc": "2.0", "id": msg["id"], "result": {"outcome": {"outcome": "selected", "optionId": "allow"}}})
        if pred(msg):
            return msg

def request(method, params):
    global nid
    nid += 1
    send({"jsonrpc": "2.0", "id": nid, "method": method, "params": params})
    return nid

def response(id):
    return pump_until(lambda m: m.get("id") == id and "method" not in m)

def call(method, params):
    return response(request(method, params))

def idle(sid):
    return lambda m: m.get("method") == "session/update" and m["params"]["sessionId"] == sid \
        and m["params"]["update"].get("sessionUpdate") == "state_update" and m["params"]["update"]["state"] == "idle"

def prompt_commands(sid):
    wanted = {"name": "mcp__web-tools__review", "description": "Review a file", "input": {"hint": "<file> [focus]"}}
    def received(msg):
        params = msg.get("params", {})
        update = params.get("update", {})
        return params.get("sessionId") == sid and wanted in update.get("availableCommands", [])
    return pump_until(received)["params"]["update"]["availableCommands"]

# the marker finds this server's process (the fixture ignores the argument)
marker = f"acp-e2e-{os.getpid()}"
echo = {"type": "stdio", "name": "echo", "command": sys.executable, "args": ["-I", os.path.join(root, "tests/fixtures/mcp_echo.py"), marker],
        "env": [{"name": "ECHO_API_TOKEN", "value": STDIO_TOKEN}]}
web = {"type": "http", "name": "web tools", "url": f"http://127.0.0.1:{port}/mcp", "headers": [{"name": "X-Api-Key", "value": HTTP_KEY}]}

r = call("initialize", {"protocolVersion": 2, "info": {"name": "t", "version": "0"}, "capabilities": {}})
print("mcp capability:", r["result"]["capabilities"]["session"].get("mcp"))
def running():
    return subprocess.run(["pgrep", "-f", marker], capture_output=True, check=False).returncode == 0

def stopped():
    for _ in range(50):
        if not running(): return True
        time.sleep(0.1)
    return False

def outputs_of(sid):
    return [c["content"]["text"] for s, u in updates if s == sid and u["sessionUpdate"] == "tool_call_update"
            for c in u.get("content") or [] if c.get("type") == "content" and c["content"].get("type") == "text"]

# the session runs in a project directory of its own, not ada's
proj = os.path.join(cwd, "proj"); os.makedirs(proj, exist_ok=True)
r = call("session/new", {"cwd": proj, "mcpServers": [echo, web]})
sid = r["result"]["sessionId"]
v2_commands = prompt_commands(sid)
assert [c["description"] for c in v2_commands if c["name"] == "mcp__echo__greet"] == [
    "Local greeting command", "Greet someone"]
print("v2 MCP prompt commands:", all(any(c["name"] == name for c in v2_commands) for name in ("compact", "mcp__echo__greet")))
call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "use the tools"}]})
pump_until(idle(sid))
outputs = outputs_of(sid)
print("outputs:", outputs)
wheres = [m.group(1) for o in outputs for m in [re.search(r"cwd is (\S+)", o)] if m]
# by suffix: a redacted value may appear in an absolute path
print("stdio runs in the session cwd:", [w.endswith(os.sep + "proj") for w in wheres] == [True], wheres)

# a session that was not given the servers cannot use them
r = call("session/new", {"cwd": cwd})
other = r["result"]["sessionId"]
call("session/prompt", {"sessionId": other, "prompt": [{"type": "text", "text": "try the tool"}]})
pump_until(idle(other))
print("other session sees echo:", not any("unknown tool" in o for o in outputs_of(other)), outputs_of(other)[:1])
print("other session sees another project's mcp.json:", not any('unknown tool "mcp__local__where"' in o for o in outputs_of(other)))
print("MCP prompt commands are session scoped:", not any(
    cmd["name"].startswith("mcp__") for session, update in updates if session == other
    for cmd in update.get("availableCommands", [])
))

# a session in another project uses that project's .ada/mcp.json, run there
elsewhere = os.path.join(cwd, "other"); os.makedirs(os.path.join(elsewhere, ".ada"), exist_ok=True)
with open(os.path.join(elsewhere, ".ada", "mcp.json"), "w") as f:
    json.dump({"servers": {"local": {"command": sys.executable, "args": ["-I", os.path.join(root, "tests/fixtures/mcp_echo.py")]}}}, f)
with open(os.path.join(elsewhere, "here.txt"), "w") as f:
    f.write("inside the other project\n")
r = call("session/new", {"cwd": elsewhere})
there = r["result"]["sessionId"]
call("session/prompt", {"sessionId": there, "prompt": [{"type": "text", "text": "where are you"}]})
pump_until(idle(there))
wheres = [m.group(1) for o in outputs_of(there) for m in [re.search(r"cwd is (\S+)", o)] if m]
print("project mcp.json:", [w.endswith(os.sep + "other") for w in wheres] == [True], outputs_of(there)[:1])
print("tools run in the session cwd:", any("inside the other project" in o for o in outputs_of(there)))
print("echo running:", running())
print("stdio env redacted:", any("token is [REDACTED:" in o for o in outputs))
print("http header redacted:", any("key=[REDACTED:" in o for o in outputs))
seen = "".join(raw) + Path(record).read_text()
print("secrets leaked:", STDIO_TOKEN in seen or HTTP_KEY in seen)

r2 = call("session/new", {"cwd": cwd, "mcpServers": [echo, web]})
r3 = call("session/resume", {"sessionId": sid, "cwd": cwd, "mcpServers": [web]})
print("second session:", "result" in r2, "| resume:", "result" in r3)
# the resume dropped echo from the first session; closing the second (whose
# echo started to list prompts) leaves no session using one
call("session/close", {"sessionId": r2["result"]["sessionId"]})
print("unused server stopped:", stopped())

bad = [
    [{"type": "stdio", "name": "rel", "command": "python3"}],
    [{"type": "sse", "name": "old", "url": "https://x.test/sse"}],
    [{"name": "untyped", "command": sys.executable}],
    [dict(echo, name="twin"), dict(echo, name="twin")],
    [dict(echo, env=[{"name": "A"}])],
]
print("rejected:", [call("session/new", {"cwd": cwd, "mcpServers": b}).get("error", {}).get("code") for b in bad])
p.stdin.close(); p.wait(timeout=10)

# ACP v1: stdio servers have no type; the prompt answers when the turn ends
p = subprocess.Popen([ada, "rpc"], cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, bufsize=1)
raw, updates = [], []
r = call("initialize", {"protocolVersion": 1, "clientCapabilities": {}})
print("v1 mcp capability:", r["result"]["agentCapabilities"]["mcpCapabilities"])
v1echo = {k: v for k, v in echo.items() if k != "type"}
r = call("session/new", {"cwd": proj, "mcpServers": [v1echo, web]})
sid = r["result"]["sessionId"]
v1_commands = prompt_commands(sid)
assert [c["description"] for c in v1_commands if c["name"] == "mcp__echo__greet"] == [
    "Local greeting command", "Greet someone"]
print("v1 MCP prompt commands:", any(c["name"] == "compact" for c in v1_commands))
missing = call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "/mcp__web-tools__review"}]})
print("missing required prompt argument:", missing.get("error", {}).get("message"))
r = call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "use the tools"}]})
outputs = outputs_of(sid)
print("v1 tools:", r["result"]["stopReason"], any("token is [REDACTED:" in o for o in outputs), any("key=[REDACTED:" in o for o in outputs))
r = call("session/load", {"sessionId": sid, "cwd": proj, "mcpServers": [v1echo]})
print("v1 echo running:", running())
r = call("session/close", {"sessionId": sid})
print("v1 close stops it:", "result" in r and stopped())
print("v1 load reuses:", "result" in r, "| v1 sse rejected:", call("session/new", {"cwd": cwd, "mcpServers": [{"type": "sse", "name": "s", "url": "https://x.test/sse", "headers": []}]}).get("error", {}).get("code"))
print("v1 secrets leaked:", STDIO_TOKEN in "".join(raw) or HTTP_KEY in "".join(raw))
p.stdin.close(); p.wait(timeout=10)


def verify_http_reuse(version):
    global p, raw, updates
    launch_dir = Path(cwd).resolve()
    first_dir = launch_dir / f"http-{version}-first"
    second_dir = launch_dir / f"http-{version}-second"
    first_dir.mkdir()
    second_dir.mkdir()
    log = Path(cwd + ".http.log")
    offset = len(log.read_text().splitlines())
    mock = launch_dir / f"http-reuse-{version}.jsonl"
    mock.write_text("".join(
        json.dumps({"tool": "mcp__shared__echo", "input": {"msg": text}}) + '\n{"text":"Finished."}\n'
        for text in ("first", "second", "remaining", "reopened", "different")
    ))
    env = dict(os.environ, ADA_DB=str(mock.with_suffix(".db")), ADA_MOCK_SCRIPT=str(mock), ADA_MOCK_RECORD="")
    p = subprocess.Popen([ada, "rpc"], cwd=cwd, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, bufsize=1)
    raw, updates = [], []
    definition = {"type": "http", "name": "shared", "url": f"http://127.0.0.1:{port}/sse"}
    tags = ["fixture-first-tag", "fixture-second-tag", "fixture-third-tag"]
    headers = [{"name": name, "value": tag}
               for name, tag in zip(("X-Fixture-Tag", "x-fixture-tag", "X-Fixture-Tag"), tags)]

    def open_at(path, http_headers=headers):
        server = dict(definition, headers=http_headers)
        return call("session/new", {"cwd": str(path), "mcpServers": [server]})["result"]["sessionId"]

    def prompt(sid, text):
        response = call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": text}]})
        assert "result" in response, response
        if version == 2:
            pump_until(idle(sid))
        assert any("echo: " + text in output for output in outputs_of(sid)), outputs_of(sid)

    def entries(prefix):
        return [line.removeprefix(prefix) for line in log.read_text().splitlines()[offset:] if line.startswith(prefix)]

    try:
        assert "result" in call("initialize", {"protocolVersion": version})
        first = open_at(first_dir)
        prompt(first, "first")
        second = open_at(second_dir)
        prompt(second, "second")
        assert len(entries("initialize /sse")) == 1
        assert call("session/close", {"sessionId": first})["result"] == {}
        prompt(second, "remaining")
        assert len(entries("initialize /sse")) == 1 and not entries("DELETE /sse")

        assert call("session/close", {"sessionId": second})["result"] == {}
        deadline = time.monotonic() + 5
        while not entries("DELETE /sse known") and time.monotonic() < deadline:
            time.sleep(0.025)
        assert entries("DELETE /sse") == [" known"]
        prompt(open_at(second_dir), "reopened")
        assert len(entries("initialize /sse")) == 2
        assert entries("roots ") == [launch_dir.as_uri()] * 4, entries("roots ")
        print(f"ACP v{version} shares HTTP MCP connections until the last session closes")
        prompt(open_at(second_dir, headers[1:]), "different")
        assert len(entries("initialize /sse")) == 3
        assert [json.loads(line) for line in entries("fixture tags ")] == [tags] * 4 + [tags[1:]]
        assert all(tag not in "".join(raw) for tag in tags)
        print(f"ACP v{version} preserves ordered HTTP MCP headers and isolates different definitions")
    finally:
        p.stdin.close()
        p.wait(timeout=10)


try:
    for version in (1, 2):
        verify_http_reuse(version)
finally:
    http.terminate()
    http.wait(timeout=5)


def verify_stdio_env_reuse(version):
    global p, raw, updates
    workspace = Path(cwd).resolve() / f"stdio-env-{version}"
    workspace.mkdir()
    starts = workspace / "starts.jsonl"
    mock = workspace / "mock.jsonl"
    mock.write_text('{"tool":"mcp__ordered__whoami","input":{}}\n{"text":"Finished."}\n')
    env = dict(os.environ, ADA_DB=str(workspace / "sessions.db"), ADA_MOCK_SCRIPT=str(mock), ADA_MOCK_RECORD="")
    p = subprocess.Popen([ada, "rpc"], cwd=workspace, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, bufsize=1)
    raw, updates = [], []
    definition = {"name": "ordered", "command": sys.executable,
                  "args": ["-I", os.path.join(root, "tests/fixtures/mcp_echo.py"), f"--start-log={starts}"]}
    if version == 2:
        definition["type"] = "stdio"
    older = "fixture-token"
    current = "fixture-token-effective"
    alpha = {"name": "ECHO_API_TOKEN", "value": current}
    beta = {"name": "FIXTURE_BETA", "value": "fixture-beta"}

    def register(entries, count, sid=None):
        params = {"cwd": str(workspace), "mcpServers": [dict(definition, env=entries)]}
        if sid is None:
            sid = call("session/new", params)["result"]["sessionId"]
        else:
            assert "result" in call("session/resume", dict(params, sessionId=sid))

        def announced(msg):
            params = msg.get("params", {})
            commands = params.get("update", {}).get("availableCommands", [])
            return params.get("sessionId") == sid and any(c["name"] == "mcp__ordered__greet" for c in commands)

        pump_until(announced)
        children = [json.loads(line) for line in starts.read_text().splitlines()]
        assert len(children) == count, (version, children, count)
        assert all(values == [current, "fixture-beta"] for _, *values in children), children
        return sid

    try:
        assert "result" in call("initialize", {"protocolVersion": version})
        register([alpha, beta], 1)
        register([alpha, beta], 1)
        reordered = register([beta, alpha], 2)
        repeated = [dict(alpha, value=older), alpha, beta]
        sid = register(repeated, 3)
        register(repeated, 3)
        register([alpha, beta], 3, sid=reordered)
        reply = call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "Check the fixture."}]})
        assert "result" in reply, reply
        if version == 2:
            pump_until(idle(sid))
        assert any("token is [REDACTED:ECHO_API_TOKEN]" in text.splitlines() for text in outputs_of(sid)), outputs_of(sid)
        assert older not in "".join(raw)
        print(f"ACP v{version} preserves ordered stdio MCP environment entries")

        assert call("session/close", {"sessionId": sid})["result"] == {}
        # Start the alphabetically earlier server first and let its listing finish last.
        fixture = os.path.join(root, "tests/fixtures/mcp_echo.py")
        servers = [dict(definition, name=name, args=["-I", fixture, f"--list-delay={delay}"])
                   for name, delay in (("alpha", 0.5), ("zulu", 0))]
        reopen = "session/load" if version == 1 else "session/resume"
        assert "result" in call(reopen, {"sessionId": sid, "mcpServers": servers})

        def listed(msg):
            params = msg.get("params", {})
            commands = params.get("update", {}).get("availableCommands", [])
            return params.get("sessionId") == sid and any(c["name"] == "mcp__zulu__greet" for c in commands)

        commands = pump_until(listed)["params"]["update"]["availableCommands"]
        expected = ["mcp__zulu__greet", "mcp__alpha__greet"]
        names = [cmd["name"] for cmd in commands if cmd["name"] in expected]
        assert names == expected, (version, names)
        print(f"ACP v{version} lists resumed MCP prompts in response order")
    finally:
        p.stdin.close()
        p.wait(timeout=10)


for version in (1, 2):
    verify_stdio_env_reuse(version)


def verify_mcp_workspaces(version):
    global p, raw, updates
    launch = os.path.realpath(cwd)
    saved = os.path.realpath(os.path.join(cwd, "saved-workspace"))
    editor = os.path.realpath(os.path.join(cwd, "editor-workspace"))
    conflict = os.path.realpath(os.path.join(cwd, "workspace-with-echo"))
    local_config = {"servers": {"echo": {"command": echo["command"], "args": echo["args"]}}}
    for directory in (saved, editor, conflict):
        os.makedirs(directory, exist_ok=True)
        with open(os.path.join(directory, "fixture.txt"), "w") as f:
            f.write("File belongs to " + os.path.basename(directory))
    os.makedirs(os.path.join(conflict, ".ada"), exist_ok=True)
    with open(os.path.join(conflict, ".ada/mcp.json"), "w") as f:
        json.dump(local_config, f)
    mock = os.path.join(cwd, "workspace-tools.jsonl")
    tool_calls = {"tools": [{"name": "mcp__echo__where", "input": {}},
                            {"name": "read", "input": {"path": "fixture.txt"}}]}
    with open(mock, "w") as f:
        f.write((json.dumps(tool_calls) + '\n{"text":"Workspace checked."}\n') * 11)
    env = dict(os.environ, ADA_DB=os.path.join(cwd, f"workspace-{version}.db"), ADA_MOCK_SCRIPT=mock, ADA_MOCK_RECORD="")
    p = subprocess.Popen([ada, "rpc"], cwd=cwd, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, bufsize=1)
    raw, updates = [], []
    definition = echo if version == 2 else v1echo
    method = "session/resume" if version == 2 else "session/load"

    def check_tools(sid, file_directory, server_directory):
        after = len(outputs_of(sid))
        reply = call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "Check the two working directories."}]})
        assert "result" in reply, reply
        if version == 2:
            pump_until(idle(sid))
        outputs = outputs_of(sid)[after:]
        assert any("File belongs to " + os.path.basename(file_directory) in out for out in outputs), outputs
        where = [out for out in outputs if "cwd is " in out]
        if server_directory is None:
            assert not where, outputs
        else:
            assert len(where) == 1 and "cwd is " + server_directory in where[0], outputs

    try:
        assert "result" in call("initialize", {"protocolVersion": version})
        assert call("session/new", {"cwd": "editor-workspace"})["error"]["code"] == -32602
        sid = call("session/new", {"cwd": saved, "mcpServers": [definition]})["result"]["sessionId"]
        check_tools(sid, saved, saved)
        assert "result" in call(method, {"sessionId": sid, "cwd": editor, "mcpServers": [definition]})
        check_tools(sid, saved, editor)
        assert "result" in call(method, {"sessionId": sid, "cwd": saved, "mcpServers": None})
        check_tools(sid, saved, editor)

        rejected = call(method, {"sessionId": sid, "cwd": conflict, "mcpServers": [definition]})
        assert rejected["error"]["code"] == -32602, rejected
        check_tools(sid, saved, editor)
        assert "result" in call(method, {"sessionId": sid, "mcpServers": [definition]})
        check_tools(sid, saved, saved)
        assert "result" in call(method, {"sessionId": sid, "cwd": "", "mcpServers": [definition]})
        check_tools(sid, saved, launch)
        assert "result" in call(method, {"sessionId": sid, "mcpServers": []})
        check_tools(sid, saved, None)

        cid = call("session/new", {"cwd": conflict})["result"]["sessionId"]
        assert "result" in call(method, {"sessionId": cid, "cwd": editor, "mcpServers": [definition]})
        check_tools(cid, conflict, conflict)
        print(f"ACP v{version} resume applies the stdio cwd and preserves MCP registrations on null")

        physical = Path(launch) / f"physical-{version}"
        (physical / "child").mkdir(parents=True)
        link = Path(launch) / f"pivot-{version}"
        link.symlink_to(physical / "child", target_is_directory=True)
        (Path(launch) / "fixture.txt").write_text("File belongs to " + os.path.basename(launch))
        starts = physical / "starts.jsonl"
        server = dict(definition, args=definition["args"] + [f"--start-log={starts}"])
        absolute = str(link / "..")
        opened = call("session/new", {"cwd": absolute, "mcpServers": [server]})["result"]["sessionId"]
        check_tools(opened, launch, str(physical))
        assert "result" in call(method, {"sessionId": sid, "cwd": absolute, "mcpServers": [server]})
        check_tools(sid, saved, str(physical))
        assert len(starts.read_text().splitlines()) == 1

        relative = str(Path(link.name) / "..")
        assert "result" in call(method, {"sessionId": sid, "cwd": relative, "mcpServers": [server]})
        check_tools(sid, saved, str(physical))
        assert len(starts.read_text().splitlines()) == 2
        print(f"ACP v{version} preserves the stdio MCP path spelling and shares only identical registrations")
    finally:
        p.stdin.close()
        p.wait(timeout=10)


for version in (1, 2):
    verify_mcp_workspaces(version)


def verify_live_replacement(version):
    global p, raw, updates
    workspace = Path(cwd).resolve() / f"live-{version}"
    old, new = workspace / "old", workspace / "new"
    for directory in (old, new):
        directory.mkdir(parents=True)
    (new / "release").touch()
    mock = workspace / "mock.jsonl"
    mock.write_text(('{"tool":"mcp__echo__where","input":{}}\n{"text":"Checked."}\n') * 2)
    recording = workspace / "model.log"
    config = workspace / "config" / "ada"
    config.mkdir(parents=True)
    (config / "config.json").write_text('{"titles":false,"permission_mode":"yolo"}')
    env = dict(os.environ, XDG_CONFIG_HOME=str(config.parent), ADA_DB=str(workspace / "sessions.db"),
               ADA_MOCK_SCRIPT=str(mock), ADA_MOCK_RECORD=str(recording))
    p = subprocess.Popen([ada, "rpc"], cwd=workspace, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    raw, updates = [], []
    definition = echo if version == 2 else v1echo
    tokens = ["previous-live-fixture-secret", "replacement-live-fixture-secret"]

    def server(token):
        return dict(definition, args=echo["args"] + ["--hold"],
                    env=[{"name": "ECHO_API_TOKEN", "value": token}])

    def await_condition(predicate):
        deadline = time.monotonic() + 4
        while time.monotonic() < deadline:
            if predicate():
                return True
            time.sleep(0.02)
        return False

    def finish(sid, id):
        result = response(id)["result"]
        if version == 2:
            pump_until(idle(sid))
        else:
            assert result["stopReason"] == "end_turn", result

    try:
        assert "result" in call("initialize", {"protocolVersion": version})
        sid = call("session/new", {"cwd": str(old), "mcpServers": [server(tokens[0])]})["result"]["sessionId"]
        prompt = {"sessionId": sid, "prompt": [{"type": "text", "text": "Check the MCP working directory."}]}
        first = request("session/prompt", prompt)
        if version == 2:
            assert "result" in response(first)
        entered = old / "entered"
        assert await_condition(lambda: entered.exists() and entered.stat().st_size > 0), "MCP call did not start"
        pid = int(entered.read_text())
        method = "session/resume" if version == 2 else "session/load"
        replacement = call(method, {"sessionId": sid, "cwd": str(new), "mcpServers": [server(tokens[1])]})
        assert "result" in replacement, replacement
        assert not any("cwd is " in output for output in outputs_of(sid))
        (old / "release").touch()
        if version == 2:
            pump_until(idle(sid))
        else:
            finish(sid, first)
        finish(sid, request("session/prompt", prompt))

        expected = [f"cwd is {directory} token is [REDACTED:ECHO_API_TOKEN]" for directory in (old, new)]
        assert all(any(text in out for out in outputs_of(sid)) for text in expected), outputs_of(sid)
        assert all(token not in "".join(raw) + recording.read_text() for token in tokens)

        def exited():
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                return True
            return False

        assert await_condition(exited), "unused MCP process did not stop"
        print(f"ACP v{version} replaces MCP registrations during an active call and redacts both results")
    finally:
        (old / "release").touch()
        p.stdin.close()
        p.wait(timeout=10)


for version in (1, 2):
    verify_live_replacement(version)

workspace = Path(cwd).resolve() / "bad-project-config"
config = workspace / "config" / "ada"
broken = workspace / "project"
config.mkdir(parents=True)
(broken / ".ada").mkdir(parents=True)
(broken / ".ada" / "mcp.json").write_text("{ malformed")
(config / "config.json").write_text('{"titles":false,"permission_mode":"yolo"}')
(config / "mcp.json").write_text(json.dumps({"mcpServers": {"shared": {
    "command": sys.executable, "args": ["-I", os.path.join(root, "tests/fixtures/mcp_echo.py")],
}}}))
mock = workspace / "mock.jsonl"
mock.write_text(
    '{"tools":[{"name":"mcp__shared__echo","input":{"msg":"shared config works"}},{"name":"mcp__shared__where","input":{}}]}\n{"text":"Done."}\n'
    '{"tools":[{"name":"mcp__shared__echo","input":{"msg":"kept at startup"}},{"name":"mcp__fixed__echo","input":{"msg":"should be unknown"}}]}\n{"text":"Done."}\n'
    '{"tool":"mcp__late__where","input":{}}\n{"text":"Done."}\n'
)
env = dict(os.environ, XDG_CONFIG_HOME=str(config.parent), ADA_DB=str(workspace / "sessions.db"),
           ADA_MOCK_SCRIPT=str(mock), ADA_MOCK_RECORD="")
p = subprocess.Popen([ada, "rpc"], cwd=workspace, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
raw, updates = [], []
try:
    assert "result" in call("initialize", {"protocolVersion": 1, "clientCapabilities": {"session": {"notices": {}}}})
    sid = call("session/new", {"cwd": str(broken)})["result"]["sessionId"]
    result = call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": "Use the shared server."}]})
    assert result["result"]["stopReason"] == "end_turn", result
    assert any("echo: shared config works" in output for output in outputs_of(sid)), outputs_of(sid)
    assert any(f"cwd is {workspace}" in output for output in outputs_of(sid)), outputs_of(sid)
    assert any("MCP servers of" in u.get("title", "") and "invalid JSON" in u["title"] for s, u in updates if s == sid), updates
    print("ACP kept user MCP servers and reported the broken project file")

    server = {"command": sys.executable, "args": ["-I", os.path.join(root, "tests/fixtures/mcp_echo.py")]}
    (config / "mcp.json").write_text("{ malformed after startup")
    (broken / ".ada" / "mcp.json").write_text(json.dumps({"servers": {"fixed": server}}))
    same = call("session/new", {"cwd": str(broken)})["result"]["sessionId"]
    call("session/prompt", {"sessionId": same, "prompt": [{"type": "text", "text": "Reuse the MCP definitions."}]})
    messages = outputs_of(same)
    assert any("echo: kept at startup" in output for output in messages), messages
    assert any('unknown tool "mcp__fixed__echo"' in output for output in messages), messages

    late = workspace / "late"
    (late / ".ada").mkdir(parents=True)
    (late / ".ada" / "mcp.json").write_text(json.dumps({"servers": {"late": server}}))
    new = call("session/new", {"cwd": str(late)})["result"]["sessionId"]
    call("session/prompt", {"sessionId": new, "prompt": [{"type": "text", "text": "Use the new project server."}]})
    assert any(f"cwd is {late}" in output for output in outputs_of(new)), outputs_of(new)
    print("ACP retained loaded MCP definitions and read the new project on first use")
finally:
    p.stdin.close()
    p.wait(timeout=10)

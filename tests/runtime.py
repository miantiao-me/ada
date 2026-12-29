"""Exercise the HTTP bridge, provider scripts, durable input and branches offline."""

import http.client
import json
import os
import socket
import sqlite3
import subprocess
import sys
import threading
from datetime import datetime, timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit


def exercise(root, binary):
    config = root / "ada"
    config.mkdir()
    mock = root / "steps"
    record = root / "requests"
    env = {
        "PATH": os.environ["PATH"],
        "HOME": str(root),
        "USERPROFILE": str(root),
        "XDG_CACHE_HOME": str(root),
        "XDG_CONFIG_HOME": str(root),
        "XDG_DATA_HOME": str(root),
        "ADA_DB": str(root / "db"),
        "ADA_KEYCHAIN_FILE": str(root / "keys"),
        "ADA_OFFLINE": "1",
        "ADA_MOCK_SCRIPT": str(mock),
        "ADA_MOCK_RECORD": str(record),
        "ADA_NO_UPDATE": "1",
    }
    (config / "config.json").write_text('{"titles":false}')

    def model(*steps):
        mock.write_text("".join(json.dumps(s) + "\n" for s in steps))
        record.write_text("")

    def run(*args, data="", ok=True, stderr=False, cwd=root):
        p = subprocess.run(
            [binary, *args],
            input=data,
            check=False,
            capture_output=True,
            text=True,
            cwd=cwd,
            env=env,
            timeout=15,
        )
        assert (p.returncode == 0) == ok, (
            args,
            p.returncode,
            p.stdout[:450],
            p.stderr[:450],
        )
        return (p.stderr if stderr else p.stdout).strip()

    def turn(*args, ok=True):
        return json.loads(run(*args, "--output-format", "json", ok=ok))

    workspace = root / "workspace"
    other = root / "other"
    workspace.mkdir()
    other.mkdir()
    env["ADA_DB"] = str(root / "cli.db")
    del env["ADA_MOCK_SCRIPT"]
    assert "DEEPSEEK_API_KEY" in run("doctor", "models", ok=False)
    assert "invalid MCP" not in run("doctor")
    error = json.loads(run("--json", data="ask\n", ok=False))
    assert error["is_error"] and error["session_id"] == "" and "DEEPSEEK_API_KEY" in error["error"], error
    assert run("-p", "ask", stderr=True, ok=False).count("DEEPSEEK_API_KEY") == 1
    defaults = config / "config.json"
    defaults.write_text('{"titles":false,"model_routes":{"fallback":["openai/gpt-6.2-sol"],"vision":"openai/gpt-6.2-sol"}}')
    assert turn("-p", "plain text", ok=False)["session_id"] == ""
    assert "no session" in run("-c", "-p", "nothing", ok=False, stderr=True)
    defaults.write_text('{"titles":false}')
    run("secret", "set", "deepseek", data="fixture-key\n")
    keys = root / "keys"
    before = keys.read_bytes()
    for output in (run("logout"), run("-i", data="/logout \n/exit\n", stderr=True)):
        assert "deepseek" in output and "fixture-key" not in output, output
    assert keys.read_bytes() == before
    run("-i", data="/logout deepseek\n/exit\n")
    assert "fixture-key" not in keys.read_text()
    env["ADA_MOCK_SCRIPT"] = str(mock)
    model({"text": "answer"})
    run("-p", "missing", "--file", "missing.txt", ok=False, cwd=workspace)
    assert "no session" in run("-c", "-p", "nothing", ok=False, stderr=True, cwd=workspace)
    assert not record.read_text()
    first = json.loads(run("--json", data="line one\nline two\n", cwd=workspace))["session_id"]
    assert len(record.read_text().splitlines()) == 1 and "line one\\nline two" in record.read_text()
    model({"text": "reviewed"})
    second = json.loads(run("--json", "Review", data="a\nb\n", cwd=workspace))["session_id"]
    assert len(record.read_text().splitlines()) == 1 and "Review\\n\\na\\nb" in record.read_text()
    if os.name != "nt":
        # Node's child_process can supply a socket as stdin.
        for args in ([], ["Review"]):
            reader, writer = socket.socketpair()
            with reader, writer:
                writer.sendall(b"diff A\ndiff B\n")
                writer.shutdown(socket.SHUT_WR)
                subprocess.run([binary, "--json", *args], stdin=reader, cwd=other, env=env,
                               capture_output=True, check=True, timeout=10)
            assert "diff A\\ndiff B" in record.read_text().splitlines()[-1]
    run("-s", first, "-p", "resume", cwd=other)
    foreign = json.loads(run("-p", "other", "--json", cwd=other))["session_id"]
    assert [s["id"] for s in json.loads(run("sessions", "--json", cwd=workspace))] == [first, second]
    assert json.loads(run("log", "--json", cwd=workspace))["session_id"] == first
    assert json.loads(run("log", "--all", "--json", cwd=workspace))["session_id"] == foreign
    assert json.loads(run("-c", "-p", "repeat", "--json", cwd=workspace))["session_id"] == first
    run("-i", "--profile", "research", cwd=workspace, data="/effort low\n/fast on\ninspect\n")
    assert "read-only" in run("-i", "-c", cwd=workspace, data="/mode auto\n", stderr=True, ok=False)
    status = run("-i", "-c", cwd=workspace, data="/status\n", stderr=True)
    for value in ("read-only", "profile   research", "mode      read-only", "effort    low", "fast      on", "tools    "):
        assert value in status, status
    sid = json.loads(run("log", "--json", cwd=workspace))["session_id"]
    calls = [
        ("initialize", {"protocolVersion": 2, "capabilities": {}}),
        ("session/resume", {"sessionId": sid, "cwd": str(workspace)}),
        ("session/set_config_option", {"sessionId": sid, "configId": "mode", "value": "auto"}),
    ]
    requests = "".join(
        json.dumps({"jsonrpc": "2.0", "id": i, "method": method, "params": params}) + "\n"
        for i, (method, params) in enumerate(calls, 1)
    )
    frames = map(json.loads, run("acp", cwd=workspace, data=requests).splitlines())
    replies = {frame["id"]: frame for frame in frames if "id" in frame}
    options = {o["configId"]: o["currentValue"] for o in replies[2]["result"]["configOptions"]}
    assert options["mode"] == "read-only" and options["effort"] == "low", options
    assert replies[3]["error"]["code"] == -32602, replies[3]
    status = run("-i", "--read-only", data="/status\n/mode auto\n", stderr=True, ok=False)
    assert "mode      read-only" in status, status
    model({"tool": "write", "input": {"path": "changed", "content": "bad"}}, {"text": "done"})
    run("-c", "-p", "continue", cwd=workspace)
    assert not (workspace / "changed").exists()
    model({"text": "start"})
    coding = json.loads(run("--profile", "coding", "--json", "start", cwd=workspace))["session_id"]
    tiny = json.loads(run("--profile", "tiny", "--json", "start", cwd=workspace))["session_id"]
    (workspace / ".ada/agents").mkdir(parents=True)
    (workspace / ".ada/agents/tiny.md").write_text("---\ndescription: changed\n---\nDo work.")
    model({"tool": "write", "input": {"path": "changed", "content": "bad"}}, {"text": "done"})
    for _ in range(2):
        run("-s", tiny, "-p", "continue", cwd=workspace)
        assert not (workspace / "changed").exists()
    defaults.write_text('{"titles":false,"task":{"profile":"research"}}')
    run("-s", coding, "-p", "continue", cwd=workspace)
    assert not (workspace / "changed").exists()

    (workspace / ".ada/config.json").write_text('{"permission_mode":"auto","permissions":{"allow":["write"]}}')
    (config / "config.json").write_text('{"titles":false,"permission_mode":"ask"}')
    run("-p", "write", cwd=workspace)
    assert not (workspace / "changed").exists()
    defaults.write_text('{"titles":false,"model_routes":{"main":"deepseek/deepseek-flash"}}')
    status = run("-i", data="/model openai/gpt-6.2-sol --global\n/effort low\n/new\n/status\n", stderr=True)
    assert "model     openai/gpt-6.2-sol" in status and "effort    high" in status, status
    assert json.loads(defaults.read_text())["model_routes"]["main"] == "openai/gpt-6.2-sol"
    assert "model     openai/gpt-6.2-sol" in run("-i", data="/status\n", stderr=True)
    projects = config / "projects.json"
    projects.write_text(json.dumps({str(workspace): {"model_routes": {"fallback": ["openai/gpt-6.2-sol"]}}}))
    run("-i", cwd=workspace, data="/model deepseek/deepseek-flash --project\n")
    assert "model     deepseek/deepseek-flash" in run("-i", cwd=workspace, data="/status\n", stderr=True)
    assert "model     openai/gpt-6.2-sol" in run("-i", cwd=other, data="/status\n", stderr=True)
    assert json.loads(projects.read_text())[str(workspace)]["model_routes"]["fallback"] == ["openai/gpt-6.2-sol"]
    status = run("-i", cwd=workspace, data="/mode ask --project\n/mode auto --global\n/new\n/status\n", stderr=True)
    assert "mode      ask" in status, status
    assert "mode      ask" in run("-i", cwd=workspace, data="/status\n", stderr=True)
    defaults.write_text('{"titles":false}')
    old_path = root / "legacy.db"
    with sqlite3.connect(old_path) as old:
        old.execute("CREATE TABLE sessions (id TEXT PRIMARY KEY, head TEXT NOT NULL DEFAULT '', parent_session TEXT)")
    old.close()
    del env["ADA_DB"]
    assert "incompatible session database" in run("--db", old_path, "sessions", ok=False, stderr=True)
    model({"text": "hello"})
    assert "hello" in run("-i", data="/help\n你好啊\n/exit\n")
    assert (root / "ada" / "ada.db").is_file()
    original = turn("-c", "-p", "continue")["session_id"]
    turn("-p", "another")
    branch = run("clone", original)
    assert turn("-c", "-p", "latest")["session_id"] == branch
    assert "你好啊" in run("export", original)
    env["ADA_DB"] = str(root / "db")

    model(
        {
            "tool": "ask_user",
            "input": {
                "questions": [
                    {"question": "Pick", "options": ["a", "b"], "multiple": True}
                ]
            },
        }
    )
    saved = turn("-p", "choose")
    assert "Pick" in str(saved) and "waiting" in str(saved), saved
    sid = saved["session_id"]
    pending = json.loads(run("waits", "--json"))
    assert pending[0]["sessionId"] == sid and pending[0]["questions"][0]["multiple"]
    model({"text": "received"})
    turn("-s", sid, "--recover", ok=False)
    assert turn("-s", sid, "-p", "Both")["result"] == "received"
    assert "Both" in record.read_text()
    assert json.loads(run("waits", "--json")) == []
    fork = run("fork", sid)
    clone = run("clone", sid)
    assert len({fork, clone, sid}) == 3
    assert "received" in run("export", fork)
    model({"text": "separate"})
    run("-s", clone, "-p", "new branch")
    assert "separate" not in run("export", sid)
    model(
        {"tool": "agent", "input": {"profile": "general", "task": "progress"}},
        {
            "agent": "general",
            "tool": "agent_message",
            "input": {"message": "child-progress", "question": True},
        },
        {"agent": "general", "text": "done-child"},
        {"text": "done-parent"},
    )
    turn("-p", "delegate", "--yolo")
    assert "child-progress" in record.read_text().splitlines()[-1], record.read_text()[
        -600:
    ]
    scripts = root / ".ada" / "plugins"
    scripts.mkdir(parents=True)
    (scripts / "sample.js").write_text("""
let loaded = false
ada.on("plugin_load", () => { loaded = true })
ada.on("turn_start", async e => {
  if (!loaded) throw Error("not loaded")
  await ada.state.set("hello", "ready", {scope:"turn", session_id:e.session_id})
})
ada.registerTool({name:"fixture_state", description:"State", parameters:{type:"object"}}, async (_, c) => {
  const turn = await ada.state.get("hello",{scope:"turn",session_id:c.session_id})
  const opts = {scope:"branch",session_id:c.session_id}
  const n = (await ada.state.get("n",opts) || 0)+1
  await ada.state.set("n",n,opts)
  return turn+"-"+n
})
""")
    model({"text": "ok"})
    run("-p", "test")
    assert "fixture_state" not in record.read_text()
    run("trust")
    assert str(root) in run("trust", "list")
    model({"tool": "fixture_state", "input": {}}, {"text": "ok"})
    saved = turn("-p", "test", "--yolo")
    assert "ready-1" in record.read_text(), record.read_text()[-420:]
    model({"tool": "fixture_state", "input": {}}, {"text": "ok"})
    turn("-s", saved["session_id"], "-p", "again", "--yolo")
    assert "ready-2" in record.read_text(), record.read_text()[-420:]
    run("trust", "revoke")
    assert str(root) not in run("trust", "list")
    (scripts / "sample.js").unlink()
    scripts.rmdir()
    env["ADA_SERVE_TOKEN"] = "local-authentication-fixture"
    deadline = (datetime.now().astimezone() + timedelta(seconds=3)).isoformat()
    model(
        {"tool": "ask_user", "input": {"question": "Choose", "options": ["a", "b"]}},
        {"text": "ack"},
        {"tool": "wait_for", "input": {"reason": "check timer", "until": deadline}},
        {"text": "awake"},
        {"tool": "write", "input": {"path": "approved", "content": "ok"}},
        {"text": "saved"},
    )
    server = subprocess.Popen(
        [binary, "serve", "0"],
        cwd=root,
        env=env,
        stderr=subprocess.PIPE,
        stdout=subprocess.DEVNULL,
        text=True,
    )
    try:
        line = server.stderr.readline()
        assert line.startswith("ACP http"), line
        host = urlsplit(line.split()[1]).netloc
        auth = {"Authorization": "Bearer " + env["ADA_SERVE_TOKEN"]}

        def request(method, url, data=None, headers=auth):
            conn = http.client.HTTPConnection(host, timeout=8)
            conn.request(
                method,
                url,
                body=json.dumps(data, indent=2) if data else None,
                headers=headers,
            )
            return conn.getresponse()

        def call(i, method, **params):
            res = request(
                "POST",
                "/acp",
                {"jsonrpc": "2.0", "id": i, "method": method, "params": params},
            )
            assert res.status == 200, res.status
            result = json.load(res)
            assert result["id"] == i and "result" in result, result
            return result["result"]

        def next_event(events):
            line = events.readline()
            assert line.startswith(b"id: "), line
            data = events.readline()
            assert data.startswith(b"data: ") and events.readline() == b"\n"
            return int(line[4:]), json.loads(data[6:])

        assert request("GET", "/events", headers={}).status == 401
        assert (
            request(
                "GET", "/events", headers={**auth, "Last-Event-ID": "999999"}
            ).status
            == 409
        )
        assert (
            request(
                "GET", "/events", headers={**auth, "Origin": "https://example.test"}
            ).status
            == 401
        )
        assert (
            request("POST", "/acp", {"id": None, "method": "initialize"}).status == 400
        )
        call(
            1,
            "initialize",
            protocolVersion=2,
            _meta={"questions": True, "taskEvents": True, "autoResume": True},
        )
        again = request(
            "POST",
            "/acp",
            {
                "jsonrpc": "2.0",
                "method": "initialize",
                "id": 2,
                "params": {"protocolVersion": 1},
            },
        )
        assert json.load(again)["error"]["code"] == -32600
        call(9223372036854775807, "session/list")
        sid = call("new <文>", "session/new", cwd=str(root))["sessionId"]
        events = request("GET", "/events")
        assert events.status == 200
        call(
            3, "session/prompt", sessionId=sid, prompt=[{"type": "text", "text": "ask"}]
        )
        cursor, msg = next_event(events)
        events.close()
        events = request(
            "GET", "/events", headers={**auth, "Last-Event-ID": str(cursor)}
        )
        while msg["method"] != "_ada/question":
            step, msg = next_event(events)
            assert step == cursor + 1 and msg["jsonrpc"] == "2.0"
            cursor = step
        assert msg["params"]["sessionId"] == sid
        observer = request("GET", "/events")
        assert json.loads(observer.readline()[6:]) == msg
        observer.close()
        answer = {"jsonrpc": "2.0", "id": msg["id"], "result": {"answers": ["b"]}}
        assert request("POST", "/acp", answer).status == 202
        assert request("POST", "/acp", answer).status == 409
        while True:
            _, msg = next_event(events)
            if "ack" in json.dumps(msg) and msg.get("method") == "session/update":
                break
        events.close()
        assert "answers" in record.read_text()
        assert call(4, "_ada/fork", sessionId=sid)["sessionId"] != sid
        events = request("GET", "/events")
        call(
            5,
            "session/prompt",
            sessionId=sid,
            prompt=[{"type": "text", "text": "set a timer"}],
        )
        paused = False
        while True:
            _, msg = next_event(events)
            if (
                msg.get("method") == "_ada/task"
                and msg["params"].get("state") == "waiting"
            ):
                paused = True
            if "awake" in json.dumps(msg):
                break
        assert paused, "timer never entered waiting state"
        events.close()
        call(
            6, "session/set_config_option", sessionId=sid, configId="mode", value="ask"
        )
        events = request("GET", "/events")
        call(
            7,
            "session/prompt",
            sessionId=sid,
            prompt=[{"type": "text", "text": "test approval"}],
        )
        while True:
            _, msg = next_event(events)
            if msg["method"] == "session/request_permission":
                break
        assert not (root / "approved").exists()
        approver = request("GET", "/events")
        pending = json.loads(approver.readline()[6:])
        assert pending == msg
        reply = {"outcome": {"outcome": "selected", "optionId": "allow"}}
        assert (
            request(
                "POST", "/acp", {"jsonrpc": "2.0", "id": pending["id"], "result": reply}
            ).status
            == 202
        )
        approver.close()
        while True:
            _, msg = next_event(events)
            if msg["method"] == "_ada/task" and msg["params"]["state"] == "completed":
                break
        events.close()
        assert (root / "approved").read_text() == "ok"
    finally:
        server.terminate()
        server.wait(timeout=5)

    class Handler(BaseHTTPRequestHandler):
        attempts = 0

        def log_message(self, *args):
            pass

        def do_GET(self):
            assert self.headers["Authorization"] == "Bearer fixture-credential"
            self.send_response(200)
            self.end_headers()
            self.wfile.write(
                b'{"items":["echo"]}' if self.path == "/models" else b'{"remaining":12}'
            )

        def do_POST(self):
            assert self.headers["Authorization"] == "Bearer fixture-credential"
            assert self.path == "/predict"
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            assert body["model"] in ("echo", "busy", "plain")
            if body["model"] == "busy":
                Handler.attempts += 1
                self.send_response(503)
                self.end_headers()
                self.wfile.write(b'{"error":{"message":"temporarily busy"}}')
                return
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            self.wfile.write(b'data: {"answer":"stream-ok"}\n\ndata: [DONE]\n\n')

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as gateway:
        threading.Thread(target=gateway.serve_forever, daemon=True).start()
        del env["ADA_MOCK_SCRIPT"], env["ADA_MOCK_RECORD"]
        path = config / "providers"
        path.mkdir()
        (config / "config.json").write_text(
            '{"model":"deepseek/deepseek-flash","plugins":{"provider.completions":{"enabled":false}}}'
        )
        env["OPENAI_API_KEY"] = "fixture"
        available = run("models", "--json")
        assert "openai/" in available and "deepseek/deepseek-flash" not in available
        del env["OPENAI_API_KEY"]
        assert "deepseek/deepseek-flash" in run("models", "--all", "--json")
        (path / "echo.js").write_text(
            """
ada.registerProtocol({id:"fixture",
  encode(r){return {path:"/predict",body:{model:r.Model}}},
  decode(frame){return {text:frame.answer}}
})
ada.registerProvider({id:"myapi",api:"fixture",base_url:"http://127.0.0.1:PORT",
  modelsPath:"/models",usagePath:"/usage",
  models(d){return {[d.items[0]]:{context:32000,max_output:4000},plain:{no_tools:true}}},
  usage(d){return {credits:d.remaining}}
})
ada.registerRouter({id:"smart",select({candidates}){if(candidates[0].quota.credits!==12) throw Error("quota unavailable");return {model:candidates[0].model,reason:"available"}}})
""".replace("PORT", str(gateway.server_port))
        )
        (config / "config.json").write_text(
            '{"titles":false,"plugins":{"provider.responses":{"enabled":false}},'
            '"model_routes":{"check_quota":true,"allowed":["openai/gpt-6.2-sol","myapi/echo"]}}'
        )
        (path / "remote.js").write_text(
            'ada.registerProvider({id:"remote",base_url:"https://example.invalid/v1",models:{echo:{}}})'
        )
        run("secret", "set", "remote", data="unbound-key\n")
        assert "ada login remote" in run("-i", "--no-save", data="/provider remote\n/exit\n", stderr=True)
        assert "ada login remote" in run("-m", "remote/echo", "doctor", "models", ok=False)
        assert "remote/echo" not in run("models", "--json")
        run("login", "remote", data="bound-key\n")
        assert "remote/echo" in run("models", "--json")
        accounts = run("logout")
        assert "remote" in accounts and "bound-key" not in accounts and "provider:remote:" not in accounts
        run("logout", "remote")
        assert "remote" not in run("logout")
        assert "remote/echo" not in run("models", "--json")
        run("login", "myapi", data="fixture-credential\n")
        assert "router/smart" in run("models", "--json")
        assert "echo" in run("models", "myapi", "--json")
        assert json.loads(run("usage", "myapi", "--json")) == {"credits": 12}
        assert turn("-m", "myapi/echo", "-p", "hello")["result"] == "stream-ok"
        routed = turn("-m", "router/smart", "-p", "route")
        assert routed["result"] == "stream-ok" and routed["model"] == "myapi/echo", (
            routed
        )
        (config / "config.json").write_text('{"titles":false,"max_retries":1}')
        turn("-m", "myapi/busy", "-p", "retry", ok=False)
        assert Handler.attempts == 2, Handler.attempts
        (config / "config.json").write_text('{"titles":false,"max_retries":0}')
        turn("-m", "myapi/busy", "-p", "disabled", ok=False)
        assert Handler.attempts == 3, Handler.attempts
        (config / "config.json").write_text(
            json.dumps(
                {
                    "titles": False,
                    "max_retries": 0,
                    "model_routes": {
                        "allowed": ["myapi/busy", "myapi/plain", "myapi/echo"],
                        "check_quota": True,
                        "fallback": ["myapi/busy", "myapi/plain", "myapi/echo"],
                    },
                }
            )
        )
        routed = turn("-m", "router/smart", "-p", "route with tools")
        assert routed["model"] == "myapi/echo" and Handler.attempts == 4, (
            routed,
            Handler.attempts,
        )
        script = (path / "echo.js").read_text()
        protocol, provider = script.split("ada.registerProvider(", 1)
        (path / "echo.js").write_text("ada.registerProvider(" + provider)
        (path / "z-protocol.js").write_text(protocol)
        assert (
            turn("-m", "myapi/echo", "-p", "separate protocol")["result"] == "stream-ok"
        )
        run("logout", "myapi")
        assert "fixture-credential" not in (root / "keys").read_text()
        gateway.shutdown()


if __name__ == "__main__":
    with TemporaryDirectory() as directory:
        exercise(Path(directory).resolve(), Path(sys.argv[1]).resolve(strict=True))
    print("runtime passed")

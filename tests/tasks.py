"""Exercise task boundaries through the real CLI with isolated mock providers."""
import base64
import json
import os
import subprocess
import sys
import time
from pathlib import Path
from tempfile import TemporaryDirectory


def exercise(root, ada):
    extra = root / "extra"
    extra.mkdir()
    config = root / "ada"
    config.mkdir()
    script = root / "mock.jsonl"
    record = root / "calls.jsonl"
    env = {k: v for k, v in os.environ.items() if not k.startswith("ADA_")}
    env.update(HOME=str(root), USERPROFILE=str(root), XDG_CONFIG_HOME=str(root),
               XDG_CACHE_HOME=str(root), XDG_DATA_HOME=str(root), ADA_TRUST_PROJECT="1", ADA_OFFLINE="1",
               ADA_KEYCHAIN_FILE=str(root / "keys"), ADA_DB=str(root / "db"),
               ADA_MOCK_SCRIPT=str(script), ADA_MOCK_RECORD=str(record), ADA_NO_UPDATE="1")

    def model(*steps):
        script.write_text("".join(json.dumps(s) + "\n" for s in steps))
        record.write_text("")

    def run(*args, success=True):
        p = subprocess.run([ada, *args], cwd=root, env=env, capture_output=True, text=True, timeout=10, check=False)
        assert (p.returncode == 0) == success, (args, p.returncode, p.stdout, p.stderr)
        return p.stdout

    settings = {"titles": False, "model_routes": {
        "main": "deepseek/deepseek-flash",
        "fallback": ["deepseek/deepseek-flash", "openai/gpt-6.2-sol", "openai/gpt-6.2-sol",
                     "anthropic/claude-opus-5-5"],
        "decision": "anthropic/claude-opus-5-5",
    }}
    (config / "config.json").write_text(json.dumps(settings))
    for profile, required, excluded in (
        ("tiny", set(), {"read", "write", "codemode", "agent"}),
        ("coding", {"read", "write", "bash", "codemode", "agent"}, set()),
        ("research", {"read", "grep", "tool_search", "codemode"}, {"write", "edit", "bash", "agent"}),
    ):
        model({"text": "ok"})
        assert run("--no-plugins", "--profile", profile, "-p", "check").strip() == "ok"
        names = {tool["name"] for tool in json.loads(record.read_text()).get("tools", [])}
        assert required <= names and not excluded & names, (profile, names)
        if profile == "tiny":
            assert not names, names

    # Discover and compose an MCP tool and a local tool without activating either.
    project = root / ".ada"
    project.mkdir(exist_ok=True)
    server = Path(__file__).resolve().parent / "fixtures" / "mcp_echo.py"
    log = root / "mcp-started"
    env["ADA_FIXTURE_TOKEN"] = 'fixture"token\\with-escapes-123'
    (project / "mcp.json").write_text(json.dumps({"servers": {"sample": {
        "env": {"ECHO_API_TOKEN": {"env": "ADA_FIXTURE_TOKEN"}},
        "command": sys.executable, "args": ["-I", str(server), "--structured", "--start-log=" + str(log)]
    }}}))
    (config / "config.json").write_text(json.dumps({
        **settings, "plugins": {"builtin.codemode": {"options": {"only": True}}}
    }))
    code = """
const [hit] = await codemode.search("mcp__sample__echo");
const def = await codemode.describe(hit.name);
const {rows, metadata} = await tools.call(hit.name, {[def.input_schema.required[0]]: "mock.jsonl"});
if (!metadata.token.startsWith("[REDACTED:") || rows[0].length <= 30000) return "unsafe-or-truncated";
return (await tools.glob({pattern:rows.at(-1)})).includes("mock.jsonl") ? "summary-ok" : "missing";
"""
    model({"tool": "codemode", "input": {"code": code}}, {"text": "done"})
    run("--profile", "coding", "--yolo", "-p", "search, inspect and filter")
    first, second = map(json.loads, record.read_text().splitlines())
    assert all([t["name"] for t in step["tools"]] == ["codemode"] for step in (first, second))
    reply = json.dumps(second["messages"][-1])
    assert "summary-ok" in reply and "4 tool calls" in reply, reply[:400]
    assert "intermediate-data" not in reply and "Echo a message" not in reply
    assert log.exists()
    log.unlink()
    model({"tool": "codemode", "input": {"code": 'return await codemode.search("mcp__sample__echo")'}},
          {"text": "done"})
    run("--profile", "research", "-p", "restricted search")
    assert not log.exists(), "a profile with no MCP tools started the server"
    (project / "mcp.json").unlink()
    del env["ADA_FIXTURE_TOKEN"]
    (config / "config.json").write_text(json.dumps(settings))

    model({"status": 503, "error": "overloaded"}, {"status": 429, "error": "busy"}, {"text": '{"n":3}'})
    result = json.loads(run("-p", "count", "--schema", '{"type":"object"}',
                            "--workspace", str(extra), "--output-format", "json"))
    assert result["model"] == settings["model_routes"]["fallback"][-1], result
    assert [json.loads(line)["model"] for line in record.read_text().splitlines()] == [
        "deepseek-flash", "gpt-6.2-sol", "claude-opus-5-5"]
    assert json.loads(result["result"])["n"] == 3
    assert str(extra) in record.read_text()
    sid = result["session_id"]
    failed = json.loads(run("-s", sid, "-p", "fail", "--profile", "missing",
                            "--output-format", "json", success=False))
    assert failed["is_error"] and not failed["result"], failed
    assert json.loads(run("export", sid, "json"))[0]["text"] == "count"
    assert "<pre>count</pre>" in run("export", sid, "html")
    assert "## user" in run("export", sid)
    image = root / "image.png"
    image.write_bytes(base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="))
    settings["model_routes"]["vision"] = "anthropic/claude-opus-5-5"
    settings["model_routes"]["auxiliary"] = "openai/gpt-6.2-sol"
    (config / "config.json").write_text(json.dumps(settings))
    model({"text": "pixel"})
    result = json.loads(run("-p", "describe", "--image", str(image), "--output-format", "json"))
    assert result["model"] == settings["model_routes"]["vision"], result
    primary = "anthropic/claude-opus-5-5"
    vision = "openai/gpt-6.2-sol"
    (config / "config.json").write_text(json.dumps({"titles": False, "model_routes": {
        "main": primary, "vision": vision, "fallback": [vision, primary]}}))
    model({"status": 503, "error": "overloaded"}, {"text": "recovered"})
    assert run("-p", "describe", "--image", str(image)).strip() == "recovered"
    assert [json.loads(line)["model"] for line in record.read_text().splitlines()] == [
        "gpt-6.2-sol", "claude-opus-5-5"]
    (config / "config.json").write_text(json.dumps({"titles": False, "model_routes": {
        "main": "deepseek/deepseek-flash", "fallback": [primary]}}))
    model({"status": 503, "error": "busy"}, {"tool": "bash", "input": {"command": "echo sample"}},
          {"agent": "reviewer", "text": "<block>no</block>"}, {"text": "done"})
    run("-p", "review", "-y")
    calls = [json.loads(line)["model"] for line in record.read_text().splitlines()]
    assert calls[1:3] == ["claude-opus-5-5", "deepseek-flash"], calls
    settings["titles"] = True
    (config / "config.json").write_text(json.dumps(settings))
    model({"agent": "title", "text": "Forecast report"}, {"text": "done"})
    run("-p", "summarize the forecast")
    models = {json.loads(line)["model"] for line in record.read_text().splitlines()}
    assert models == {"deepseek-flash", "gpt-6.2-sol"}, models
    settings["titles"] = False
    settings["task"] = {"max_tools": 1}
    (config / "config.json").write_text(json.dumps(settings))
    model({"tool": "write", "input": {"path": str(extra / "report"), "content": "ready"}},
          {"tool": "write", "input": {"path": str(extra / "other"), "content": "skipped"}})
    limited = json.loads(run("-p", "prepare reports", "--max-tools", "2", "--workspace", str(extra),
                             "--output-format", "json", success=False))
    assert "budget" in limited["error"] and (extra / "report").read_text() == "ready", limited
    assert not (extra / "other").exists()
    del settings["task"]
    (config / "config.json").write_text(json.dumps(settings))
    model({"text": '{"n":false}'})
    invalid = json.loads(run("-p", "bad", "--max-steps", "1", "--schema",
                             '{"type":"object","properties":{"n":{"type":"integer"}}}',
                             "--output-format", "json", success=False))
    assert not invalid["result"] and "schema" in invalid["error"], invalid
    model({"tool": "bash", "input": {"command": "echo sample"}},
          {"agent": "reviewer", "text": "<block>no</block>"}, {"text": "done"})
    run("-p", "show sample", "-y")
    assert "claude-opus-5-5" in record.read_text(), record.read_text()[:200]
    settings["model_routes"]["decision"] = "typesafeai/jev"
    (config / "config.json").write_text(json.dumps(settings))
    model({"tool": "bash", "input": {"command": "echo skipped > forbidden"}},
          {"agent": "reviewer", "answers": {"permission": {"type": "choice", "choice": "deny"}}},
          {"text": "blocked"})
    run("-p", "inspect", "-y", "--output-format", "json")
    first, review, final = map(json.loads, record.read_text().splitlines())
    assert review["model"] == "jev-latest" and review["questions"]["permission"]["type"] == "choice"
    assert "messages" not in review and not (root / "forbidden").exists()
    assert first["model"] == final["model"] == "deepseek-flash"
    assert "blocked by auto-mode review" in json.dumps(final)
    model({"tool": "write", "input": {"path": "done", "content": "once"}},
          {"text": "paused", "delay_ms": 30000})
    with subprocess.Popen([ada, "-p", "write once", "--yolo", "--no-net", "--sandbox", "require",
                           "--output-format", "stream-json"],
                          cwd=root, env=env, stdout=subprocess.PIPE, text=True) as process:
        try:
            for line in process.stdout:
                update = json.loads(line)
                if update["type"] == "tool_result":
                    sid = update["session_id"]
                    # The stream can report tool progress before the ordered database commit.
                    until = time.monotonic() + 3
                    while len(record.read_text().splitlines()) < 2:
                        assert time.monotonic() < until, "next request never began"
                        time.sleep(0.01)
                    break
            else:
                raise AssertionError("missing tool result")
        finally:
            process.kill()
            process.wait()
    assert (root / "done").read_text() == "once"
    model({"text": "continued"})
    recovered = json.loads(run("--recover", "-s", sid, "--output-format", "json"))
    assert recovered["result"] == "continued" and "write once" in record.read_text()
    assert "network off" in record.read_text() and "sandbox: off" not in record.read_text()
    duplicate = json.loads(run("--recover", "-s", sid, "--output-format", "json", success=False))
    assert not duplicate["result"] and duplicate["error"], duplicate
    assert (root / "done").read_text() == "once"


if __name__ == "__main__":
    with TemporaryDirectory() as directory:
        exercise(Path(directory).resolve(), Path(sys.argv[1]).resolve(strict=True))

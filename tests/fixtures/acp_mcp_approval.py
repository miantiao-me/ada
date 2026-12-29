"""Check ACP approvals for MCP metadata, remote calls and web tools."""

import json
import os
import sys
import tempfile
from pathlib import Path

from acp_queue import Client


def run(binary, mode, explicit):
    with tempfile.TemporaryDirectory(prefix="ada-acp-mcp-approval-") as temp:
        root = Path(temp).resolve()
        config = root / ".ada"
        config.mkdir()
        (config / "config.json").write_text(json.dumps({
            "titles": False, "permission_mode": mode, "sandbox": "off",
            "permissions": {"ask": ["read_mcp_resource"] if explicit else [], "deny": ["mcp__fixture__whoami"]},
        }))
        (config / "mcp.json").write_text(json.dumps({"servers": {"fixture": {
            "command": sys.executable,
            "args": ["-I", str(Path(__file__).with_name("mcp_echo.py").resolve()), "--scope-label=fixtures"],
        }}}))
        target = "https://approval-fixture.example.test/" + "x" * 180
        arguments = {"msg": "fixture-" + "y" * 180}
        mock = root / "mock.jsonl"
        mock.write_text("\n".join(map(json.dumps, (
            {"tool": "tool_search", "input": {"query": "echo whoami"}},
            {"tool": "list_mcp_resources", "input": {"server": "fixture"}},
            {"tool": "read_mcp_resource", "input": {"server": "fixture", "uri": "mem://fixtures"}},
            {"tool": "mcp__fixture__echo", "input": arguments},
            {"tool": "web_fetch", "input": {"url": target}},
            {"text": "Fixture complete."},
        ))) + "\n")
        env = dict(os.environ, ADA_DB=str(root / "db"), ADA_MOCK_SCRIPT=str(mock), ADA_OFFLINE="1",
                   XDG_CONFIG_HOME=str(root / "config"), XDG_DATA_HOME=str(root / "data"),
                   XDG_CACHE_HOME=str(root / "cache"), ADA_KEYCHAIN_FILE=str(root / "keys"))
        client = Client(binary, root, env, 2)
        expected = []
        if explicit:
            expected.append(("read_mcp_resource", "", "allow"))
        if mode == "ask":
            preview = json.dumps(arguments, separators=(",", ":"))[:160]
            expected.append(("mcp__fixture__echo", f"mcp__fixture__echo {preview}", "reject"))
        expected.append(("web_fetch", f"web_fetch {target[:160]}", "reject"))

        def idle(msg):
            return msg.get("params", {}).get("update", {}).get("stopReason") == "end_turn"

        try:
            client.prompt("prompt", "Inspect the local resource fixture")
            client.reply("prompt")
            start = 0
            for name, title, decision in expected:
                event = client.until(lambda msg: msg.get("method") == "session/request_permission" or idle(msg), start)
                params = event["params"]
                tool = params["subject"]["toolCall"]
                assert (tool["name"], params["title"], tool["title"]) == (name, title[:200], title), params
                client.write({"jsonrpc": "2.0", "id": event["id"],
                              "result": {"outcome": {"outcome": "selected", "optionId": decision}}})
                start = client.messages.index(event) + 1
            client.until(idle, start)
            tool_updates = [m["params"]["update"] for m in client.messages
                            if m.get("method") == "session/update" and m["params"]["update"]["sessionUpdate"] == "tool_call_update"]
            results = [block["content"]["text"] for u in tool_updates for block in u.get("content", ())
                       if block.get("content", {}).get("type") == "text"]
            assert any("mcp__fixture__echo: Echo a message back" in result for result in results), results
            assert all("mcp__fixture__whoami" not in result for result in results), results
            assert any("mem://fixtures" in result for result in results), results
            assert any("Resource from fixtures" in result for result in results), results
            if mode == "read-only":
                assert any("mcp__fixture__echo:" in r and "metadata only" in r for r in results), results
                assert "permission denied: the session is read-only" in results, results
            print(f"ACP MCP metadata {mode}, explicit={explicit} passed")
        finally:
            client.close()


for config in (("ask", False), ("read-only", False), ("ask", True)):
    run(sys.argv[1], *config)

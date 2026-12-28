"""Keep ACP workspace identities and command expansion in sync."""

import json
import os
import sys
import tempfile
from pathlib import Path

from acp_queue import Client


def run(binary, version):
    with tempfile.TemporaryDirectory(prefix="ada-acp-commands-") as temp:
        root = Path(temp).resolve()
        launch, selected = root / "launch", root / "selected"
        server = Path(__file__).with_name("mcp_echo.py").resolve()
        for workspace, label in ((launch, "Launch"), (selected, "Selected")):
            commands = workspace / ".ada/commands"
            commands.mkdir(parents=True)
            (commands.parent / "mcp.json").write_text(json.dumps({"servers": {workspace.name: {
                "command": sys.executable, "args": ["-I", str(server)],
            }}}))
            (commands / "greet.md").write_text(
                f"---\ndescription: {label} greeting\n---\n{label} says hello to $1. Read @fixture.txt.")
            skill = workspace / ".ada/skills/audit-fixture"
            skill.mkdir(parents=True)
            (skill / "SKILL.md").write_text(
                f"---\nname: audit-fixture\ndescription: {label} skill\n---\n{label} skill instructions.")
            (workspace / "fixture.txt").write_text(f"{label} workspace attachment.")
        (selected / ".ada/commands/local-only.md").write_text("Selected-only expansion.")
        linked = root / "linked workspace"
        linked.symlink_to(selected, target_is_directory=True)
        config = root / "config/ada"
        config.mkdir(parents=True)
        (config / "config.json").write_text(
            '{"titles":false,"auto_update":false,"model":"anthropic/claude-opus-5-5"}')
        mock, record = root / "responses.jsonl", root / "requests.jsonl"
        mock.write_text('{"text":"Probe complete."}\n' * 4)
        env = {
            "PATH": os.environ["PATH"], "HOME": str(root), "ADA_TRUST_PROJECT": "1", "ADA_OFFLINE": "1",
            "XDG_CONFIG_HOME": str(root / "config"), "XDG_DATA_HOME": str(root / "data"),
            "XDG_CACHE_HOME": str(root / "cache"), "ADA_DB": str(root / "store.db"),
            "ADA_MOCK_SCRIPT": str(mock), "ADA_MOCK_RECORD": str(record),
        }
        client = Client(binary, launch, env, version)
        try:
            project = {"cwd": str(linked), "mcpServers": []}
            client.send("session/new", project, "selected")
            opened = client.reply("selected")["result"]
            sid = opened["sessionId"]
            client.params = {"sessionId": sid}

            def update(msg):
                if msg.get("method") == "session/update" and msg["params"]["sessionId"] == sid:
                    return msg["params"]["update"]
                return {}

            def check_menu(reply, start=0):
                if version == 1:
                    msg = client.until(lambda m: update(m).get("sessionUpdate") == "available_commands_update", start)
                    reply = update(msg)
                descriptions = {c["name"]: c["description"] for c in reply["availableCommands"]}
                assert descriptions.get("greet") == "Launch greeting", descriptions
                assert descriptions.get("audit-fixture") == "Launch skill", descriptions
                assert "local-only" not in descriptions, descriptions

            def check_mcp_menu(workspace, start=0):
                def mcp_names(msg):
                    return [cmd["name"] for cmd in update(msg).get("availableCommands", [])
                            if cmd["name"].startswith("mcp__")]

                msg = client.until(mcp_names, start)
                assert mcp_names(msg) == [f"mcp__{workspace.name}__greet"], msg

            def prompt(rid, text):
                start = len(client.messages)
                client.prompt(rid, text)
                reply = client.reply(rid)["result"]
                if version == 2:
                    assert reply["messageId"], reply
                    reply = update(client.until(lambda msg: update(msg).get("state") == "idle", start))
                assert reply["stopReason"] == "end_turn", reply

            def list_sessions(rid, workspace):
                client.send("session/list", {"cwd": str(workspace)}, rid)
                return [(row["sessionId"], row["cwd"]) for row in client.reply(rid)["result"]["sessions"]]

            assert list_sessions("list linked", linked) == [(sid, str(linked))]
            assert list_sessions("list selected", selected) == []
            check_menu(opened)
            check_mcp_menu(selected)
            prompt("hello", '/greet "Jane Doe"')
            client.send("session/close", {"sessionId": sid}, "close")
            assert "result" in client.reply("close")
            start = len(client.messages)
            method = "session/load" if version == 1 else "session/resume"
            client.send(method, {"cwd": str(launch), "sessionId": sid}, "resumed")
            check_menu(client.reply("resumed")["result"], start)
            check_mcp_menu(launch, start)
            assert list_sessions("list resumed", linked) == [(sid, str(linked))]
            start = len(client.messages)
            client.send(method, dict(project, sessionId=sid), "already active")
            check_menu(client.reply("already active")["result"], start)
            check_mcp_menu(launch, start)
            prompt("skill", "/audit-fixture please")
            prompt("local", "/local-only")

            pending = root / "workspace created later"
            client.send("session/new", {"cwd": str(pending)}, "pending")
            pending_id = client.reply("pending")["result"]["sessionId"]
            assert list_sessions("list pending", pending) == [(pending_id, str(pending))]
            assert not pending.exists()
            pending.mkdir()
            (pending / "fixture.txt").write_text("Late workspace attachment.")
            sid = pending_id
            client.params = {"sessionId": sid}
            prompt("late workspace", "Read @fixture.txt.")
        finally:
            client.close()

        requests = [json.loads(row) for row in record.read_text().splitlines()]
        hello, skill, local, late = [row["messages"][-1]["content"] for row in requests]
        assert hello[0]["text"] == "Launch says hello to Jane Doe. Read @fixture.txt.", hello
        assert "Selected workspace attachment." in json.dumps(hello), hello
        assert "Launch skill instructions." in skill[0]["text"], skill
        assert local[0]["text"] == "/local-only", local
        assert "Late workspace attachment." in json.dumps(late), late
        for row in requests:
            system = json.dumps(row["system"])
            assert "Launch skill" in system and "Selected skill" not in system, system
        print(f"ACP v{version} workspace commands passed")


for protocol in (1, 2):
    run(sys.argv[1], protocol)

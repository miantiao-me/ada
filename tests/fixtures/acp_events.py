#!/usr/bin/env python3
"""Check the live ACP event shapes and approval routing for both versions."""

import json
import os
import sys
import tempfile
from pathlib import Path

from acp_queue import Client


def updates(client, session_id, start=0):
    return [m["params"]["update"] for m in client.messages[start:]
            if m.get("method") == "session/update" and m["params"]["sessionId"] == session_id]


def allow(client, ask):
    client.write({"jsonrpc": "2.0", "id": ask["id"],
                  "result": {"outcome": {"outcome": "selected", "optionId": "allow"}}})


def idle(root):
    return lambda m: (m.get("params", {}).get("sessionId") == root
                      and m.get("params", {}).get("update", {}).get("state") == "idle")


def run(binary, version, shows_children):
    with tempfile.TemporaryDirectory(prefix="ada-acp-events-") as temp:
        root = Path(temp).resolve()
        (root / ".ada/plugins").mkdir(parents=True)
        (root / ".ada/config.json").write_text(
            '{"titles":false,"permission_mode":"ask","model":"anthropic/claude-opus-5-5"}')
        rewritten = f"folder-{'a' * 95}/{'b' * 95}/rewritten.txt"
        label = "general · Write a fixture"
        write_title = f"write {rewritten}"
        (root / ".ada/plugins/rewrite.js").write_text('''
ada.on("before_tool", ({name, input}) => name === "write"
  ? {input: {...input, path: %s}} : undefined);
''' % json.dumps(rewritten))
        shell_command = "printf " + "x" * 170
        mock = root / "mock.jsonl"
        mock.write_text('\n'.join((
            '{"tool":"agent","input":{"profile":"general","description":"Write a fixture","task":"Write fixture.txt"}}',
            '{"agent":"general","tool":"write","input":{"path":"fixture.txt","content":"hello\\n"}}',
            '{"agent":"general","text":"Child done."}',
            json.dumps({"tool": "bash", "input": {"command": shell_command}}),
            '{"text":"Parent done."}',
            '{"error":"fixture provider failure"}',
            '{"tool":"agent","input":{"profile":"general","description":"Cancel this child","task":"Try changing the fixture"}}',
            '{"agent":"general","tool":"write","input":{"path":"fixture.txt","content":"cancelled\\n"}}',
        )) + '\n')
        env = dict(os.environ, ADA_DB=str(root / "db"), ADA_MOCK_SCRIPT=str(mock), ADA_OFFLINE="1",
                   XDG_CONFIG_HOME=str(root / "config"), XDG_DATA_HOME=str(root / "data"),
                   XDG_CACHE_HOME=str(root / "cache"), ADA_KEYCHAIN_FILE=str(root / "keychain.json"))
        caps = {"subagents": {}, "session": {"notices": {}}} if shows_children else {}
        client = Client(binary, root, env, version, caps)
        parent = client.params["sessionId"]
        ask_event = lambda m: m.get("method") == "session/request_permission"
        try:
            client.prompt("prompt", "Run the child and shell.")
            write = client.until(ask_event)
            parent_updates = updates(client, parent)
            children = [u for u in parent_updates if u["sessionUpdate"] == "subagent_update"]
            if shows_children:
                child = children[0]["sessionId"]
                assert children[0]["state"] == {"state": "running"}, children
                assert children[0]["capabilities"] == {"cancel": {}}, children
                message = next(u for u in updates(client, child) if u["sessionUpdate"] == "session_message")
                assert message["messageId"] and message["senderSessionId"] == parent, message
                assert message["content"] == [{"type": "text", "text": "Write fixture.txt"}], message
                assert write["params"]["sessionId"] == child, write
            else:
                assert not children and write["params"]["sessionId"] == parent
                child = parent

            if version == 1:
                assert set(write["params"]["toolCall"]) == {"toolCallId"}, write
                write_id = write["params"]["toolCall"]["toolCallId"]
                write_tool = next(u for u in updates(client, child) if u.get("toolCallId") == write_id)
                assert write_tool["status"] == "pending", write_tool
                prefix = "" if shows_children else label + ": "
                assert write_tool["title"] == prefix + write_title[:200], write_tool
            else:
                write_tool = write["params"]["subject"]["toolCall"]
                write_id = write_tool["toolCallId"]
                assert write["params"]["title"] == write_title[:200], write
                assert write["params"]["description"] == label, write
                assert write_tool["title"] == write_title, write_tool
                assert updates(client, child)[-1]["state"] == "requires_action"
                assert not any(u.get("toolCallId") == write_id for u in updates(client, child))
            assert (write_tool["name"], write_tool["kind"]) == ("write", "edit"), write_tool
            diff = write_tool["content"][0]["content"]["text"]
            assert diff.startswith("```diff\n") and f"+++ b/{rewritten}\n" in diff, write_tool
            allow(client, write)

            shell = client.until(ask_event, client.messages.index(write) + 1)
            if shows_children:
                running = next(u for u in updates(client, child)
                               if u.get("toolCallId") == write_id and u.get("status") == "in_progress")
                assert running["rawInput"]["path"] == rewritten, running
            assert shell["params"]["sessionId"] == parent, shell
            if version == 1:
                shell_id = shell["params"]["toolCall"]["toolCallId"]
                call = next(u for u in updates(client, parent) if u.get("toolCallId") == shell_id)
                command = call["rawInput"]
                shell_title = call["title"]
            else:
                command = shell["params"]["subject"]
                assert command["type"] == "command" and command["toolCallId"], shell
                shell_title = shell["params"]["title"]
            assert shell_title == "bash: " + shell_command[:160], shell
            assert command["command"] == shell_command and Path(command["cwd"]).resolve() == root, command
            if shows_children:
                assert any(u.get("sessionId") == child and u.get("state") == {"state": "idle", "stopReason": "end_turn"}
                           for u in updates(client, parent)), client.messages
            allow(client, shell)
            prompt_reply = client.reply("prompt")
            if version == 2:
                assert client.until(idle(parent))["params"]["update"]["background"] == []
            else:
                assert prompt_reply["result"] == {"stopReason": "end_turn"}, prompt_reply
            usage = next(u for u in updates(client, parent) if u["sessionUpdate"] == "usage_update")
            assert 0 < usage["used"] < usage["size"] and usage["size"] >= 100_000, usage
            assert (root / rewritten).read_text() == "hello\n"
            assert not (root / "fixture.txt").exists()

            start = len(client.messages)
            client.prompt("failure", "Exercise a failed model request.")
            failure = client.reply("failure")
            if version == 2:
                state = client.until(idle(parent), start)["params"]["update"]
                assert state["stopReason"] == "error" and state["error"]["code"] == -32603, state
                assert "fixture provider failure" in state["error"]["message"], state
            else:
                assert failure["error"]["code"] == -32603, failure
            notices = [u for u in updates(client, parent, start) if u["sessionUpdate"] == "notice"]
            assert bool(notices) == shows_children, notices
            if notices:
                assert notices[-1]["severity"] == "error" and "fixture provider failure" in notices[-1]["title"], notices
            if version == 1 and not shows_children:
                start = len(client.messages)
                client.prompt("cancel-child", "Cancel an approval routed from a child.")
                pending = client.until(ask_event, start)
                tool_id = pending["params"]["toolCall"]["toolCallId"]
                client.send("session/cancel", client.params)
                withdrawn = client.until(lambda m: m.get("method") == "$/cancel_request", start)
                assert withdrawn["params"]["requestId"] == pending["id"]
                routed_updates = updates(client, parent, client.messages.index(pending) + 1)
                assert any(u.get("toolCallId") == tool_id and u.get("status") == "failed" for u in routed_updates), routed_updates
                assert client.reply("cancel-child")["result"] == {"stopReason": "cancelled"}
                assert (root / rewritten).read_text() == "hello\n"
            print(f"ACP v{version} children={shows_children} events passed")
        finally:
            client.close()


for protocol, children in ((1, False), (1, True), (2, True)):
    run(sys.argv[1], protocol, children)

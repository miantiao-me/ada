#!/usr/bin/env python3
"""Exercise ACP prompt ordering, cancellation and resume while a tool waits for approval."""

import json
import os
import sqlite3
import subprocess
import sys
import tempfile
import time
from pathlib import Path


class Client:
    def __init__(self, binary, cwd, env, version, capabilities=None, resume=None):
        self.proc = subprocess.Popen([binary, "rpc"], cwd=cwd, env=env,
                                     stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        self.messages = []
        self.send("initialize", {"protocolVersion": version, "clientCapabilities": capabilities or {}}, "initialize")
        self.reply("initialize")
        if resume is None:
            self.send("session/new", {"cwd": str(cwd)}, "new")
            resume = self.reply("new")["result"]["sessionId"]
        else:
            self.send("session/resume", {"sessionId": resume, "replayFrom": {"type": "start"}}, "resume")
            assert "result" in self.reply("resume")
        self.params = {"sessionId": resume}

    def send(self, method, params, rid=None):
        request = {"jsonrpc": "2.0", "method": method, "params": params}
        if rid is not None:
            request["id"] = rid
        self.write(request)

    def write(self, value):
        self.proc.stdin.write(json.dumps(value) + "\n")
        self.proc.stdin.flush()

    def until(self, wanted, start=0):
        for msg in self.messages[start:]:
            if wanted(msg):
                return msg
        while True:
            line = self.proc.stdout.readline()
            assert line, self.messages
            msg = json.loads(line)
            self.messages.append(msg)
            if wanted(msg):
                return msg

    def reply(self, rid):
        return self.until(lambda msg: msg.get("id") == rid and "method" not in msg)

    def prompt(self, rid, text, key=None):
        params = dict(self.params, prompt=[{"type": "text", "text": text}])
        if key:
            params["idempotencyKey"] = key
        self.send("session/prompt", params, rid)

    def user_prompts(self):
        rid = f"history-{len(self.messages)}"
        self.send("_ada/checkpoint/export", self.params, rid)
        return [e["payload"]["text"] for e in self.reply(rid)["result"]["events"] if e["kind"] == "user"]

    def close(self):
        self.proc.stdin.close()
        assert self.proc.wait(timeout=5) == 0


def run(binary, version, scenario):
    with tempfile.TemporaryDirectory(prefix="ada-acp-queue-") as temp:
        root = Path(temp)
        (root / ".ada").mkdir()
        (root / ".ada/config.json").write_text('{"titles":false,"permission_mode":"ask"}')
        mock = root / "mock.jsonl"
        mock.write_text('\n'.join((
            '{"tool":"write","input":{"path":"example.txt","content":"example\\n"}}',
            '{"text":"first answered"}', '{"text":"second answered"}', '{"text":"third answered"}',
            '{"text":"fourth answered"}',
        )) + '\n')
        env = dict(os.environ, ADA_DB=str(root / "db"), ADA_MOCK_SCRIPT=str(mock), ADA_OFFLINE="1",
                   XDG_CONFIG_HOME=str(root / "config"), XDG_DATA_HOME=str(root / "data"),
                   XDG_CACHE_HOME=str(root / "cache"), ADA_KEYCHAIN_FILE=str(root / "keychain.json"))
        client = Client(binary, root, env, version)
        kept_id = 9007199254740992
        dropped_id = kept_id + 1
        retry_id = str(dropped_id)
        try:
            client.prompt("first", "first")
            ask = client.until(lambda msg: msg.get("method") == "session/request_permission")
            assert ask["id"] == "ada-1", ask
            client.prompt(dropped_id, "dropped")
            client.prompt(kept_id, "second", key="second-key")
            if scenario == "fifo":
                if version == 2:
                    client.prompt(retry_id, "second", key="second-key")
                client.prompt("third", "third")
                client.send("$/cancel_request", {"requestId": "first"})
                client.send("$/cancel_request", {"requestId": dropped_id})
                client.send("initialize", {"protocolVersion": 3 - version}, "reinitialize")
                client.send("session/list", {}, "barrier")
                client.reply("barrier")
                assert client.reply(dropped_id)["error"]["code"] == -32800
                assert client.reply("reinitialize")["error"] == {
                    "code": -32600, "message": "initialize must come before any other request",
                }
                assert not any(m.get("id") in (kept_id, "third", retry_id) for m in client.messages)
                client.write({"jsonrpc": "2.0", "id": ask["id"],
                              "result": {"outcome": {"outcome": "selected", "optionId": "allow"}}})
                second, third = client.reply(kept_id)["result"], client.reply("third")["result"]
                if version == 1:
                    assert second == third == {"stopReason": "end_turn"}
                    assert client.user_prompts() == ["first", "second", "third"]
                else:
                    retry = client.reply(retry_id)["result"]
                    assert len({second["messageId"], retry["messageId"], third["messageId"]}) == 3
                    after_third = client.messages.index(client.reply("third")) + 1
                    client.until(lambda msg: msg.get("params", {}).get("update", {}).get("state") == "idle", after_third)
                    client.prompt("saved", "second", key="second-key")
                    assert client.reply("saved")["result"] == second
                    assert client.user_prompts() == ["first", "second", "second", "third"]
                assert (root / "example.txt").read_text() == "example\n"
            else:
                if scenario == "close":
                    client.send("session/close", client.params, "close")
                    assert client.reply("close")["result"] == {}
                else:
                    client.send("session/cancel", client.params)
                for rid in (dropped_id, kept_id):
                    reply = client.reply(rid)
                    if version == 1:
                        assert reply["result"] == {"stopReason": "cancelled"}, reply
                    else:
                        assert reply["error"]["code"] == -32800, reply
                withdrawn = client.until(lambda msg: msg.get("method") == "$/cancel_request")
                assert withdrawn["params"]["requestId"] == ask["id"]
                if version == 1:
                    assert client.reply("first")["result"] == {"stopReason": "cancelled"}
                elif scenario == "cancel":
                    client.until(lambda msg: msg.get("params", {}).get("update", {}).get("stopReason") == "cancelled")
                if scenario == "close":
                    client.prompt("inactive", "this must be refused")
                    assert client.reply("inactive")["error"]["code"] == -32002
                assert client.user_prompts() == ["first"]
                assert not (root / "example.txt").exists()
            print(f"ACP v{version} {scenario} passed")
        finally:
            client.close()


def run_stop_on_start(binary, version, action):
    with tempfile.TemporaryDirectory(prefix=f"ada-acp-{action}-start-") as temp:
        root = Path(temp)
        (root / ".ada").mkdir()
        (root / ".ada/config.json").write_text('{"titles":false}')
        mock = root / "mock.jsonl"
        mock.write_text('{"text":"Reply","delay_ms":200}\n' * 2)
        db = root / "db"
        env = dict(os.environ, ADA_DB=str(db), ADA_MOCK_SCRIPT=str(mock), ADA_OFFLINE="1",
                   XDG_CONFIG_HOME=str(root / "config"), XDG_DATA_HOME=str(root / "data"),
                   XDG_CACHE_HOME=str(root / "cache"), ADA_KEYCHAIN_FILE=str(root / "keychain.json"))
        client = Client(binary, root, env, version)
        try:
            store = sqlite3.connect(db)
            try:
                # Send the stop request while the admitted prompt is waiting for the writer.
                store.execute("BEGIN IMMEDIATE")
                client.prompt("first", "stop this turn", key="first-turn")
                client.prompt("held", "discard this queued turn")
                if action == "cancel":
                    client.send("session/cancel", client.params)
                    client.send("initialize", {"protocolVersion": version}, "barrier")
                    assert client.reply("barrier")["error"]["code"] == -32600
                else:
                    client.send("session/close", client.params, "close")
                    client.send("session/resume", dict(client.params, replayFrom={"type": "start"}), "resume")
                    time.sleep(0.25)
            finally:
                store.close()

            first, held = client.reply("first"), client.reply("held")
            if version == 1:
                assert first["result"] == held["result"] == {"stopReason": "cancelled"}
            else:
                assert held["error"]["code"] == -32800, held
                message_id = first["result"]["messageId"]
                user = client.until(lambda msg: msg.get("params", {}).get("update", {}).get("sessionUpdate") == "user_message")
                assert user["params"]["update"]["messageId"] == message_id
                if action == "cancel":
                    client.until(lambda msg: msg.get("params", {}).get("update", {}).get("stopReason") == "cancelled",
                                 client.messages.index(user) + 1)
            if action == "close":
                closed = client.reply("close")
                assert closed["result"] == {}
                after_close = client.messages.index(closed) + 1
                assert client.messages.index(first) < after_close - 1
                assert "result" in client.reply("resume")
                if version == 2:
                    replay = client.until(lambda msg: msg.get("params", {}).get("update", {}).get("sessionUpdate") == "user_message",
                                          after_close)
                    assert replay["params"]["update"]["messageId"] == message_id
                    client.prompt("retry", "stop this turn", key="first-turn")
                    assert client.reply("retry")["result"] == first["result"]
            assert client.user_prompts() == ["stop this turn"]

            client.prompt("next", "continue this session")
            result = client.reply("next")["result"]
            if version == 1:
                assert result == {"stopReason": "end_turn"}
            else:
                after_next = client.messages.index(client.reply("next")) + 1
                client.until(lambda msg: msg.get("params", {}).get("update", {}).get("stopReason") == "end_turn", after_next)
            assert client.user_prompts() == ["stop this turn", "continue this session"]
            print(f"ACP v{version} saves an admitted prompt before {action}")
        finally:
            client.close()


def run_retry_during_admission(binary):
    with tempfile.TemporaryDirectory(prefix="ada-acp-retry-start-") as temp:
        root = Path(temp)
        (root / ".ada").mkdir()
        (root / ".ada/config.json").write_text('{"titles":false}')
        mock = root / "mock.jsonl"
        mock.write_text('{"text":"Reply","delay_ms":300}\n')
        db = root / "db"
        env = dict(os.environ, ADA_DB=str(db), ADA_MOCK_SCRIPT=str(mock), ADA_OFFLINE="1",
                   XDG_CONFIG_HOME=str(root / "config"), XDG_DATA_HOME=str(root / "data"),
                   XDG_CACHE_HOME=str(root / "cache"), ADA_KEYCHAIN_FILE=str(root / "keychain.json"))
        client = Client(binary, root, env, 2)
        try:
            store = sqlite3.connect(db)
            try:
                store.execute("BEGIN IMMEDIATE")
                client.prompt("first", "one prompt", key="first-turn")
                client.prompt("retry", "one prompt", key="first-turn")
                client.prompt("held", "discard this queued turn")
                client.send("$/cancel_request", {"requestId": "retry"})
                client.send("session/cancel", client.params)
                time.sleep(0.25)
            finally:
                store.close()

            saved = client.reply("first")["result"]
            assert client.reply("retry")["result"] == saved
            held = client.reply("held")
            assert held["error"]["code"] == -32800
            assert client.user_prompts() == ["one prompt"]
            print("ACP v2 acknowledges retries of an admitted prompt before processing cancellation")
        finally:
            client.close()


def report_client(binary, version, root, script):
    (root / ".ada").mkdir()
    (root / ".ada/config.json").write_text('{"titles":false,"permission_mode":"yolo"}')
    mock, record = root / "mock.jsonl", root / "requests.jsonl"
    mock.write_text("\n".join(script) + "\n")
    env = dict(os.environ, ADA_DB=str(root / "db"), ADA_MOCK_SCRIPT=str(mock), ADA_OFFLINE="1",
               ADA_MOCK_RECORD=str(record), XDG_CONFIG_HOME=str(root / "config"),
               XDG_DATA_HOME=str(root / "data"), XDG_CACHE_HOME=str(root / "cache"),
               ADA_KEYCHAIN_FILE=str(root / "keychain.json"))
    return Client(binary, root, env, version, capabilities={"subagents": {}}), record


def run_held_prompt_with_report(binary, version):
    with tempfile.TemporaryDirectory(prefix="ada-acp-held-report-") as temp:
        client, record = report_client(binary, version, Path(temp).resolve(), (
            '{"tool":"agent","input":{"task":"Check the fixture.","background":true}}',
            '{"agent":"general","text":"Child done.","delay_ms":100}',
            '{"text":"First done.","delay_ms":500}',
            '{"text":"Second done."}',
            '{"text":"Unexpected extra response."}',
        ))
        sid = client.params["sessionId"]
        try:
            client.prompt("first", "Start the background check.")
            client.until(lambda msg: msg.get("params", {}).get("sessionId") == sid
                         and msg["params"]["update"].get("content") == {"type": "text", "text": "First done."})
            client.prompt("queued", "Review the queued prompt.")
            queued = client.reply("queued")
            assert "result" in queued, queued
            if version == 2:
                client.until(lambda msg: msg.get("params", {}).get("sessionId") == sid
                             and msg["params"]["update"].get("state") == "idle",
                             client.messages.index(queued) + 1)
            requests = record.read_text().splitlines()
            assert len(requests) == 4, f"expected four requests, got {len(requests)}"
            assert "<agent-report " in requests[-1] and "Review the queued prompt." in requests[-1]
            assert "Child done." in requests[-1]
            print(f"ACP v{version} delivers background reports in the next held prompt")
        finally:
            client.close()


def run_cancel_report(binary, version):
    with tempfile.TemporaryDirectory(prefix="ada-acp-cancel-report-") as temp:
        client, record = report_client(binary, version, Path(temp).resolve(), (
            '{"tool":"agent","input":{"task":"Check the fixture.","background":true}}',
            '{"text":"Parent done."}',
            '{"agent":"general","text":"Child done.","delay_ms":100}',
            '{"text":"Auto report.","tool":"read","input":{"path":"fixture.txt"},"delay_ms":500}',
            '{"text":"Resumed."}',
        ))
        sid = client.params["sessionId"]

        def update(msg):
            params = msg.get("params", {})
            return params["update"] if params.get("sessionId") == sid else {}

        try:
            client.prompt("first", "Start the background check.")
            client.reply("first")
            client.until(lambda msg: update(msg).get("content") == {"type": "text", "text": "Auto report."})
            start = len(client.messages)
            client.prompt("discard", "Do not start this prompt.")
            client.send("session/cancel", client.params)
            discarded = client.reply("discard")
            if version == 1:
                assert discarded["result"] == {"stopReason": "cancelled"}, discarded
                client.until(lambda msg: update(msg).get("sessionUpdate") == "usage_update", start)
            else:
                assert discarded["error"]["code"] == -32800, discarded
                client.until(lambda msg: update(msg).get("stopReason") == "cancelled", start)
            client.prompt("next", "Continue after cancellation.")
            following = client.reply("next")
            if version == 1:
                assert following["result"] == {"stopReason": "end_turn"}, following
            else:
                assert following["result"]["messageId"], following
                client.until(lambda msg: update(msg).get("stopReason") == "end_turn",
                             client.messages.index(following) + 1)
            requests = record.read_text().splitlines()
            assert len(requests) == 5, f"expected five requests, got {len(requests)}"
            assert all("Do not start this prompt." not in request for request in requests)
            assert "not executed: the turn was cancelled" in requests[-1]
            assert "Continue after cancellation." in requests[-1]
            print(f"ACP v{version} cancels automatic reports and continues the session")
        finally:
            client.close()


def run_resume_children(binary, version):
    with tempfile.TemporaryDirectory(prefix="ada-acp-resume-") as temp:
        root = Path(temp).resolve()
        (root / ".ada").mkdir()
        (root / ".ada/config.json").write_text('{"titles":false,"permission_mode":"ask","subagent_max_parallel":1}')
        mock = root / "mock.jsonl"
        mock.write_text('\n'.join((
            '{"tools":[{"name":"agent","input":{"description":"First job","task":"Work in the background.","background":true}},'
            '{"name":"agent","input":{"description":"Second job","task":"Work in the background.","background":true}}]}',
            '{"text":"Both jobs submitted."}',
            '{"agent":"general","tool":"write","input":{"path":"example.txt","content":"example"}}',
            '{"agent":"general","text":"Child done."}',
            '{"text":"First report received."}',
            '{"text":"Second report received."}',
        )) + '\n')
        env = dict(os.environ, ADA_DB=str(root / "db"), ADA_MOCK_SCRIPT=str(mock), ADA_OFFLINE="1",
                   XDG_CONFIG_HOME=str(root / "config"), XDG_DATA_HOME=str(root / "data"),
                   XDG_CACHE_HOME=str(root / "cache"), ADA_KEYCHAIN_FILE=str(root / "keychain.json"))
        client = Client(binary, root, env, version, capabilities={"subagents": {}})
        sid = client.params["sessionId"]
        try:
            client.prompt("parent", "Start both jobs.")
            client.until(lambda msg: msg.get("method") == "session/request_permission")
            assert "result" in client.reply("parent")
            if version == 2:
                def parent_idle(msg):
                    params = msg.get("params", {})
                    update = params.get("update", {})
                    return params.get("sessionId") == sid and update.get("sessionUpdate") == "state_update" and update.get("state") == "idle"

                client.until(parent_idle)
            live = [msg["params"]["update"] for msg in client.messages
                    if msg.get("method") == "session/update" and msg["params"]["sessionId"] == sid]
            first, = [u["sessionId"] for u in live if u["sessionUpdate"] == "subagent_update"]
            results = [u for u in live if u["sessionUpdate"] == "tool_call_update" and u.get("status") == "completed"]
            assert len(results) == 2, results
            assert [[item["sessionId"] for item in u["content"] if item["type"] == "session"]
                    for u in results] == [[first], []], results
            queued_tool = results[1]["toolCallId"]
            start = len(client.messages)
            client.send("session/resume", client.params, "resume")
            assert "result" in client.reply("resume")
            resumed = {}
            for msg in client.messages[start:]:
                params = msg.get("params", {})
                update = params.get("update", {})
                if params.get("sessionId") == sid and update.get("sessionUpdate") == "subagent_update":
                    resumed[update["title"]] = update
            assert {name: u["state"]["state"] for name, u in resumed.items()} == {
                "First job": "running", "Second job": "running"}, resumed
            print(f"ACP v{version} resumes running and queued children")
            second = resumed["Second job"]["sessionId"]
            start = len(client.messages)
            if version == 1:
                client.send("session/load", client.params, "replay")
            else:
                client.send("session/resume", dict(client.params, replayFrom={"type": "start"}), "replay")
            assert "result" in client.reply("replay")
            replayed = [msg["params"]["update"] for msg in client.messages[start:]
                        if msg.get("method") == "session/update" and msg["params"]["sessionId"] == sid]
            replayed_result = next(u for u in replayed if u.get("toolCallId") == queued_tool and
                                   u.get("status") == "completed")
            assert {"type": "session", "sessionId": second} in replayed_result["content"], replayed_result

            start = len(client.messages)
            client.send("session/cancel", {"sessionId": second})
            client.send("session/cancel", {"sessionId": first})

            def parent_update(predicate):
                return client.until(lambda m: m.get("method") == "session/update" and
                                    m["params"]["sessionId"] == sid and predicate(m["params"]["update"]), start)

            def child_state(child, state):
                return parent_update(lambda u: u["sessionUpdate"] == "subagent_update" and
                                     u["sessionId"] == child and u["state"]["state"] == state)

            cancelled = child_state(first, "idle")
            assert cancelled["params"]["update"]["state"]["stopReason"] == "cancelled", cancelled
            started = child_state(second, "running")
            linked = parent_update(lambda u: u["sessionUpdate"] == "tool_call_update" and
                                   u["toolCallId"] == queued_tool and u.get("content") ==
                                   [{"type": "session", "sessionId": second}])
            assert client.messages.index(started) < client.messages.index(linked)
            finished = child_state(second, "idle")
            assert finished["params"]["update"]["state"]["stopReason"] == "end_turn", finished
            assert not (root / "example.txt").exists()
            print(f"ACP v{version} links queued children after announcing their start")
        finally:
            client.close()


def run_durability(binary):
    with tempfile.TemporaryDirectory(prefix="ada-acp-durable-") as temp:
        root = Path(temp).resolve()
        (root / ".ada").mkdir()
        (root / ".ada/config.json").write_text(json.dumps({
            "titles": False, "permission_mode": "ask",
            "hooks": {"user_prompt": [{"command": "printf 'fixture context'"}]},
        }))
        mock = root / "mock.jsonl"
        mock.write_text('{"text":"answer recorded"}\n')
        db = root / "db"
        env = dict(os.environ, ADA_DB=str(db), ADA_MOCK_SCRIPT=str(mock), ADA_OFFLINE="1",
                   XDG_CONFIG_HOME=str(root / "config"), XDG_DATA_HOME=str(root / "data"),
                   XDG_CACHE_HOME=str(root / "cache"), ADA_KEYCHAIN_FILE=str(root / "keychain.json"))
        client = Client(binary, root, env, 2)
        sid = client.params["sessionId"]
        try:
            client.prompt("first", "persisted before disconnect", key="acknowledged")
            message_id = client.reply("first")["result"]["messageId"]
            with sqlite3.connect(db) as store:
                assert store.execute("SELECT id FROM events WHERE kind='user' AND session_id=?", (sid,)).fetchall() == [(message_id,)]
        finally:
            client.proc.kill()
            client.proc.wait(timeout=5)
            client.proc.stdin.close()

        client = Client(binary, root, env, 2, resume=sid)
        try:
            replay = client.until(lambda msg: msg.get("params", {}).get("update", {}).get("sessionUpdate") == "user_message")
            assert replay["params"]["update"]["messageId"] == message_id
            reconnect_id = 9223372036854775807
            client.prompt(reconnect_id, "persisted before disconnect", key="acknowledged")
            assert client.reply(reconnect_id)["result"]["messageId"] == message_id

            with sqlite3.connect(db) as store:
                store.execute("""CREATE TRIGGER reject_user_event BEFORE INSERT ON events
                                  WHEN NEW.kind='user'
                                  BEGIN SELECT RAISE(ABORT, 'fixture rejects the insert'); END""")
            client.prompt("reject", "retry this write", key="retryable-key")
            assert client.reply("reject")["error"]["code"] == -32603
            with sqlite3.connect(db) as store:
                store.execute("DROP TRIGGER reject_user_event")
            client.prompt("retry", "retry this write", key="retryable-key")
            assert client.reply("retry")["result"]["messageId"] != message_id
            with sqlite3.connect(db) as store:
                prompts = store.execute(
                    "SELECT json_extract(payload, '$.text') FROM events WHERE kind='user' AND session_id=? ORDER BY ts_ns,id",
                    (sid,),
                ).fetchall()
            assert prompts == [("persisted before disconnect",), ("retry this write",)]
            print("ACP v2 acknowledges only saved prompts and permits retries after a storage failure")
        finally:
            client.close()


def run_symlink_approval(binary, version):
    with tempfile.TemporaryDirectory(prefix="ada-acp-symlink-") as temp:
        root = Path(temp).resolve()
        project = root / "project"
        project.mkdir()
        workspace = root / "workspace-link"
        workspace.symlink_to(project, target_is_directory=True)
        config = project / ".ada"
        config.mkdir()
        (config / "config.json").write_text('{"titles":false,"permission_mode":"ask"}')
        mock = root / "mock.jsonl"
        mock.write_text('{"tool":"write","input":{"path":"note.txt","content":"fixture\\n"}}\n'
                        '{"text":"Saved."}\n')
        env = dict(os.environ, ADA_DB=str(root / "db"), ADA_MOCK_SCRIPT=str(mock), ADA_OFFLINE="1",
                   XDG_CONFIG_HOME=str(root / "config"), XDG_DATA_HOME=str(root / "data"),
                   XDG_CACHE_HOME=str(root / "cache"), ADA_KEYCHAIN_FILE=str(root / "keychain.json"))
        client = Client(binary, workspace, env, version)
        target = project / "note.txt"
        try:
            start = len(client.messages)
            client.prompt("write", "Write the fixture note.")
            ask = client.until(lambda msg: msg.get("method") == "session/request_permission", start)
            params = ask["params"]
            if version == 1:
                preview = next(msg["params"]["update"] for msg in client.messages[start:]
                               if msg.get("params", {}).get("update", {}).get("status") == "pending")
            else:
                preview = params["subject"]["toolCall"]
            assert preview["title"] == f"write {target}", preview
            assert f"+++ b/{target}\n" in preview["content"][0]["content"]["text"], preview
            always = next(option for option in params["options"] if option["optionId"] == "always")
            assert always["name"] == f"Always allow edit({project}/**)", always
            client.write({"jsonrpc": "2.0", "id": ask["id"], "result": {
                "outcome": {"outcome": "selected", "optionId": "allow"},
            }})
            reply = client.reply("write")
            assert "result" in reply, reply
            if version == 2:
                client.until(lambda msg: msg.get("params", {}).get("update", {}).get("state") == "idle", start)
            assert target.read_text() == "fixture\n"
            print(f"ACP v{version} previews the resolved write target for a symlink workspace")
        finally:
            client.close()


if __name__ == "__main__":
    for protocol in (1, 2):
        for case in ("fifo", "cancel", "close"):
            run(sys.argv[1], protocol, case)
        for action in ("cancel", "close"):
            run_stop_on_start(sys.argv[1], protocol, action)
        run_held_prompt_with_report(sys.argv[1], protocol)
        run_cancel_report(sys.argv[1], protocol)
        run_resume_children(sys.argv[1], protocol)
        run_symlink_approval(sys.argv[1], protocol)
    run_durability(sys.argv[1])
    run_retry_during_admission(sys.argv[1])

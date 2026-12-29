"""Kill only the fixture process, then resume its saved session from another process."""

import json
import os
import sqlite3
import subprocess
import sys
import tempfile
import time
from contextlib import closing
from pathlib import Path
from threading import Timer


def exercise(binary, root, complete):
    database = root / "ada.db"
    script = root / "script.jsonl"
    home = root / "home"
    home.mkdir()
    env = {k: v for k, v in os.environ.items() if not k.startswith("ADA_")}
    env.update(HOME=str(home), USERPROFILE=str(home), XDG_CONFIG_HOME=str(home),
               XDG_DATA_HOME=str(home), XDG_CACHE_HOME=str(home), ADA_OFFLINE="1",
               ADA_NO_UPDATE="1", ADA_MOCK_SCRIPT=str(script), ADA_DB=str(database),
               ADA_KEYCHAIN_FILE=str(home / "keys"))

    def run(*args, stdin=""):
        return subprocess.run([binary, *args], env=env, cwd=root, input=stdin, encoding="utf-8",
                              check=True, capture_output=True, timeout=10)

    def live():
        return json.loads(run("sessions", "--live", "--json").stdout)

    answer = "child answer" + "x" * 25000
    steps = [
        {"tool": "agent", "input": {"description": "test interruption", "task": "count", "background": True}},
        {"text": "late parent reply", "delay_ms": 30000},
        {"agent": "general", "text": answer, "delay_ms": 200 if complete else 30000},
    ]
    script.write_text("".join(json.dumps(step) + "\n" for step in steps), encoding="utf-8")
    with subprocess.Popen([binary, "--yolo", "-p", "start", "--output-format", "stream-json"],
                          env=env, cwd=root, stdout=subprocess.PIPE) as process:
        timeout = Timer(10, process.kill)
        timeout.start()
        try:
            if complete:
                # Terminate on the public event, without waiting for a database write.
                for event in map(json.loads, process.stdout):
                    if event["type"] == "agent_end":
                        sid = event["parent_session_id"]
                        break
                else:
                    raise AssertionError("child never announced completion")
            else:
                while process.poll() is None:
                    active = [r for r in live() if r["pid"] == process.pid and r["state"] == "running"]
                    if len(active) == 2:
                        sid = next(r["id"] for r in active if not r.get("parent"))
                        break
                    time.sleep(.03)
                else:
                    raise AssertionError("parent and child never ran together")
        finally:
            timeout.cancel()
            process.kill()
            process.wait(timeout=5)
    assert live() == []
    script.write_text('{"text":"continued"}\n', encoding="utf-8")
    messages = [
        {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": 2}},
        {"jsonrpc": "2.0", "id": 2, "method": "session/resume", "params": {"sessionId": sid}},
    ]
    output = run("acp", stdin="".join(json.dumps(m) + "\n" for m in messages)).stdout
    frame = next(msg for msg in map(json.loads, output.splitlines()) if msg.get("id") == 2)
    assert frame["result"]["_meta"]["interrupted"], frame
    record = root / "requests.jsonl"
    env["ADA_MOCK_RECORD"] = str(record)
    for attempt in range(2):
        resumed = run("-s", sid, "-p", "continue", "--output-format", "json")
        assert ("previous turn was interrupted" in resumed.stderr) == (attempt == 0)
        assert json.loads(resumed.stdout)["result"] == "continued"
    history = json.loads(run("checkpoint", "export", sid).stdout)
    reports = [event["payload"] for event in history["events"] if event["kind"] == "agent_report"]
    assert len(reports) == 1, reports
    assert reports[0]["status"] == ("end_turn" if complete else "interrupted"), reports
    if complete:
        assert reports[0]["report"] == answer
        rows = record.read_text().splitlines()
        assert len(rows) == 2
        for row in rows:
            blocks = [b["text"] for m in json.loads(row)["messages"] for b in m["content"]
                      if b.get("text", "").startswith("<agent-report ")]
            assert len(blocks) == 1 and 4 * 1024 < len(blocks[0].encode()) <= 8 * 1024
            assert "child answer" in blocks[0] and "history_search id=" in blocks[0]
    assert len(history["children"]) == 1
    assert not live()
    assert not list((root / "ada.db.runs").glob("run_*"))
    with closing(sqlite3.connect(database)) as conn:
        assert not conn.execute("SELECT 1 FROM ada_activity").fetchone()


if __name__ == "__main__":
    for complete in (True, False):
        with tempfile.TemporaryDirectory() as directory:
            exercise(Path(sys.argv[1]).resolve(), Path(directory), complete)

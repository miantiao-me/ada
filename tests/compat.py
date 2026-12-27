"""Offline round trips between two real Ada executables."""

import hashlib
from contextlib import closing
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
from tempfile import TemporaryDirectory


def exercise(root, writer, reader):
    root.mkdir()
    home = root / "home"
    home.mkdir()
    script = root / "model.jsonl"
    database = root / "original.db"
    env = {key: value for key, value in os.environ.items() if not key.startswith("ADA_")}
    env.update(HOME=str(home), USERPROFILE=str(home), XDG_CONFIG_HOME=str(home),
               XDG_CACHE_HOME=str(home), XDG_DATA_HOME=str(home),
               ADA_KEYCHAIN_FILE=str(home / "keys"), ADA_MOCK_SCRIPT=str(script),
               ADA_NO_UPDATE="1", ADA_OFFLINE="1")
    script.write_text('{"text":"ok"}\n', encoding="utf-8")

    def run(binary, *args, db=database):
        result = subprocess.run([binary, "--db", db, *args], cwd=root, env=env,
                                capture_output=True, encoding="utf-8", timeout=30)
        assert result.returncode == 0, (binary, args, result.stdout, result.stderr)
        return result.stdout

    def prompt(binary, text, steps, *args, db=database):
        script.write_text("".join(json.dumps(step) + "\n" for step in steps), encoding="utf-8")
        return json.loads(run(binary, "--output-format", "json", "-p", text, *args, db=db))

    def export(binary, db=database):
        return json.loads(run(binary, "checkpoint", "export", sid, db=db))

    result = prompt(writer, "delegate", [
        {"tool": "agent", "input": {"description": "inspect a fixture", "task": "Inspect."}},
        {"agent": "general", "text": "child result"},
        {"text": "first result"},
    ], "--yolo")
    sid = result["session_id"]
    snapshot = export(writer)
    assert snapshot["children"], snapshot.keys()
    head = snapshot["session"]["head"]
    prompt(writer, "old branch", [{"text": "old answer"}], "-s", sid)
    run(writer, "rewind", head, "-s", sid, "--no-files")
    prompt(writer, "new branch", [{"text": "new answer"}], "-s", sid)
    prompt(writer, "/compact", [{"text": "retained summary"}], "-s", sid)
    original = export(writer)
    assert any(e["kind"] == "compaction" for e in original["events"])
    assert export(reader) == original, "opening the database changed checkpoint data"
    checkpoint = root / "portable.json"
    checkpoint.write_text(json.dumps(original), encoding="utf-8")
    copy = root / "copy.db"
    run(reader, "checkpoint", "import", checkpoint, db=copy)
    imported = export(reader, copy)
    assert imported["session"]["head"] == original["session"]["head"]
    # Portable imports assign local creation times to the parent and its children.
    for checkpoint_doc in (imported, original):
        for part in [checkpoint_doc, *checkpoint_doc["children"]]:
            del part["session"]["created_ns"]
    assert imported["children"] == original["children"]
    assert imported["events"] == original["events"]
    for db in (database, copy):
        result = prompt(reader, "resume", [{"text": "continued"}], "-s", sid, db=db)
        assert result["session_id"] == sid and result["result"] == "continued"
        assert export(writer, db)["session"]["head"] != original["session"]["head"]
        with closing(sqlite3.connect(db)) as conn:
            assert conn.execute("PRAGMA integrity_check").fetchone() == ("ok",)
            assert not conn.execute("PRAGMA foreign_key_check").fetchall()
            if db == database:
                assert conn.execute("SELECT count(*) FROM events WHERE parent_id=?", (head,)).fetchone()[0] >= 2
    print(writer, "->", reader, "passed")


if __name__ == "__main__":
    new, old = (Path(arg).resolve(strict=True) for arg in sys.argv[1:3])
    if len(sys.argv) == 4:
        checksums = Path(sys.argv[3]).read_text(encoding="utf-8").splitlines()
        expected = {name: digest for digest, name in (line.split() for line in checksums)}
        assert hashlib.sha256(old.read_bytes()).hexdigest() == expected[old.name]
    with TemporaryDirectory() as temp:
        exercise(Path(temp) / "upgrade", old, new)
        exercise(Path(temp) / "rollback", new, old)

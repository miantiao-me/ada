"""Check execution hooks and existing child sessions through Codemode."""

import json
import os
import subprocess
import sys
from pathlib import Path

program, scratch = sys.argv[1:]
root = Path(scratch)
root.mkdir()
config = root / "config" / "ada"
config.mkdir(parents=True)
(config / "config.json").write_text(json.dumps({
    "titles": False,
    "permissions": {"deny": ["write(denied.txt)", "tool_search", "bash_output", "bash_kill"]},
}))
(root / "sample.txt").write_text("fixture content\n")
(root / "hooks.js").write_text("""
ada.on("before_tool", ({name, input}) => {
  if (name === "write" && input.path === "blocked.txt") return {deny: "fixture blocked before execution"};
});
ada.on("after_tool", ({name}) => {
  if (name !== "codemode") return {append: "fixture after " + name};
});
""")
env = {
    "PATH": os.environ["PATH"],
    "XDG_CONFIG_HOME": str(config.parent),
    "XDG_DATA_HOME": str(root / "data"),
    "XDG_CACHE_HOME": str(root / "cache"),
    "ADA_KEYCHAIN_FILE": str(root / "keychain.json"),
    "ADA_MOCK_SCRIPT": str(root / "mock.jsonl"),
    "ADA_DB": str(root / "sessions.sqlite"),
    "ADA_OFFLINE": "1",
}


def run(rows, *args):
    (root / "mock.jsonl").write_text("\n".join(map(json.dumps, rows)))
    result = subprocess.run(
        [program, "--yolo", "-m", "anthropic/claude-opus-5-5",
         "-p", "Codemode lifecycle", "--output-format", "stream-json", *args],
        env=env, cwd=root, capture_output=True, text=True, timeout=12, check=False,
    )
    assert result.returncode == 0, result.stderr + result.stdout
    return [json.loads(line) for line in result.stdout.splitlines()]


def codemode(code):
    return {"tool": "codemode", "input": {"code": code}}


def codemode_results(events):
    return [event["text"] for event in events
            if event["type"] == "tool_result" and "[codemode:" in event.get("text", "")]


cases = [
    ("write", {"path": "blocked.txt", "content": "fixture"}, False, "blocked by hook policy"),
    ("write", {"path": "denied.txt", "content": "fixture"}, False, "permission"),
    ("read", {"path": "sample.txt"}, True, "fixture content"),
    ("read", {"path": "missing.txt"}, True, "missing.txt"),
    ("unregistered_fixture", {}, False, "unknown tool"),
    ("tool_search", {"query": "web"}, False, "permission"),
    ("bash_output", {"id": "fixture"}, False, "permission"),
    ("bash_kill", {"id": "fixture"}, False, "permission"),
]
scripts = [
    codemode(f"try {{ return await tools.call({json.dumps(name)}, {json.dumps(value)}); }} "
             "catch (error) { return error.message; }")
    for name, value, _, _ in cases
]
events = run([*scripts, {"text": "Checked dispatch hooks."}], "--plugin", "hooks.js")
for result, (name, _, after, expected) in zip(codemode_results(events), cases, strict=True):
    assert expected in result and (("fixture after " + name) in result) == after, result
assert all(not (root / path).exists() for path in ("blocked.txt", "denied.txt"))
print("after_tool observed only dispatched calls")

events = run([
    {"tool": "agent", "input": {"task": "Start an initial child"}},
    {"agent": "general", "text": "Initial child answered."},
    {"text": "Parent finished."},
])
child = next(event["session_id"] for event in events if event["type"] == "agent_start")
parent = events[-1]["session_id"]
events = run([
    codemode(f'return await tools.agent({{to:{json.dumps(child)},task:"Continue the existing child"}});'),
    {"agent": "general", "text": "Child follow-up answered."},
    codemode('try { await tools.agent({task:"Must be rejected"}); } catch (error) { return error.message; }'),
    {"text": "Checked follow-up."},
], "-s", parent)
follow, spawn = codemode_results(events)
assert "Child follow-up answered." in follow and "[agent general" in follow, follow
assert "not from codemode" in spawn, spawn
print("Codemode followed an existing child and rejected a new spawn")

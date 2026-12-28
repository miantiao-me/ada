"""Compare hook previews, rejections and tool restrictions through the CLI."""

import json
import os
import subprocess
import sys
from pathlib import Path

program, scratch = sys.argv[1:]
root = Path(scratch)
config = root / "config" / "ada"
config.mkdir(parents=True)
(config / "config.json").write_text(json.dumps({"titles": False, "hooks": {
    "before_tool": [{"matcher": "write", "command": "python3 capture.py before"}],
    "after_tool": [{"matcher": "long_fixture", "command": "python3 capture.py after"}],
}}))
(root / "capture.py").write_text("""
import json
import sys
from pathlib import Path

payload = json.load(sys.stdin)
Path(sys.argv[1] + ".json").write_text(json.dumps(payload))
""")
(root / "hooks.js").write_text("""
ada.registerTool({name: "long_fixture"}, () => "HEAD" + "界".repeat(40000) + "TAIL");
ada.registerAgent({name: "limited", description: "Fixture agent", tools: ["read"]});
ada.on("before_tool", ({name, input, agent}) => {
  if (name === "read" && input.path === "throw.txt") throw Error("fixture callback failed");
  if (name === "read" && input.path === "deny.txt") return {deny: "fixture denied"};
  if (name === "write" && agent === "limited") ada.log("limited before_tool reached");
});
""")
(root / "after.js").write_text("""
ada.on("after_tool", ({name, content}) => {
  if (name === "long_fixture") ada.log("preview", content.length, content.includes("bytes elided"));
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
        [program, "--yolo", "-m", "anthropic/claude-opus-5-5", "--plugin", "hooks.js",
         "-p", "Tool hook fixture", "--output-format", "stream-json", *args],
        env=env, cwd=root, capture_output=True, text=True, timeout=12, check=False,
    )
    assert result.returncode == 0, result.stderr + result.stdout
    return [json.loads(line) for line in result.stdout.splitlines()]


def tool_result(events):
    return [event["text"] for event in events if event["type"] == "tool_result"]


steps = [{"tool": "long_fixture", "input": {}}, {"text": "Done."}]
full = "HEAD" + "界" * 40000 + "TAIL"
preview = full[:14566] + "\n\n[... 54474 bytes elided ...]\n\n" + full[-7284:]
for extra in ((), ("--plugin", "after.js")):
    events = run(steps, *extra)
    assert json.loads((root / "after.json").read_text())["content"] == preview
    if extra:
        assert any("preview 21882 true" in e.get("text", "") for e in events)
    notice, = tool_result(events)
    expected = preview if extra else full
    assert f"The output above is {len(expected.encode())} bytes" in notice, notice[-600:]
    directory = root / "data" / "ada" / "tool-output" / events[-1]["session_id"]
    output, = directory.glob("*.txt")
    assert output.read_text() == expected

events = run([
    {"tool": "read", "input": {"path": "throw.txt"}},
    {"tool": "read", "input": {"path": "deny.txt"}},
    {"tool": "agent", "input": {"profile": "limited", "task": "Request a restricted write"}},
    {"agent": "limited", "tool": "write", "input": {"path": "restricted.txt", "content": "fixture"}},
    {"agent": "limited", "text": "Child finished."},
    {"text": "Done."},
])
assert tool_result(events)[:3] == [
    "permission denied: before_tool hook failed: Error: fixture callback failed",
    "permission denied: blocked by hook policy: fixture denied",
    '"write" is not available to the limited agent',
], tool_result(events)
assert json.loads((root / "before.json").read_text())["agent"] == "limited"
assert any("limited before_tool reached" in e.get("text", "") for e in events)
assert not (root / "restricted.txt").exists()
print("tool hook previews and rejections match the reference")

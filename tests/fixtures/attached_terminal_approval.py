"""Approve through an attached terminal even without a controlling terminal."""

import base64
import errno
import fcntl
import hashlib
import http.server
import json
import os
import pty
import re
import select
import shlex
import signal
import struct
import subprocess
import sys
import termios
import threading
import time
from contextlib import contextmanager
from pathlib import Path


def wait_for(master, display, predicate):
    deadline = time.monotonic() + 5
    while not predicate() and time.monotonic() < deadline:
        if not select.select([master], [], [], 0.1)[0]:
            continue
        try:
            chunk = os.read(master, 65536)
        except OSError as error:
            if error.errno != errno.EIO:
                raise
            break
        if not chunk:
            break
        display.extend(chunk)


def wait_for_guidance(master, display, note):
    wait_for(master, display, lambda: note in display.partition(b"[next model call]")[2])
    assert note in display.partition(b"[next model call]")[2], display


def reports(display, pid):
    assert token.encode() not in display
    commands = []
    for body, mac in re.findall(rb"\x1b\]7577;([^\x1b]+):mac=([0-9a-f]+)\x1b\\", display):
        assert hashlib.sha256(body + b":" + token.encode()).hexdigest().encode() == mac
        fields = dict(pair.split("=", 1) for pair in body.decode().split(":"))
        assert int(fields["pid"]) == pid and abs(time.time() - int(fields["time"])) < 60
        if "clear" in fields:
            assert fields["clear"] == "1" and "argv" not in fields
            commands.append(None)
        else:
            assert Path(base64.b64decode(fields["cwd"]).decode()) == Path.cwd()
            commands.append([base64.b64decode(arg).decode() for arg in fields["argv"].split(",")])
    return commands


program = sys.argv[1]
marker = "› ".encode()
token = "dummy-token-replace-me"
os.environ.update(TERM="xterm-256color", OSC7577_TOKEN=token)
target = Path("terminal-note.txt")
for args, decision in ((["-p", "Write a note."], b"y"), ([], b"n")):
    target.unlink(missing_ok=True)
    master, slave = pty.openpty()
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 24, 100, 0, 0))
    try:
        with subprocess.Popen(
            [program, "--no-save", *(args or ["-i"])], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
            stderr=slave, start_new_session=True,
        ) as process:
            os.close(slave)
            slave = None
            try:
                if not args:
                    process.stdin.write(b"Write a note.\n/exit\n")
                    process.stdin.flush()
                display = bytearray()
                wait_for(master, display, lambda display=display: b"Allow write?" in display)
                assert b"Allow write?" in display, display.decode(errors="replace")
                assert b"\x1b]7501;state=blocked:kind=permission:app=ada\x1b\\" in display, display
                assert not target.exists()
                os.write(master, decision + b"\n")
                wait_for(master, display, lambda: process.poll() is not None)
                stdout, _ = process.communicate(timeout=5)
                assert process.returncode == 0 and stdout == b"Fixture reply.\n", stdout
                assert b"\x1b]7577;" not in display
                assert b"\x1b]7501;state=done:app=ada\x1b\\" in display, display
                if decision == b"y":
                    assert target.read_text() == "fixture note"
                else:
                    assert not target.exists()
            finally:
                if process.poll() is None:
                    process.kill()
    finally:
        os.close(master)
        if slave is not None:
            os.close(slave)

# Even an attached TTY must not take over a structured output request.
for fmt in ("json", "stream-json"):
    master, slave = pty.openpty()
    try:
        result = subprocess.run(
            [program, "--no-save", "-p", "Write a note.", "--output-format", fmt],
            stdin=slave, stderr=slave, stdout=subprocess.PIPE, timeout=5, check=True,
        )
        events = [json.loads(line) for line in result.stdout.splitlines()]
        assert events[-1]["result"] == "Fixture reply." and not target.exists(), events
        if select.select([master], [], [], 0)[0]:
            assert b"\x1b]75" not in os.read(master, 65536)
    finally:
        os.close(master)
        os.close(slave)

# A terminal on stdin alone must not wait for an invisible prompt.
master, slave = pty.openpty()
try:
    result = subprocess.run(
        [program, "--no-save", "-p", "Write a note."],
        stdin=slave, capture_output=True, timeout=5, check=True,
    )
    assert b"Allow write?" not in result.stderr and not target.exists(), result.stderr
finally:
    os.close(master)
    os.close(slave)

# When every stream is a TTY, Ada still accepts plain lines.
master, slave = pty.openpty()
try:
    with subprocess.Popen([program, "--no-save"], stdin=slave, stdout=slave, stderr=slave) as process:
        os.close(slave)
        try:
            os.write(master, b"/help\n/exit\n")
            display = bytearray()
            wait_for(master, display, lambda: process.poll() is not None)
            assert process.wait(timeout=3) == 0
            assert b"/resume" in display and b"\x1b[?1049h" not in display, display
        finally:
            if process.poll() is None:
                process.kill()
finally:
    os.close(master)

# Edit wide characters before submitting, then resume the saved session.
master, slave = pty.openpty()
try:
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 24, 100, 0, 0))
    db = Path("terminal session.db").resolve()
    record = Path("terminal-request.jsonl").resolve()
    script = Path("terminal-question.jsonl").resolve()
    script.write_text('{"tool":"ask_user","input":{"question":"Which city?"}}\n{"text":"Fixture reply."}\n')
    env = dict(os.environ, ADA_MOCK_RECORD=str(record), ADA_MOCK_SCRIPT=str(script))
    with subprocess.Popen(
        [program, "--db", str(db), "--read-only"], stdin=slave, stdout=slave, stderr=slave, env=env,
    ) as process:
        os.close(slave)
        try:
            display = bytearray()
            wait_for(master, display, lambda: marker in display)
            assert marker in display, display
            assert b"\x1b]7501;state=idle:app=ada\x1b\\" in display and b"\x1b]7577;" not in display
            display.clear()
            # Backspace a combining accent, then move past and delete a whole ZWJ emoji.
            os.write(master, "测你哈\x7f\x7fe\u0301\x7f👩‍💻\x1b[D试\x1b[3~\r".encode())
            wait_for(master, display, lambda: b"> " in display.split(b"Which city?")[-1] and b"Which city?" in display)
            assert b"Which city?" in display, display
            os.write(master, "北京\x7f\x7f上海\r".encode())
            wait_for(master, display, lambda: b"Fixture reply." in display and marker in display.split(b"Fixture reply.")[-1])
            assert b"Fixture reply." in display, display
            assert display.count(b"Which city?") == 1, display
            assert b"ask_user" not in display and b'"answers"' not in display, display
            assert display.split(b"\r\n", 1)[0].endswith("测试".encode()), display
            request = record.read_text()
            assert "测试" in request and "测你哈" not in request, request
            assert "上海" in request and "北京" not in request, request
            assert "https://ada.agi.li/" in request
            states = re.findall(rb"\x1b\]7501;state=([^\x1b]+):app=ada\x1b\\", display)
            assert states == [b"working", b"blocked:kind=question", b"working", b"done"], display
            [initial] = reports(display, process.pid)
            assert initial[:4] == [str(Path(program).resolve()), "--db", str(db), "-s"]
            assert initial[5:] == ["--mode", "read-only"]

            # Browse without running a command or submitting a second prompt.
            def browse(keys, title, close, expected):
                display.clear()
                os.write(master, keys)
                wait_for(master, display, lambda: title in display)
                assert b"\x1b[?1049h" in display and title in display, display
                os.write(master, close)
                wait_for(master, display, lambda: b"\x1b[?1049l" in display and marker in display.split(b"\x1b[?1049l")[-1])
                assert expected in display.split(b"\x1b[?1049l")[-1], display
                assert b"state=working" not in display and b"state=blocked" not in display, display
                assert record.read_text() == request

            browse(b"draft\x10", b"Commands", b"\x03", b"draft")
            browse(b"\x15\x10", b"Commands", b"status\r", b"/status")
            browse(b"\x15\x07", b"Models", b"\x1b", marker)
            browse(b"\x0e", b"Sessions", b"\r", b"/resume " + initial[4].encode())
            browse(b"\x15\x12", b"History", b"\r\n", "测试".encode())
            assert "上海".encode() not in display
            browse(b"\x0f", b"Last reply", b"/Fixture\rnq", "测试".encode())
            assert b"Fixture reply." in display and b"1 match" in display, display
            os.write(master, b"\x15")
            print("terminal-browser-keeps-draft")
            display.clear()
            process.send_signal(signal.SIGCONT)
            wait_for(master, display, lambda: b"\x1b\\" in display)
            assert reports(display, process.pid) == [initial], display
            for line in ("/fork", "/new", f"/resume {initial[4]}"):
                display.clear()
                os.write(master, b"old-cut\x15" + (line + "\r").encode())
                wait_for(master, display, lambda: marker in display.split(b"state=idle")[-1] and b"state=idle" in display)
                [current] = reports(display, process.pid)
                display.clear()
                os.write(master, b"\x19new-draft")
                wait_for(master, display, lambda: b"new-draft" in display)
                assert b"new-draft" in display and b"old-cut" not in display, display
                os.write(master, b"\x15")
                if line == "/fork":
                    assert current[4] != initial[4]
                elif line == "/new":
                    assert current is None
                else:
                    assert current == initial
            display.clear()
            os.write(master, b"\x03")
            wait_for(master, display, lambda: process.poll() is not None)
            assert process.wait(timeout=3) == 130, display
            assert reports(display, process.pid) == [None], display
            command = shlex.split(display.decode().split("Resume with: ")[-1].splitlines()[0])
            assert command[:4] == [str(Path(program).resolve()), "--db", str(db), "-s"], display
            resumed = subprocess.run(
                [*initial, "-i"], input="/exit\n", capture_output=True, text=True, timeout=5, check=True,
            )
            assert f"resumed {command[4]} " in resumed.stderr, resumed.stderr
            assert "\x1b]75" not in resumed.stdout + resumed.stderr
        finally:
            if process.poll() is None:
                process.kill()
finally:
    os.close(master)

print("decisions-received-from-attached-terminal")
print("structured-output-never-prompts")
print("plain-cli-on-terminal")

# Queue two messages during a reply and keep editing a third one across
# both an approval and a question.
master, slave = pty.openpty()
try:
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 8, 30, 0, 0))
    record = Path("terminal-edits.jsonl").resolve()
    script = Path("terminal-turns.jsonl").resolve()
    script.write_text('\n'.join(json.dumps(step) for step in [
        {"text": "Streaming", "delay_ms": 1000, "tool": "write", "input": {"path": str(target), "content": "never"}},
        {"tool": "ask_user", "input": {"question": "Which reply?"}},
        {"text": "Answered."}, {"text": "First queued"}, {"text": "Next queued"}, {"text": "Draft sent"},
        # The mock returns a complete batch even on cancellation. Leave work
        # pending so the turn has something to cancel before it can finish.
        {"text": "Slow reply", "delay_ms": 10000, "tool": "write", "input": {"path": str(target), "content": "cancelled"}},
        {"text": "Recovered"},
    ]) + '\n')
    env = dict(os.environ, ADA_MOCK_SCRIPT=str(script), ADA_MOCK_RECORD=str(record))
    with subprocess.Popen([program, "--no-save", "--mode", "ask"], stdin=slave, stdout=slave, stderr=slave, env=env) as process:
        try:
            display = bytearray()
            wait_for(master, display, lambda: marker in display)
            assert b"\x1b[>4;2m" in display and b"\x1b[>1u" in display, display
            display.clear()
            # Exactly fill a row with double-width characters. CRLF is one submit.
            first = "测试" * 7
            os.write(master, (first + "\r\n\r").encode())
            wait_for(master, display, lambda: b"Streaming" in display)
            assert b"Streaming" in display and display.count(b"\r\n") == 1, display
            os.write(master, b"y\x1b[13;5u" + "下条\x1b[D一\x1b[27;5;13~草稿\x1b[D".encode())
            wait_for(master, display, lambda: b"[2 queued]" in display and "草稿".encode() in display)
            assert b"[2 queued]" in display and b"Allow write?" not in display, display
            assert b"^[[D" not in display
            wait_for(master, display, lambda: b"Allow write?" in display)
            assert b"Allow write?" in display and not target.exists(), display
            # A pasted encoded Enter must not approve a write or leak text to the draft.
            os.write(master, b"\x1b[200~yes\x1b[13uno\x1b[201~\r")
            wait_for(master, display, lambda: b"Which reply?" in display)
            assert b"Which reply?" in display and not target.exists(), display
            os.write(master, b"\x1b[200~my\r\nchoice\x1b[201~\r")
            wait_for(master, display, lambda: display.count(b"state=done:") == 3 and "草稿".encode() in display.split(b"state=done:")[-1])
            assert display.count(b"state=done:") == 3, display
            assert display.index(b"Answered.") < display.index(b"First queued") < display.index(b"Next queued"), display
            os.write(master, "初\r".encode())
            wait_for(master, display, lambda: display.count(b"state=done:") == 4)
            assert display.count(b"state=done:") == 4 and b"Draft sent" in display, display
            requests = [json.loads(line)["messages"][-1]["content"] for line in record.read_text().splitlines()]
            assert len(requests) == 6 and "my choice" in str(requests[2]), requests
            assert [requests[i][-1]["text"] for i in (0, 3, 4, 5)] == [first, "y", "下一条", "草初稿"], requests
            display.clear()
            os.write(master, b"slow\r")
            wait_for(master, display, lambda: b"Slow reply" in display)
            # This request stays open past wait_for's deadline. Enter must give
            # feedback even if the next model call never starts.
            note = "改用中文".encode()
            os.write(master, note)
            wait_for(master, display, lambda: note in display)
            display.clear()
            os.write(master, b"\r")
            wait_for_guidance(master, display, note)
            os.write(master, b"\x03")
            wait_for(master, display, lambda: b"[cancelled]" in display and marker in display.split(b"[cancelled]")[-1])
            assert b"[cancelled]" in display and b"state=idle:" in display and process.poll() is None, display
            assert b"Allow write?" not in display and b"state=done:" not in display and not target.exists(), display
            os.write(master, b"again\r")
            wait_for(master, display, lambda: b"Recovered" in display and b"state=done:" in display)
            assert b"Recovered" in display and note not in display.split(b"[cancelled]")[-1], display
            os.write(master, b"\x04")
            wait_for(master, display, lambda: b"\x1b[<1u" in display)
            assert process.wait(timeout=3) == 0
            assert b"\x1b[>4m" in display and b"\x1b[<1u" in display, display
            assert termios.tcgetattr(slave)[3] & termios.ECHO
        finally:
            if process.poll() is None:
                process.kill()
finally:
    os.close(master)
    os.close(slave)

print("queued-while-streaming")


@contextmanager
def terminal(*flags, env=None, redirect=None):
    master, slave = pty.openpty()
    try:
        fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 24, 80, 0, 0))
        stdout = subprocess.PIPE if redirect == "stdout" else slave
        stderr = subprocess.PIPE if redirect == "stderr" else slave
        with subprocess.Popen([program, *flags], stdin=slave, stdout=stdout, stderr=stderr, env=env) as proc:
            try:
                data = bytearray()
                wait_for(master, data, lambda: marker in data)
                assert marker in data, data
                data.clear()
                yield proc, master, data
            finally:
                if proc.poll() is None:
                    proc.kill()
    finally:
        os.close(master)
        os.close(slave)


# Redirecting either output must leave the editor on the visible terminal.
for redirect in ("stdout", "stderr"):
    record.unlink(missing_ok=True)
    script.write_text('{"text":"Review this reply."}\n')
    with terminal("--no-save", env=env, redirect=redirect) as (proc, master, display):
        os.write(master, b"\x1b[200~line one\nline two\x1b[201~")
        wait_for(master, display, lambda: b"line two" in display)
        assert b"[2 lines]" in display and not record.exists(), display
        os.write(master, b"\r")
        finished = b"state=done:" if redirect == "stdout" else b"Review this reply."
        wait_for(master, display, lambda finished=finished: finished in display and marker in display.rsplit(finished, 1)[-1])
        assert finished in display, display
        if redirect == "stdout":
            assert b"Review this reply." not in display, display
            os.write(master, b"\x0f")
            wait_for(master, display, lambda: b"Review this reply." in display)
            assert b"Last reply" in display and b"Review this reply." in display, display
            os.write(master, b"q")
        os.write(master, b"\x04")
        reply, activity = proc.communicate(timeout=3)
        assert proc.returncode == 0, (proc.returncode, display)
        if redirect == "stdout":
            assert reply == b"Review this reply.\n", reply
        else:
            assert b"1 step" in activity and b"\x1b" not in activity and marker not in activity, activity
        [request] = record.read_text().splitlines()
        assert json.loads(request)["messages"][-1]["content"][-1]["text"] == "line one\nline two", request
print("redirected-editor")


# Ctrl+Enter defers a user turn. A later Enter can still guide the active
# turn. Inspect the model inputs as well as the terminal's turn boundaries.
control_enter = b"\x1b[13;5u"
record.unlink(missing_ok=True)
script.write_text('\n'.join(json.dumps(step) for step in [
    {"text": "Working now", "delay_ms": 900, "tool": "write", "input": {"path": str(target), "content": "skip me"}},
    {"text": "Revised"}, {"text": "Later answer"}, {"text": "Last answer"},
]) + '\n')
with terminal("--no-save", "--mode", "ask", env=env) as (proc, master, display):
    os.write(master, b"initial task\r")
    wait_for(master, display, lambda: b"Working now" in display)
    assert b"Working now" in display, display
    os.write(master, b"deferred task" + control_enter[:3])
    note = "改用中文".encode()
    os.write(master, control_enter[3:] + note + b"\r\n")
    wait_for_guidance(master, display, note)
    assert b"[1 queued]" in display, display
    os.write(master, b"keep it short\rlast task\ndraft")
    wait_for(master, display, lambda: display.count(b"state=done:") == 3 and b"draft" in display.split(b"state=done:")[-1])
    assert b"Allow write?" not in display and not target.exists(), display
    assert b"[2 queued]" in display and b"draft" in display.split(b"state=done:")[-1], display
    # Redraws erase the preview. Only complete lines enter scrollback.
    confirmed = re.findall(rb"\[next model call\](?:\x1b\[0m)? ([^\r\n]*)\r\n", display)
    assert confirmed == [note, b"keep it short"], display
    turns = display.split(b"state=done:")
    assert turns[0].index(b"Working now") < turns[0].index(b"[next model call]") < turns[0].index(b"Revised"), display
    assert len(turns) == 4 and b"Revised" in turns[0] and b"Later answer" in turns[1] and b"Last answer" in turns[2], display
    requests = [json.loads(line)["messages"] for line in record.read_text().splitlines()]
    assert len(requests) == 4, requests
    texts = [[block["text"] for message in messages if message["role"] == "user"
              for block in message["content"] if block["type"] == "text"] for messages in requests]
    wanted = ["initial task", "改用中文", "keep it short", "deferred task", "last task"]
    assert texts == [wanted[:n] for n in (1, 3, 4, 5)], texts
    os.write(master, b"\x15/exit\r")
    assert proc.wait(timeout=3) == 0
print("enter-guides-ctrl-enter-queues")


# A large paste spans multiple tty reads. Its newlines and commands are data.
# A terminal upload can arrive as a shell-escaped path in another paste.
record.unlink(missing_ok=True)
script.write_text('{"text":"First reply","delay_ms":700}\n{"text":"Image reply"}\n')
image = Path("Application Support/rex/uploads/CleanShot 2026-12-30 at 15.33.55@2x.jpg").resolve()
image.parent.mkdir(parents=True, exist_ok=True)
image.write_bytes(base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAYAAABytg0kAAAAEUlEQVR4nGP4z8DwH4QZYAwAR8oH+WdZbrcAAAAASUVORK5CYII="))
path = str(image).replace(" ", "\\ ").encode()
with terminal("--no-save", env=env) as (proc, master, display):
    text = "first\r\n" + "\t多行正文\n" * 400 + "/exit\rlast"
    os.write(master, b"\x1b[200~" + text.encode() + b"\x1b[201~!")
    wait_for(master, display, lambda: b"last!" in display)
    assert b"[403 lines]" in display and b"last!" in display and b"state=working:" not in display, display
    assert not record.exists() and b"queued]" not in display, display
    os.write(master, b"\r")
    wait_for(master, display, lambda: b"First reply" in display)
    os.write(master, b" \x1b[200~" + path[:30])
    os.write(master, path[30:] + b" \x1b[201~" + "说明这张图".encode())
    wait_for(master, display, lambda: "[Image]说明这张图".encode() in display)
    assert b"[Image]" in display and b"queued]" not in display, display
    os.write(master, b"\r")
    wait_for(master, display, lambda: display.count(b"state=done:") == 2)
    assert b"[1 queued]" in display and b"Image reply" in display, display
    assert b"CleanShot" not in display and b"rex/uploads" not in display and len(display) < len(text.encode()), display
    first, second = [json.loads(line)["messages"][-1]["content"] for line in record.read_text().splitlines()]
    assert first[-1]["text"] == text.replace("\r\n", "\n").replace("\r", "\n") + "!", first
    assert [b["text"] for b in second if b["type"] == "text"] == ["说明这张图"], second
    [attached] = [b["source"] for b in second if b["type"] == "image"]
    assert attached["media_type"] == "image/png" and base64.b64decode(attached["data"]) == image.read_bytes(), second
    os.write(master, b"/exit\r")
    assert proc.wait(timeout=3) == 0
print("paste-stays-in-draft")


# An action selected from a picker must not destroy a draft. Keep its
# original cursor and image, and never consume a whole paste as /exit.
record.unlink(missing_ok=True)
script.write_text('{"text":"Got image"}\n{"text":"Got code"}\n')
with terminal("--no-save", env=env) as (proc, master, display):
    os.write(master, b"\x1b[200~/exit\r\nsecond line\x1b[201~\r")
    wait_for(master, display, lambda: b"second line" in display.split(b"on its own line")[-1] and b"on its own line" in display)
    assert b"on its own line" in display and proc.poll() is None and not record.exists(), display
    os.write(master, b"\x03\x1b[200~" + path + b"\x1b[201~ab\x1b[D\x07claude-opus-5-5\r\r")
    wait_for(master, display, lambda: b"this session" in display and b"[Image]ab" in display.split(b"this session")[-1])
    assert b"this session" in display and b"[Image]ab" in display.split(b"this session")[-1] and not record.exists(), display
    os.write(master, b"X\r")
    wait_for(master, display, lambda: b"state=done:" in display)
    os.write(master, b"\x1b[200~// example\nfunc f() {}\n\x1b[201~\r")
    wait_for(master, display, lambda: display.count(b"state=done:") == 2)
    assert b"Got code" in display and b"unknown command" not in display, display
    first, second = [json.loads(line)["messages"][-1]["content"] for line in record.read_text().splitlines()]
    assert [b["text"] for b in first if b["type"] == "text"] == ["aXb"], first
    assert sum(b["type"] == "image" for b in first) == 1 and second[-1]["text"] == "// example\nfunc f() {}\n", second
    os.write(master, b"/exit\r")
    assert proc.wait(timeout=3) == 0
print("picker-restores-draft")


# A failed context switch must not run subsequent work in the old session.
for switch, busy in ((b"/resume missing", True), (b"/mode typo", False)):
    record.unlink(missing_ok=True)
    script.write_text('{"text":"Busy","delay_ms":350}\n{"text":"Reviewed"}\n')
    with terminal("--no-save", env=env) as (proc, master, display):
        if busy:
            os.write(master, b"initial\r")
            wait_for(master, display, lambda: b"Busy" in display)
        os.write(master, switch + b"\rfirst draft\rsecond draft\r")
        wait_for(master, display, lambda: b"Queue paused" in display and b"first draft" in display.split(b"state=error:")[-1])
        assert b"Queue paused" in display and b"first draft" in display.split(b"state=error:")[-1], display
        assert len(record.read_text().splitlines() if record.exists() else []) == int(busy)
        display.clear()
        os.write(master, b"\x03")
        wait_for(master, display, lambda: b"second draft" in display)
        assert b"second draft" in display and proc.poll() is None, display
        os.write(master, b" edited\r")
        wait_for(master, display, lambda: b"state=done:" in display)
        prompts = [json.loads(line)["messages"][-1]["content"][-1]["text"] for line in record.read_text().splitlines()]
        assert prompts == (["initial"] if busy else []) + ["second draft edited"], prompts
        os.write(master, b"/exit\r")
        assert proc.wait(timeout=3) == 0
# A paused /new still needs confirmation. Its successor must survive the
# session change and wait for a separate edit and submission.
record.unlink(missing_ok=True)
script.write_text('{"text":"Reviewed"}\n{"text":"Recalled"}\n')
with terminal("--no-save", env=env) as (proc, master, display):
    os.write(master, b"/mode typo\r/new\rthird draft\r")
    wait_for(master, display, lambda: b"state=error:" in display and b"/new" in display.split(b"state=error:")[-1])
    assert b"Queue paused" in display and b"/new" in display.split(b"state=error:")[-1], display
    display.clear()
    os.write(master, b"\r")
    wait_for(master, display, lambda: b"third draft" in display)
    assert b"third draft" in display and not record.exists(), display
    os.write(master, b" edited\r")
    wait_for(master, display, lambda: b"state=done:" in display)
    assert b"Reviewed" in display, display
    # A separate Ctrl+J after accepting a history entry is an explicit send.
    display.clear()
    os.write(master, b"\x12\r")
    wait_for(master, display, lambda: b"\x1b[?1049l" in display and b"third draft edited" in display.split(b"\x1b[?1049l")[-1])
    assert b"third draft edited" in display.split(b"\x1b[?1049l")[-1] and b"state=working:" not in display, display
    os.write(master, b"\n")
    wait_for(master, display, lambda: b"state=done:" in display)
    assert b"Recalled" in display, display
    prompts = [json.loads(line)["messages"][-1]["content"][-1]["text"] for line in record.read_text().splitlines()]
    assert prompts == ["third draft edited"] * 2, prompts
    os.write(master, b"/exit\r")
    assert proc.wait(timeout=3) == 0
print("failed-switch-keeps-drafts")


# A turn with only one step closes input before its first model call. The
# next Enter must survive that boundary, even if the first reply is streaming.
record.unlink(missing_ok=True)
script.write_text('{"text":"Last step","delay_ms":600}\n{"text":"New turn"}\n')
with terminal("--no-save", "--max-steps", "1", env=env) as (proc, master, display):
    os.write(master, b"first" + control_enter)
    wait_for(master, display, lambda: b"Last step" in display)
    assert b"Last step" in display, display
    os.write(master, b"late\r")
    wait_for(master, display, lambda: display.count(b"state=done:") == 2)
    turns = display.split(b"state=done:")
    assert len(turns) == 3 and b"[1 queued]" in turns[0] and b"New turn" in turns[1], display
    assert b"[next model call]" not in display, display
    prompts = [json.loads(line)["messages"][-1]["content"][-1]["text"] for line in record.read_text().splitlines()]
    assert prompts == ["first", "late"], prompts
    os.write(master, b"/exit\r")
    assert proc.wait(timeout=3) == 0
print("late-input-queued")


# Manual compaction calls the model but never consumes task guidance.
record.unlink(missing_ok=True)
script.write_text('{"text":"Ready"}\n{"text":"Summary","delay_ms":600}\n{"text":"After"}\n')
with terminal("--no-save", env=env) as (proc, master, display):
    os.write(master, b"first\r/compact\r")
    wait_for(master, display, lambda: b"compacting the conversation" in display)
    assert b"compacting the conversation" in display, display
    os.write(master, b"after summary\r/exit\r")
    wait_for(master, display, lambda: b"state=clear:" in display)
    assert proc.wait(timeout=3) == 0 and b"[next model call]" not in display, display
    requests = [json.loads(line)["messages"] for line in record.read_text().splitlines()]
    assert len(requests) == 3 and requests[-1][-1]["content"][-1]["text"] == "after summary", requests
print("input-during-compaction")


# First run uses an empty home. The picker can fill a login command without
# starting sign-in, and the unsent message is still available afterwards.
first_home = Path.cwd() / "first-home"
first_home.mkdir(exist_ok=True)
first_env = {
    "PATH": os.environ["PATH"], "TERM": "xterm-256color", "HOME": str(first_home),
    "ADA_OFFLINE": "1", "ADA_KEYCHAIN_FILE": str(first_home / "keys.json"),
}
with terminal("--no-save", "--no-net", env=first_env) as (proc, master, display):
    draft = "未发送的草稿".encode()
    os.write(master, draft + b"\r")
    wait_for(master, display, lambda: b"Ctrl+R" in display and marker in display.split(b"Ctrl+R")[-1])
    assert b"DEEPSEEK_API_KEY" in display and b"Ctrl+R" in display, display
    display.clear()
    os.write(master, b"\x07codex\r")
    wait_for(master, display, lambda: b"\x1b[?1049l" in display and b"/login codex" in display.split(b"\x1b[?1049l")[-1])
    assert b"Models" in display and b"/login codex" in display.split(b"\x1b[?1049l")[-1], display
    display.clear()
    os.write(master, b"\x15\x12\r")
    wait_for(master, display, lambda: b"\x1b[?1049l" in display and draft in display.split(b"\x1b[?1049l")[-1])
    assert b"History" in display and draft in display.split(b"\x1b[?1049l")[-1], display
    os.write(master, b"\x15/exit\r")
    assert proc.wait(timeout=3) == 0 and not (first_home / "keys.json").exists(), display
print("first-run-keeps-unsent-prompt")


# The write can request approval immediately. Even input still in the tty or
# a paste split over several reads belongs to the ordinary conversation.
for split in (False, True):
    with terminal("--no-save", "--mode", "ask") as (proc, master, display):
        if split:
            os.write(master, b"start\r\x1b[200~/exit\r")
            wait_for(master, display, lambda: b"state=blocked:kind=permission" in display)
            assert b"state=blocked:kind=permission" in display and b"Allow write?" not in display, display
            os.write(master, b"y\r" * 100 + b"\x1b[201~")
        else:
            os.write(master, b"start\r/exit\r" + b"y\r" * 100)
        wait_for(master, display, lambda: b"Allow write?" in display and b"> " in display.split(b"Allow write?")[-1])
        assert b"Allow write?" in display and not target.exists(), display
        os.write(master, b"y\tes\r")
        if split:
            wait_for(master, display, lambda: b"state=done:" in display and b"[102 lines]" in display.split(b"state=done:")[-1])
            assert b"[102 lines]" in display.split(b"state=done:")[-1] and b"queued]" not in display, display
            os.write(master, b"\x15/exit\r")
        else:
            assert b"[101 queued]" in display, display
        wait_for(master, display, lambda: b"state=clear:" in display)
        assert b"the user denied this call" in display and not target.exists(), display
        assert proc.wait(timeout=3) == 0, display

with terminal("--no-save", "--mode", "ask") as (proc, master, display):
    os.write(master, b"start\r")
    wait_for(master, display, lambda: b"Allow write?" in display and b"> " in display.split(b"Allow write?")[-1])
    assert b"Allow write?" in display and not target.exists(), display
    os.write(master, b"y\r/exit\r")
    wait_for(master, display, lambda: b"state=clear:" in display)
    assert proc.wait(timeout=3) == 0 and target.read_text() == "fixture note", display
    target.unlink()

print("approval-input-isolated")


# Changing mode must update Rex immediately, even before the next saved turn.
db = Path("terminal-limits.db").resolve()
script.write_text('{"text":"First."}\n{"text":"Second."}\n')
with terminal("--db", str(db), "--mode", "ask", "--no-net", "--max-steps", "1", env=env) as (proc, master, display):
    os.write(master, b"start\r")
    wait_for(master, display, lambda: b"state=done:" in display)
    [before] = reports(display, proc.pid)
    assert before[5:] == ["--mode", "ask", "--no-net", "--max-steps", "1"], before
    display.clear()
    os.write(master, b"/mode read-only\r")
    wait_for(master, display, lambda: b"state=idle:" in display)
    [after] = reports(display, proc.pid)
    assert after == before[:5] + ["--mode", "read-only", "--no-net", "--max-steps", "1"], after
    os.write(master, b"persist\r/exit\r")
    wait_for(master, display, lambda: b"state=clear:" in display)
    assert b"state=done:" in display and proc.wait(timeout=3) == 0, display

# An older command must also respect the now saved read-only policy.
record.unlink(missing_ok=True)
script.write_text('{"tool":"write","input":{"path":"terminal-note.txt","content":"never"}}\n{"text":"Too late."}\n')
resumed = subprocess.run([*before, "-i"], input=b"/mode\ntry write\n/exit\n", env=env, check=True, capture_output=True, timeout=5)
assert b"permission mode: read-only" in resumed.stderr and b"permission denied: the session is read-only" in resumed.stderr, resumed
assert not target.exists()
record.unlink(missing_ok=True)
script.write_text('{"tool":"read","input":{"path":"terminal-turns.jsonl"}}\n{"text":"Too late."}\n')
resumed = subprocess.run([*after, "-i"], input=b"try read\n/exit\n", env=env, check=True, capture_output=True, timeout=5)
assert len(record.read_text().splitlines()) == 1 and b"Too late." not in resumed.stdout, resumed
print("resume-keeps-mode-and-limits")


# Hold the gateway open until Ctrl+C has returned control to the prompt.
started, release = threading.Event(), threading.Event()


class Gateway(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        started.set()
        release.wait(10)


with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Gateway) as server:
    login = {"access_token": "fixture-access", "base_url": f"http://127.0.0.1:{server.server_port}/v1"}
    keys = Path("terminal-keys.json").resolve()
    keys.write_text(json.dumps({"login:magpie": json.dumps(login)}))
    keys.chmod(0o600)
    script.write_text('{"text":"After interrupt."}\n')
    record.unlink(missing_ok=True)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        with terminal("--no-save", env=dict(env, ADA_KEYCHAIN_FILE=str(keys))) as (proc, master, display):
            os.write(master, b"/usage magpie\r")
            assert started.wait(3), display
            os.write(master, b"\x03")
            wait_for(master, display, lambda: b"state=idle:" in display and marker in display.split(b"state=idle:")[-1])
            assert b"state=idle:" in display and b"[cancelled]" in display and proc.poll() is None, display
            # A rejected login must never send typeahead to the conversation.
            display.clear()
            os.write(master, b"/provider\r/login invalid\rprivate-fixture-token\r")
            wait_for(master, display, lambda: b"state=error:" in display and marker in display.split(b"state=error:")[-1])
            assert b"usage: /login" in display and b"private-fixture-token" not in display, display
            display.clear()
            os.write(master, b"\x1b[200~/login magpie private-fixture-token\x1b[201~")
            wait_for(master, display, lambda: b"[arguments hidden]" in display)
            assert b"[arguments hidden]" in display and b"private-fixture-token" not in display, display
            os.write(master, b"\r")
            wait_for(master, display, lambda: b"usage: /login" in display and marker in display.split(b"usage: /login")[-1])
            assert b"usage: /login" in display and b"private-fixture-token" not in display, display
            # A leading image must not expose sign-in arguments in the draft or scrollback.
            display.clear()
            os.write(master, b"\x1b[200~" + path + b"\x1b[201~/login magpie private-fixture-token")
            wait_for(master, display, lambda: b"[arguments hidden]" in display)
            assert b"[arguments hidden]" in display and b"private-fixture-token" not in display, display
            os.write(master, b"\r")
            wait_for(master, display, lambda: b"on its own line" in display)
            assert b"on its own line" in display and b"private-fixture-token" not in display, display
            # A lone ESC cannot block validation, but may still begin a paste.
            display.clear()
            os.write(master, b"/login invalid\r\x1b")
            wait_for(master, display, lambda: b"usage: /login" in display and marker in display.split(b"usage: /login")[-1])
            assert b"usage: /login" in display and marker in display.split(b"usage: /login")[-1], display
            os.write(master, b"[200~private-fixture-token\r\x1b[201~alpha\tbeta\r/exit\r")
            wait_for(master, display, lambda: b"state=clear:" in display)
            assert proc.wait(timeout=3) == 0 and b"state=done:" in display and b"private-fixture-token" not in display, display
            [request] = record.read_text().splitlines()
            assert json.loads(request)["messages"][-1]["content"][-1]["text"] == "alpha\tbeta", request
    finally:
        release.set()
        server.shutdown()
        thread.join()

# Only an actual login switches to the non-echoing credential reader. An
# invalid URL exercises the entire input path without making a network call.
record.unlink(missing_ok=True)
script.write_text('{"text":"Wait here.","delay_ms":500}\n{"text":"After login."}\n')
with terminal("--no-save", env=env) as (proc, master, display):
    os.write(master, b"/login magpie\r\x1b")
    wait_for(master, display, lambda: b"Base URL" in display)
    assert b"Base URL" in display, display
    os.write(master, b"[200~discard-fixture-secret\r\x1b[201~invalid\r")
    wait_for(master, display, lambda: b"API Token" in display)
    assert b"invalid" in display and b"API Token" in display and b"fixture-secret" not in display, display
    os.write(master, b"\x03")
    wait_for(master, display, lambda: b"[cancelled]" in display and marker in display.split(b"[cancelled]")[-1])
    assert b"[cancelled]" in display and not record.exists(), display
    display.clear()
    os.write(master, b"start\r")
    wait_for(master, display, lambda: b"Wait here." in display)
    os.write(master, b"/login magpie\runread-fixture-secret\rdraft-fixture-secret")
    wait_for(master, display, lambda: b"Base URL" in display)
    assert b"[2 queued]" in display and b"state=blocked:kind=auth" in display and b"Base URL" in display, display
    os.write(master, b"invalid\r")
    wait_for(master, display, lambda: b"API Token" in display and not termios.tcgetattr(master)[3] & termios.ECHO)
    assert b"API Token" in display and not termios.tcgetattr(master)[3] & termios.ECHO, display
    os.write(master, b"hidden-fixture-secret\r")
    wait_for(master, display, lambda: b"state=error:" in display and marker in display.split(b"state=error:")[-1])
    assert b"state=error:" in display, display
    os.write(master, b"hello\r/exit\r")
    wait_for(master, display, lambda: b"state=clear:" in display)
    assert proc.wait(timeout=3) == 0 and b"fixture-secret" not in display, display
    assert "fixture-secret" not in record.read_text()
    requests = [json.loads(line)["messages"][-1]["content"][-1]["text"] for line in record.read_text().splitlines()]
    assert requests == ["start", "hello"], requests

print("interrupt-local-command")

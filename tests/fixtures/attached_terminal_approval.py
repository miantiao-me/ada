"""Approve through an attached terminal even without a controlling terminal."""

import errno
import fcntl
import json
import os
import pty
import select
import shlex
import struct
import subprocess
import sys
import termios
import time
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


program = sys.argv[1]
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
                assert not target.exists()
                os.write(master, decision + b"\n")
                wait_for(master, display, lambda: process.poll() is not None)
                stdout, _ = process.communicate(timeout=5)
                assert process.returncode == 0 and stdout == b"Fixture reply.\n", stdout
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
            marker = "› ".encode()
            wait_for(master, display, lambda: marker in display)
            assert marker in display, display
            display.clear()
            os.write(master, "测你哈\x7f\x7f试\r".encode())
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
            os.write(master, b"\x03")
            wait_for(master, display, lambda: process.poll() is not None)
            assert process.wait(timeout=3) == 130, display
            command = shlex.split(display.decode().split("Resume with: ")[-1].splitlines()[0])
            assert command[:4] == [str(Path(program).resolve()), "--db", str(db), "-s"], display
            resumed = subprocess.run(
                [*command, "-i"], input="/exit\n", capture_output=True, text=True, timeout=5, check=True,
            )
            assert f"resumed {command[4]} " in resumed.stderr, resumed.stderr
        finally:
            if process.poll() is None:
                process.kill()
finally:
    os.close(master)

print("decisions-received-from-attached-terminal")
print("structured-output-never-prompts")
print("plain-cli-on-terminal")

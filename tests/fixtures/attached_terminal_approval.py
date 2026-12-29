"""Approve through an attached terminal even without a controlling terminal."""

import errno
import fcntl
import json
import os
import pty
import select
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

print("decisions-received-from-attached-terminal")
print("structured-output-never-prompts")
print("plain-cli-on-terminal")

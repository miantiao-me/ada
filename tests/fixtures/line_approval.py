"""Read commands from a pipe and answer approvals through the controlling terminal."""

import fcntl
import os
import pty
import select
import signal
import struct
import sys
import termios
import time
from pathlib import Path

program, replies = sys.argv[1:]
read, write = os.pipe()
pid, tty = pty.fork()
if pid == 0:
    fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack("HHHH", 24, 100, 0, 0))
    os.close(write)
    os.dup2(read, 0)
    os.close(read)
    with open(replies, "w") as out:
        os.dup2(out.fileno(), 1)
    os.execv(program, [program, "--no-save", "-i"])

os.close(read)
os.write(write, b"first approval\nsecond approval\nthird approval\ncontinue after cancellation\n/exit\n")
os.close(write)
display = bytearray()


def pump():
    if select.select([tty], [], [], 0.1)[0]:
        try:
            display.extend(os.read(tty, 65536))
        except OSError:
            pass


def until(predicate):
    end = time.monotonic() + 6
    while not predicate():
        assert time.monotonic() < end, display.decode(errors="replace")
        pump()


def approval_ready(path):
    start = display.find(path.encode())
    return start >= 0 and b"Allow write?" in display[start:]


reaped = False
try:
    until(lambda: approval_ready("allow.txt"))
    assert not Path("allow.txt").exists()
    os.write(tty, b"yes\n")
    until(lambda: approval_ready("deny.txt"))
    assert Path("allow.txt").read_text() == "allowed"
    assert not Path("deny.txt").exists()
    os.write(tty, b"\n")
    until(lambda: approval_ready("cancel.txt"))
    assert not Path("cancel.txt").exists()
    display.clear()
    os.write(tty, b"\x03")

    def exited():
        global reaped
        done, status = os.waitpid(pid, os.WNOHANG)
        if not done:
            return False
        reaped = True
        assert os.waitstatus_to_exitcode(status) == 0
        return True

    until(exited)
    assert Path(replies).read_text() == "First approved.\nSecond denied.\nContinued after cancellation.\n"
    assert not Path("deny.txt").exists()
    assert not Path("cancel.txt").exists()
    print("approved-on-controlling-terminal")
finally:
    if not reaped:
        os.kill(pid, signal.SIGKILL)
        os.waitpid(pid, 0)
    os.close(tty)

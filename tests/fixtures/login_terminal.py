"""Check login on an attached terminal with stdout redirected."""

import http.server
import os
import pty
import select
import signal
import subprocess
import sys
import tempfile
import termios
import threading
import time
from pathlib import Path

program = Path(sys.argv[1]).resolve()
secret = b"private-fixture-token"
discovering = threading.Event()


class Gateway(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.headers.get("Authorization") != "Bearer " + secret.decode():
            self.send_error(401)
            return
        if self.path.startswith("/slow/"):
            discovering.set()
            self.connection.settimeout(5)
            self.connection.recv(1)
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b'{"data":[{"id":"fixture-model"}]}' if self.path == "/v1/models" else b"{}")


def check(home, stage, repl=False, key=False):
    env = {
        "HOME": home, "XDG_CONFIG_HOME": home / "config", "XDG_CACHE_HOME": home / "cache",
        "XDG_DATA_HOME": home / "data", "ADA_DB": home / "ada.db", "ADA_KEYCHAIN_FILE": home / "keys.json",
        "ADA_OFFLINE": "1", "ADA_NO_BROWSER": "1", "TERM": "xterm-256color", "PATH": os.environ["PATH"],
    }
    master, slave = pty.openpty()
    original = termios.tcgetattr(slave)
    display = bytearray()

    def wait_for(prompt):
        start = len(display)
        deadline = time.monotonic() + 4
        while prompt not in display[start:]:
            remaining = deadline - time.monotonic()
            assert remaining > 0 and select.select([master], [], [], remaining)[0], (stage, prompt, display)
            display.extend(os.read(master, 8192))

    def check_tty():
        # macOS clears its transient PENDIN flag on the first poll in canonical mode.
        assert not select.select([slave], [], [], 0)[0]
        assert termios.tcgetattr(slave) == original, stage

    args = ["--no-save", "-i"] if repl else ["login", "magpie"]
    try:
        with subprocess.Popen([program, *args], cwd=home, env=env, stdin=slave, stdout=subprocess.PIPE,
                              stderr=slave, start_new_session=True) as proc:
            try:
                if repl:
                    wait_for("› ".encode())
                    os.write(master, b"/login magpie\r")
                wait_for(b"Base URL")
                if stage != "base":
                    path = "/slow" if stage == "discovery" else "/v1"
                    os.write(master, f"http://127.0.0.1:{server.server_port}{path}\r".encode())
                    wait_for(b"API Token")
                    assert not termios.tcgetattr(slave)[3] & termios.ECHO
                    os.write(master, secret)
                if stage == "discovery":
                    os.write(master, b"\r")
                    assert discovering.wait(3), display
                if stage == "model":
                    os.write(master, b"\r")
                    wait_for(b"Save globally")
                    assert b"Choose a default model" in display and b"magpie/fixture-model" in display
                    check_tty()
                if key:
                    os.write(master, b"\x03")
                else:
                    proc.send_signal(signal.SIGINT)
                if repl:
                    wait_for(b"[cancelled]")
                    os.write(master, b"/exit\r")
                stdout, _ = proc.communicate(timeout=2)
                assert proc.returncode == (0 if repl else 130), (stage, proc.returncode, display)
                check_tty()
                while select.select([master], [], [], 0)[0]:
                    display.extend(os.read(master, 8192))
                assert secret not in display + stdout
                assert all(p not in stdout for p in (b"Base URL", b"API Token", b"Choose a default", b"Save globally"))
                assert not (home / "config/ada/config.json").exists()
                if stage == "model":
                    assert b"Signed in to Magpie" in stdout
                else:
                    assert not (home / "keys.json").exists()
            finally:
                if proc.poll() is None:
                    proc.kill()
    finally:
        os.close(master)
        os.close(slave)


with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Gateway) as server:
    thread = threading.Thread(target=server.serve_forever)
    thread.start()
    try:
        for case in [("base",), ("token",), ("model",), ("token", False, True), ("token", True), ("discovery", True)]:
            with tempfile.TemporaryDirectory() as root:
                check(Path(root), *case)
    finally:
        server.shutdown()
        thread.join()

# A pipe can remain open with an incomplete token. Interrupting login must
# unblock this read without consuming an EOF or saving the partial token.
with tempfile.TemporaryDirectory() as root:
    env = {"HOME": root, "ADA_KEYCHAIN_FILE": str(Path(root, "keys.json")), "ADA_OFFLINE": "1", "PATH": os.environ["PATH"]}
    with subprocess.Popen([program, "login", "magpie"], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, cwd=root, env=env) as proc:
        try:
            proc.stdin.write(b"http://127.0.0.1:1/v1\n" + secret)
            proc.stdin.flush()
            output = bytearray()
            while b"API Token" not in output:
                assert select.select([proc.stdout], [], [], 3)[0], output
                data = os.read(proc.stdout.fileno(), 1024)
                assert data, output
                output.extend(data)
            proc.send_signal(signal.SIGINT)
            assert proc.wait(timeout=3) == 130
            assert not Path(root, "keys.json").exists() and secret not in output + proc.stdout.read() + proc.stderr.read()
        finally:
            if proc.poll() is None:
                proc.kill()

print("login-terminal")

"""Exercise the subscription prompt and its browser callback through the CLI."""

import json
import os
import pty
import re
import select
import subprocess
import sys
import time
from pathlib import Path
from urllib.error import HTTPError
from urllib.parse import parse_qs, urlencode, urlparse
from urllib.request import urlopen

program, issuer = sys.argv[1:]
authorize_url = re.compile(re.escape(issuer.encode()) + rb"/oauth2/authorize\?[^\s]+\s")
keychain = Path(os.environ["ADA_KEYCHAIN_FILE"])


def request(url, expected, message):
    try:
        response = urlopen(url, timeout=4)
    except HTTPError as error:
        response = error
    with response:
        assert response.status == expected, response.status
        assert message in response.read().decode()
        if expected != 404:
            assert response.headers.get_content_type() == "text/html"


def sign_in(params, failure=None, provider_command=False):
    args = ["--no-save", "-i"] if provider_command else ["login", "grok"]
    master, slave = pty.openpty()
    config = keychain.parent / "first-login"
    env = dict(os.environ, XDG_CONFIG_HOME=str(config))
    with subprocess.Popen([program, *args], stdin=slave if provider_command else subprocess.PIPE, env=env,
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as process:
        try:
            if provider_command:
                os.write(master, b"/provider grok\n1\n/status\n/exit\n")
            output = bytearray()
            end = time.monotonic() + 5
            while not (match := authorize_url.search(output)):
                assert time.monotonic() < end, "missing browser sign-in URL"
                if select.select([process.stdout], [], [], 0.05)[0]:
                    chunk = os.read(process.stdout.fileno(), 8192)
                    assert chunk, output.decode(errors="replace")
                    output.extend(chunk)
            url = match[0].strip().decode()
            query = parse_qs(urlparse(url).query)
            redirect = query["redirect_uri"][0]
            if failure:
                callback = {"state": query["state"][0], **params}
                request(redirect + "?" + urlencode(callback), 400, "Authorization failed. See the terminal.")
            else:
                request(redirect + ".unrelated", 404, "not found")
                request(url, 200, "ada is authorized. You can close this window.")
            output.extend(process.communicate(timeout=5)[0])
            text = output.decode(errors="replace")
            if provider_command:
                assert "Sign in to Grok in the browser (SuperGrok or X Premium plan)." in text
            else:
                assert "Open this URL to sign in to Grok:" in text
                assert f"Waiting for the browser to redirect to {redirect} ..." in text
            if failure:
                assert process.returncode == 1, text
                assert f"ada: Grok sign-in failed: {failure}" in text, text
                assert not keychain.exists() or "login:grok" not in keychain.read_text()
            else:
                assert process.returncode == 0, text
                assert "[signed in to Grok (grok@example.com) · /model grok/ picks a model]" in text, text
                assert "login:grok" in keychain.read_text()
                assert "Choose a default model" in text, text
                model = json.loads((config / "ada/config.json").read_text())["model"]
                assert model.startswith("grok/") and "model     " + model in text, text
        finally:
            os.close(slave)
            os.close(master)
            if process.poll() is None:
                process.kill()


sign_in({"error": "access_denied", "error_description": "User declined access", "code": "unused"},
        "authorization denied: access_denied: User declined access")
sign_in({}, "authorization denied: no code")
sign_in({"state": "unrecognized"}, "the authorization redirect carried the wrong state")
sign_in({"iss": "https://example.invalid"}, "the authorization response issuer (iss) did not match")
sign_in({}, provider_command=True)
print("browser authorization and denial match the terminal outcome")

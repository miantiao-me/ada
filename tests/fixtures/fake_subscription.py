"""Local stand-in for the ChatGPT (Codex) and Grok subscription services:
their OAuth endpoints and their model backends.

  GET  /oauth2/authorize                 Grok authorization: redirects to the
                                         loopback redirect_uri with a code
  POST /oauth/token, /oauth2/token       code (PKCE checked), refresh (rotates
                                         the refresh token) and device grants
  POST /oauth2/device/code               Grok device flow; first poll is pending
  POST /api/accounts/deviceauth/usercode Codex device flow: JSON usercode start
  POST /api/accounts/deviceauth/token    Codex device poll (403, 404, then code)
  POST /oauth/revoke, /oauth2/revoke     revocation
  GET  /backend-api/codex/models         Codex model list (needs client_version)
  POST /backend-api/codex/responses      Responses SSE; 401 for a stale token
  GET  /grok/v1/billing                 Grok plan limits
  GET  /backend-api/wham/usage           Codex plan limits
  GET  /grok/v1/models                   Grok model list
  POST /grok/v1/responses                Responses SSE for Grok
  GET  /admin/expire                     invalidates every access token issued
  GET  /admin/issue?kind=codex           a token response, as if a login happened
  GET  /admin/omit-codex-account        next Codex login returns no account claim

Access tokens are unsigned JWTs carrying the ChatGPT account claim. Each
event is appended to the log as one line.

usage: fake_subscription.py <port> <log>"""
import base64
import hashlib
import json
import sys
import time
import urllib.parse
import zlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

port, log_path = int(sys.argv[1]), sys.argv[2]
st = {"n": 0, "valid": set(), "refresh": {}, "codes": {}, "device_polls": 0, "codex_device_polls": 0, "codex_device": {}}


def log(line):
    with open(log_path, "a") as f:
        f.write(line + "\n")


def b64(d):
    return base64.urlsafe_b64encode(json.dumps(d).encode()).decode().rstrip("=")


def issue(kind, omit_account=False):
    st["n"] += 1
    n = st["n"]
    claims = {"exp": int(time.time()) + 3600, "sub": f"user-{kind}"}
    if kind == "codex" and not omit_account:
        claims["https://api.openai.com/auth"] = {"chatgpt_account_id": "acct-e2e", "chatgpt_plan_type": "pro"}
    access = "eyJhbGciOiJub25lIn0." + b64(claims) + f".sig{n:024d}"
    refresh = f"rt-{kind}-{n:024d}"
    st["valid"].add(access)
    st["refresh"][refresh] = kind
    ident = "eyJhbGciOiJub25lIn0." + b64({"email": f"{kind}@example.com", "sub": f"user-{kind}"}) + ".sig"
    return {"access_token": access, "refresh_token": refresh, "id_token": ident, "token_type": "Bearer", "expires_in": 3600}


def sse(data, event_only=False):
    if event_only:
        data = data.copy()
        return (f"event: {data.pop('type')}\ndata: " + json.dumps(data) + "\n\n").encode()
    return ("data: " + json.dumps(data) + "\n\n").encode()


class H(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *a):
        pass

    def reply(self, code, body, ctype="application/json", headers=()):
        payload = body if isinstance(body, bytes) else json.dumps(body).encode()
        self.send_response(code)
        self.send_header("content-type", ctype)
        if payload and not self.path.startswith("/admin/"):
            self.send_header("content-encoding", "deflate")
            payload = zlib.compress(payload)
        self.send_header("content-length", str(len(payload)))
        if code == 401:
            # The client retries with a fresh token without reading the rejected response.
            self.send_header("connection", "close")
        for k, v in headers:
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(payload)

    def bearer(self):
        return (self.headers.get("authorization") or "").removeprefix("Bearer ")

    def do_GET(self):
        u = urllib.parse.urlparse(self.path)
        q = dict(urllib.parse.parse_qsl(u.query))
        if u.path.startswith(("/v1/", "/custom/v1/")):
            custom = u.path.startswith("/custom/")
            if self.bearer() != ("restricted-fixture" if custom else "magpie"):
                return self.reply(401, {"error": self.bearer()})
            path = u.path.removeprefix("/custom") if custom else u.path
            if path == "/v1/models":
                return self.reply(200, {"data": [
                    {"id": "group/fast", "context_window": 128000, "max_output_tokens": 8192,
                     "reasoning_levels": ["low", "high"], "tool_call": True,
                     "modalities": {"input": ["text", "image", "pdf", "audio"]},
                     "pricing": {"prompt": "0.00000125", "completion": "0.000005"}},
                    {"id": "vendor/plain", "tool_call": False}, {"id": "bad\nid"}]})
            if path == "/v1/magpie/limit":
                return self.reply(200, {"limited": True, "limits": [
                    {"period": "day", "costLimit": 50, "costLeft": 0, "tokenLimit": 10000, "tokensLeft": 50}]})
            if custom:
                return self.reply(403, {"error": "unavailable"})
            if path == "/v1/magpie/usage" and q.get("period") == "today":
                return self.reply(200, {"calls": 42, "input": 1600, "output": 360, "cost": 0.125,
                                        "errors": 0, "unpriced": 2, "serial": 9007199254740993})
            if path == "/v1/magpie/quotas":
                return self.reply(200, {"object": "list", "data": [
                    {"provider": "example", "balance": "¥12.34" if q.get("kept") == "1" else "¥12.30", "windows": [
                        {"name": "5h", "remaining": 87.5, "resetsAt": "2026-12-31T12:00:00Z"},
                        {"name": "wallet", "balance": 0, "unit": "USD", "remaining": 0},
                        {"name": "weekly", "remaining": 100, "notReadSince": "2026-12-28T12:00:00Z"}]}]})
        if u.path in ("/oauth/authorize", "/oauth2/authorize"):
            kind = "codex" if u.path == "/oauth/authorize" else "grok"
            ok = q.get("response_type") == "code" and q.get("code_challenge_method") == "S256" and q.get("client_id") and q.get("state")
            if kind == "codex":
                ok = ok and q.get("originator") == "ada" and q.get("codex_cli_simplified_flow") == "true"
            else:
                ok = ok and "grok-cli:access" in q.get("scope", "") and q.get("nonce")
            if not ok:
                log(f"authorize {kind} bad {q}")
                return self.reply(400, {"error": "invalid_request"})
            code = f"code-{len(st['codes'])}"
            st["codes"][code] = (kind, q["code_challenge"], q["redirect_uri"])
            log(f"authorize {kind} ok")
            loc = q["redirect_uri"] + "?" + urllib.parse.urlencode({"code": code, "state": q["state"]})
            return self.reply(302, b"", "text/plain", [("location", loc)])
        if u.path == "/admin/expire":
            st["valid"].clear()
            return self.reply(200, {"ok": True})
        if u.path == "/admin/issue":
            return self.reply(200, issue(q.get("kind", "codex")))
        if u.path == "/admin/omit-codex-account":
            st["omit_codex_account"] = True
            return self.reply(200, {"ok": True})
        if u.path == "/admin/codex-device-result":
            st["codex_device_result"] = q["result"]
            return self.reply(200, {"ok": True})
        if u.path == "/admin/usage-without-windows":
            st["usage_without_windows"] = True
            return self.reply(200, {"ok": True})
        if u.path in ("/backend-api/codex/models", "/grok/v1/models", "/grok/v1/billing", "/backend-api/wham/usage"):
            if self.bearer() not in st["valid"]:
                return self.reply(401, {"error": {"message": "token expired"}})
            if u.path == "/backend-api/codex/models":
                if "client_version" not in q:
                    return self.reply(400, {"detail": "client_version required"})
                log(f"models codex account={self.headers.get('chatgpt-account-id')}")
                return self.reply(200, {"models": [
                    {"slug": "gpt-e2e", "display_name": "GPT-E2E", "visibility": "list", "context_window": 300000,
                     "supported_reasoning_levels": [{"effort": "low"}, {"effort": "high"}, {"effort": "ultra"}], "input_modalities": ["text"]},
                    {"slug": "secret", "visibility": "hide"}]})
            if u.path == "/grok/v1/billing":
                if (q.get("format") != "credits" or self.headers.get("x-userid") != "user-grok" or
                        self.headers.get("x-xai-token-auth") != "xai-grok-cli" or
                        self.headers.get("x-grok-client-mode") != "headless" or not self.headers.get("x-grok-client-version")):
                    return self.reply(400, {"detail": "missing billing request metadata"})
                return self.reply(200, {"serial": 9007199254740993, "config": {"creditUsagePercent": 42.5,
                    "currentPeriod": {"type": "USAGE_PERIOD_TYPE_WEEKLY", "end": "2030-04-08T00:00:00Z"}}})
            if u.path == "/grok/v1/models":
                log(f"models grok auth={self.headers.get('x-xai-token-auth')}")
                return self.reply(200, {"data": [{"id": "grok-e2e", "context_window": 1000000}]})
            if st.pop("usage_without_windows", False):
                return self.reply(203, {"plan_type": "", "rate_limit": {"limit_reached": True,
                    "primary_window": {"used_percent": 150, "reset_after_seconds": 6728},
                    "secondary_window": {"used_percent": -50, "reset_after_seconds": 30}},
                    "credits": {"balance": "12.5"}})
            return self.reply(200, {"serial": 9007199254740993, "rate_limit": {"limit_reached": False,
                "primary_window": {"used_percent": 42, "limit_window_seconds": 18000, "reset_after_seconds": 3600},
                "secondary_window": {"used_percent": 7, "limit_window_seconds": 604800, "reset_after_seconds": 86400}},
                "credits": {"unlimited": True}})
        self.reply(404, {"error": "not found"})

    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get("content-length") or 0))
        path = self.path.split("?")[0]
        if path in ("/v1/chat/completions", "/custom/v1/chat/completions"):
            body = json.loads(raw)
            custom = path.startswith("/custom/")
            if self.bearer() != ("restricted-fixture" if custom else "magpie"):
                return self.reply(401, {"error": "wrong token"})
            if (body.get("model") != ("vendor/plain" if custom else "group/fast")
                    or bool(body.get("tools")) == custom or not body.get("stream")):
                return self.reply(400, {"error": "wrong route, tools or stream mode"})
            chunk = {"choices": [{"index": 0, "delta": {"content": "hello from gateway"}, "finish_reason": "stop"}]}
            return self.reply(200, sse(chunk) + b"data: [DONE]\n\n", "text/event-stream")
        if path in ("/oauth/token", "/oauth2/token", "/oauth2/device/code", "/oauth/revoke", "/oauth2/revoke"):
            return self.oauth(path, dict(urllib.parse.parse_qsl(raw.decode())))
        if path in ("/api/accounts/deviceauth/usercode", "/api/accounts/deviceauth/token"):
            return self.codex_device(path, json.loads(raw))
        if path in ("/backend-api/codex/responses", "/grok/v1/responses"):
            return self.model_call(path, json.loads(raw))
        self.reply(404, {"error": "not found"})

    def codex_device(self, path, body):
        if path.endswith("/usercode"):
            if st.get("codex_device_result") == "disabled":
                del st["codex_device_result"]
                return self.reply(404, {})
            cid = body.get("client_id", "")
            if not cid:
                return self.reply(400, {"error": {"code": "invalid_request", "message": "client_id required"}})
            log(f"deviceauth codex usercode client_id={cid}")
            st["codex_device"]["da-1"] = ("CODEX-5678", cid)
            return self.reply(200, {"device_auth_id": "da-1", "usercode": "CODEX-5678", "interval": " 0 "})
        got = st["codex_device"].get(body.get("device_auth_id"))
        if not got or got[0] != body.get("user_code"):
            return self.reply(400, {"error": {"code": "invalid_request", "message": "unknown device_auth_id or user_code"}})
        result = st.pop("codex_device_result", "")
        if result == "denied":
            return self.reply(403, {"error": {"code": "access_denied", "message": "Fixture denied access"}})
        if result == "expired":
            return self.reply(404, {"error": {"code": "expired_token"}})
        st["codex_device_polls"] += 1
        if st["codex_device_polls"] == 1:
            log("deviceauth codex poll=pending-403")
            return self.reply(403, {"error": {"code": "deviceauth_authorization_unknown", "message": "pending"}})
        if st["codex_device_polls"] == 2:
            log("deviceauth codex poll=pending-404")
            return self.reply(404, {"error": {"message": "not ready"}})
        verifier = "codex-device-verifier-0123456789abcdef"
        challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
        code = f"dcode-{len(st['codes'])}"
        st["codes"][code] = ("codex", challenge, f"http://127.0.0.1:{port}/deviceauth/callback")
        log("deviceauth codex poll=ok")
        return self.reply(200, {"authorization_code": code, "code_challenge": challenge, "code_verifier": verifier})

    def oauth(self, path, f):
        kind = "codex" if path.startswith("/oauth/") else "grok"
        if path.endswith("/revoke"):
            st["refresh"].pop(f.get("token"), None)
            log(f"revoke {kind}")
            return self.reply(200, {})
        if path.endswith("/device/code"):
            log(f"device {kind}")
            return self.reply(200, {"device_code": "dev-1", "user_code": "ABCD-1234", "verification_uri": f"http://127.0.0.1:{port}/device", "expires_in": 600, "interval": 1})
        grant = f.get("grant_type")
        log(f"token {kind} grant={grant}")
        if grant == "authorization_code":
            got = st["codes"].pop(f.get("code"), None)
            if not got:
                return self.reply(400, {"error": "invalid_grant"})
            _, challenge, redirect = got
            want = base64.urlsafe_b64encode(hashlib.sha256(f.get("code_verifier", "").encode()).digest()).decode().rstrip("=")
            if want != challenge or redirect != f.get("redirect_uri"):
                return self.reply(400, {"error": "invalid_grant", "error_description": "PKCE or redirect mismatch"})
            omit_account = kind == "codex" and st.pop("omit_codex_account", False)
            return self.reply(200, issue(kind, omit_account))
        if grant == "refresh_token":
            if st["refresh"].pop(f.get("refresh_token"), None) != kind:
                return self.reply(400, {"error": "invalid_grant", "error_description": "refresh token reused"})
            return self.reply(200, issue(kind))
        if grant == "urn:ietf:params:oauth:grant-type:device_code":
            st["device_polls"] += 1
            if st["device_polls"] == 1:
                return self.reply(400, {"error_description": "authorization_pending"})
            return self.reply(200, issue(kind))
        self.reply(400, {"error": "unsupported_grant_type"})

    def model_call(self, path, body):
        kind = "codex" if path.startswith("/backend-api/") else "grok"
        h = {k.lower(): v for k, v in self.headers.items()}
        gateway = h.get("x-fixture-gateway") == "keep-headers"
        if gateway:
            if self.bearer() != "fixture-gateway-token" or h.get("host") != "models.fixture.internal":
                return self.reply(403, {"error": {"message": "Gateway routing or authorization changed"}})
            if kind == "codex" and h.get("chatgpt-account-id") != "fixture-gateway-account":
                return self.reply(403, {"error": {"message": "Gateway account changed"}})
            visited = st.setdefault("gateway_requests", set())
            if kind not in visited:
                visited.add(kind)
                log(f"gateway {kind} 401")
                return self.reply(401, {"error": {"message": "Fixture requests refresh"}})
            log(f"gateway {kind} accepted")
        elif self.bearer() not in st["valid"]:
            log(f"responses {kind} 401")
            return self.reply(401, {"error": {"message": "Your authentication token has expired."}})
        if kind == "codex":
            account = "fixture-gateway-account" if gateway else "acct-e2e"
            log(f"responses codex account={h.get('chatgpt-account-id')} originator={h.get('originator')} beta={h.get('openai-beta')} session={'session_id' in h} effort={body.get('reasoning', {}).get('effort')} tier={body.get('service_tier')}")
            if (h.get("chatgpt-account-id") != account or
                h.get("accept") != "text/event-stream" or body.get("stream") is not True or
                body.get("store") is not False or body.get("parallel_tool_calls") is not True or
                (body.get("tools") and body.get("tool_choice") != "auto") or
                ("session_id" in h and body.get("prompt_cache_key") != h["session_id"])):
                return self.reply(400, {"error": {"message": "Incorrect Codex request shape"}})
            for item in body["input"]:
                if item.get("role") == "assistant" and (item.get("id") != "msg_1" or item.get("status") != "completed"):
                    return self.reply(400, {"error": {"message": "Incorrect Codex assistant replay"}})
        else:
            log(f"responses grok auth={h.get('x-xai-token-auth')} model={h.get('x-grok-model-override')} conv={'x-grok-conv-id' in h} reasoning={'reasoning' in body} cache_key={'prompt_cache_key' in body}")
            if not h.get("x-grok-client-version"):
                return self.reply(426, {"error": "Grok CLI client version required"})
        prompt = next((part["text"] for item in reversed(body["input"]) if item.get("role") == "user"
                       for part in item["content"] if part.get("type") == "input_text"), "")
        if prompt.startswith("fixture: "):
            log(f"{kind} {prompt}")
        if prompt in ("fixture: output-limit", "fixture: unsupported-output-limit"):
            limit = body.get("max_output_tokens")
            log(f"{kind} {prompt} max_output_tokens={limit}")
            if prompt == "fixture: unsupported-output-limit" and limit is not None:
                if kind == "codex":
                    return self.reply(400, {"detail": "Unsupported parameter: max_output_tokens"})
                return self.reply(400, {"error": {"code": "unsupported_parameter", "param": "max_output_tokens",
                                                 "message": "This model does not take an output limit"}})
        if prompt == "fixture: unrelated-bad-request":
            return self.reply(400, {"detail": "Unsupported parameter: store"})
        if prompt == "fixture: quota":
            code = "usage_limit_reached" if kind == "codex" else "usage_not_included"
            return self.reply(429, {"error": {"code": code, "message": "Plan quota"}}, headers=[("retry-after", "0")])
        if prompt == "fixture: content-filter":
            data = {"type": "response.incomplete", "response": {"status": "incomplete",
                    "incomplete_details": {"reason": "content_filter"}}}
            return self.reply(200, sse(data, event_only=kind == "grok"), "text/event-stream")
        if prompt in ("fixture: empty-stream", "fixture: transient-limit"):
            attempted = st.setdefault("attempted", set())
            attempt = (kind, prompt)
            if attempt not in attempted:
                attempted.add(attempt)
                if prompt == "fixture: transient-limit":
                    return self.reply(429, {"error": {"code": "rate_limit_exceeded"}}, headers=[("retry-after", "0")])
                return self.reply(200, sse({"type": "response.created"}), "text/event-stream", [("retry-after", "0")])
        self.send_response(200)
        if prompt != "fixture: stream-no-content-type":
            self.send_header("content-type", "text/event-stream")
        self.send_header("connection", "close")
        self.end_headers()
        if prompt == "fixture: stream-no-content-type":
            self.wfile.write(b"proxy-trace: fixture\r\nid\r\n")
        def emit(data):
            self.wfile.write(sse(data, event_only=kind == "grok"))
        text = f"hello from {kind}"
        emit({"type": "response.created", "response": {"id": "resp_1", "model": body["model"]}})
        emit({"type": "response.output_item.added", "output_index": 0, "item": {"type": "message", "id": "msg_1"}})
        emit({"type": "response.output_text.delta", "output_index": 0, "delta": text})
        if prompt == "fixture: partial-stream":
            return
        emit({"type": "response.output_item.done", "output_index": 0, "item": {"type": "message", "id": "msg_1", "content": [{"type": "output_text", "text": text}]}})
        emit({"type": "response.done" if kind == "grok" else "response.completed",
              "response": {"status": "completed", "usage": {"input_tokens": 10, "output_tokens": 4}}})
        self.wfile.flush()


server = ThreadingHTTPServer(("127.0.0.1", port), H)
if port == 0:
    port = server.server_port
    print(port, flush=True)
server.serve_forever()

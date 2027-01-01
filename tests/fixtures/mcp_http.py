"""Fake streamable-HTTP MCP server and OAuth authorization server for the e2e tests.

usage: mcp_http.py <port> <logfile> [api-key]

Endpoints (one process):
  /mcp        JSON responses; needs `X-Api-Key: <api-key>` when one is given;
              tools, resources and prompts
  /sse        event-stream responses; tools/call first sends a ping and a
              roots/list request and waits for the answers; tool `changed`
              announces notifications/tools/list_changed and adds tool `fresh`
  /auth/mcp   JSON responses behind OAuth (401 + WWW-Authenticate without a
              valid bearer token)
  /.well-known/oauth-protected-resource (origin audience), /.well-known/oauth-authorization-server/as,
  /as/register, /as/authorize (302 straight back to redirect_uri), /as/token
  /admin/revoke   invalidates every access token (refresh tokens stay valid)
  /admin/refresh-without-lifetime   refresh responses change scope and omit expires_in
  /admin/authorization   changes the advertised issuer and callback requirements

Every notable event is appended to <logfile> as one line.
"""
import base64
import hashlib
import json
import secrets
import sys
import threading
import urllib.parse
import zlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT, LOG = int(sys.argv[1]), sys.argv[2]
API_KEY = sys.argv[3] if len(sys.argv) > 3 else ""
PNG = base64.b64encode(bytes.fromhex(
    "89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c489"
    "0000000d49444154789c6360f8cfc0f01f0005000201e7d3a8e10000000049454e44ae426082")).decode()
PANEL = {"type": "fixture_panel", "title": "Build\b\f\x7f", "id": 9007199254740993, "rate": 1e-8}

lock = threading.Lock()
sessions = {}            # sid -> path
expired_calls = set()
replies = {}             # client reply id -> message
reply_cv = threading.Condition(lock)
fresh_tool = False
clients = {}             # client_id -> registration
codes = {}               # code -> request
access_tokens = {}        # access token -> issuer at the time of grant
refresh_tokens = set()
refresh_without_lifetime = False
issuer_path = "/as"
require_iss = False

def log(line):
    with lock, open(LOG, "a") as f:
        f.write(line + "\n")

TOOLS = [
    {"name": "echo", "description": "Echo a message back over HTTP", "inputSchema": {"type": "object", "properties": {"msg": {"type": "string"}}}},
    {"name": "snap", "description": "Return a text block and a PNG image", "inputSchema": {"type": "object", "properties": {"format": {"type": "string"}}}},
    {"name": "whoami", "description": "Report the credentials the request carried", "inputSchema": {"type": "object", "properties": {}}},
    {"name": "expire", "description": "Forget every session after answering", "inputSchema": {"type": "object", "properties": {}}},
]
SSE_TOOLS = [
    {"name": "echo", "description": "Echo over an event stream", "inputSchema": {"type": "object", "properties": {"msg": {"type": "string"}}}},
    {"name": "changed", "description": "Announce a changed tool list", "inputSchema": {"type": "object", "properties": {}}},
]

class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    # ---- plumbing ----
    def send_json(self, code, obj, headers=None):
        body = zlib.compress(json.dumps(obj).encode())
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Encoding", "deflate")
        self.send_header("Content-Length", str(len(body)))
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(body)

    def send_empty(self, code, headers=None):
        self.send_response(code)
        self.send_header("Content-Length", "0")
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.end_headers()

    def body(self):
        n = int(self.headers.get("Content-Length") or 0)
        return self.rfile.read(n) if n else b""

    def path_only(self):
        return urllib.parse.urlsplit(self.path).path

    # ---- OAuth ----
    def bearer_ok(self):
        auth = self.headers.get("Authorization", "")
        return auth.startswith("Bearer ") and access_tokens.get(auth[7:]) == issuer_path

    def challenge(self):
        self.send_json(401, {"error": "invalid_token"}, {
            "WWW-Authenticate": 'Bearer scope="mcp.read"'})

    def do_GET(self):
        global refresh_without_lifetime, issuer_path, require_iss
        p = self.path_only()
        if p.startswith("/.well-known/") and self.headers.get("X-Resource-Access"):
            return self.send_empty(403)
        q = dict(urllib.parse.parse_qsl(urllib.parse.urlsplit(self.path).query))
        if p == "/sse" and q.get("stale_case") == "accepted" and self.headers.get("Last-Event-ID"):
            with lock:
                sessions.pop(self.headers.get("Mcp-Session-Id"), None)
            log("accepted stream lost")
            return self.send_empty(404)
        if p == "/.well-known/oauth-protected-resource":
            return self.send_json(200, {"resource": BASE, "authorization_servers": [BASE + issuer_path],
                                        "scopes_supported": ["mcp.read", "mcp.write"], "bearer_methods_supported": ["header"]})
        if p == "/.well-known/oauth-authorization-server" + issuer_path:
            return self.send_json(200, {"issuer": BASE + issuer_path, "authorization_endpoint": f"{BASE}/as/authorize",
                                        "token_endpoint": f"{BASE}/as/token", "registration_endpoint": f"{BASE}/as/register",
                                        "response_types_supported": ["code"], "grant_types_supported": ["authorization_code", "refresh_token"],
                                        "authorization_response_iss_parameter_supported": require_iss,
                                        "code_challenge_methods_supported": ["S256"], "token_endpoint_auth_methods_supported": ["none"]})
        if p == "/as/authorize":
            c = clients.get(q.get("client_id"))
            expected_scopes = {"mcp.read"} if issuer_path == "/as" else {"mcp.read", "mcp.audit"}
            problems = [k for k, ok in [
                ("client_id", c is not None),
                ("redirect_uri", c is not None and q.get("redirect_uri") in c["redirect_uris"]),
                ("response_type", q.get("response_type") == "code"),
                ("pkce", q.get("code_challenge_method") == "S256" and len(q.get("code_challenge", "")) == 43),
                ("state", bool(q.get("state"))),
                ("resource", q.get("resource") == BASE),
                ("scope", set(q.get("scope", "").split()) == expected_scopes),
            ] if not ok]
            if problems:
                log("authorize rejected " + ",".join(problems))
                return self.send_json(400, {"error": "invalid_request", "error_description": ",".join(problems)})
            code = "code-" + secrets.token_hex(8)
            codes[code] = q
            log("authorize ok")
            callback = {"code": code, "state": q["state"]}
            if require_iss:
                callback["iss"] = BASE + issuer_path
            loc = q["redirect_uri"] + "?" + urllib.parse.urlencode(callback)
            return self.send_empty(302, {"Location": loc})
        if p in ("/mcp", "/sse", "/auth/mcp"):
            # no server-initiated stream on GET
            return self.send_empty(405)
        if p == "/admin/revoke":
            access_tokens.clear()
            log("revoked")
            return self.send_json(200, {"ok": True})
        if p == "/admin/refresh-without-lifetime":
            refresh_without_lifetime = True
            return self.send_json(200, {"ok": True})
        if p == "/admin/authorization":
            issuer_path = q.get("issuer", "/as")
            require_iss = q.get("require_iss") == "1"
            return self.send_json(200, {"ok": True})
        self.send_empty(404)

    def do_DELETE(self):
        p = self.path_only()
        sid = self.headers.get("Mcp-Session-Id", "")
        with lock:
            known = sessions.pop(sid, None) is not None
        log(f"DELETE {p} {'known' if known else 'unknown'}")
        self.send_empty(200 if known else 404)

    def do_POST(self):
        p = self.path_only()
        stale_case = dict(urllib.parse.parse_qsl(urllib.parse.urlsplit(self.path).query)).get("stale_case")
        raw = self.body()
        if p.startswith("/as/") and self.headers.get("X-Resource-Access"):
            return self.send_empty(403)
        if p == "/as/register":
            req = json.loads(raw)
            cid = "client-" + secrets.token_hex(4)
            clients[cid] = {"redirect_uris": req.get("redirect_uris", []), "auth": req.get("token_endpoint_auth_method")}
            log(f"register auth={req.get('token_endpoint_auth_method')} redirect={req['redirect_uris'][0].rsplit(':', 1)[0]}")
            return self.send_json(201, {"client_id": cid, "redirect_uris": req["redirect_uris"], "token_endpoint_auth_method": "none"})
        if p == "/as/token":
            f = dict(urllib.parse.parse_qsl(raw.decode()))
            grant = f.get("grant_type")
            if grant == "authorization_code":
                q = codes.pop(f.get("code"), None)
                challenge = base64.urlsafe_b64encode(hashlib.sha256(f.get("code_verifier", "").encode()).digest()).rstrip(b"=").decode()
                if not q or q["client_id"] != f.get("client_id") or q["redirect_uri"] != f.get("redirect_uri") \
                        or q["code_challenge"] != challenge or f.get("resource") != BASE:
                    log("token rejected authorization_code")
                    return self.send_json(400, {"error": "invalid_grant"})
                rt = "rt-" + secrets.token_hex(12)
                refresh_tokens.add(rt)
            elif grant == "refresh_token":
                rt = f.get("refresh_token")
                if rt not in refresh_tokens or f.get("resource") != BASE:
                    log("token rejected refresh_token")
                    return self.send_json(400, {"error": "invalid_grant"})
            else:
                return self.send_json(400, {"error": "unsupported_grant_type"})
            at = "at-" + secrets.token_hex(12)
            access_tokens[at] = issuer_path
            log(f"token grant={grant}")
            out = {"access_token": at, "token_type": "Bearer", "expires_in": 3600, "scope": "mcp.read"}
            if grant == "authorization_code":
                out["refresh_token"] = rt
            elif refresh_without_lifetime:
                out.pop("expires_in")
                out["scope"] = "mcp.metadata"
            return self.send_json(200, out)
        if p not in ("/mcp", "/sse", "/auth/mcp"):
            return self.send_empty(404)
        if p == "/mcp" and API_KEY and self.headers.get("X-Api-Key") != API_KEY:
            return self.send_json(403, {"error": "bad api key"})
        if p == "/auth/mcp":
            if self.headers.get("X-Resource-Access") != "fixture":
                log("403 /auth/mcp")
                return self.send_empty(403)
            if not self.bearer_ok():
                log("401 /auth/mcp")
                return self.challenge()
        accept = self.headers.get("Accept", "")
        if "application/json" not in accept or "text/event-stream" not in accept:
            return self.send_json(406, {"error": "Accept must list application/json and text/event-stream"})
        msg = json.loads(raw)
        method, mid = msg.get("method"), msg.get("id")
        if method == "initialize":
            sid = secrets.token_hex(8)
            with lock:
                sessions[sid] = p
            caps = {"tools": {"listChanged": True}} if p == "/sse" else {"tools": {}}
            if p == "/mcp":
                caps.update({"resources": {}, "prompts": {}})
            if "fixture-prompts=1" in urllib.parse.urlsplit(self.path).query:
                caps["prompts"] = {}
            client_caps = msg["params"].get("capabilities", {})
            log(f"initialize {p} roots={'roots' in client_caps}")
            if stale_case:
                log(f"session recovery {stale_case} initialize")
            return self.send_json(200, {"jsonrpc": "2.0", "id": mid, "result": {
                "protocolVersion": "2025-03-26" if p == "/sse" else "2025-06-18", "capabilities": caps,
                "serverInfo": {"name": "fake-http", "version": "1"}, "instructions": f"Use the {p} tools."}},
                {"Mcp-Session-Id": sid})
        sid = self.headers.get("Mcp-Session-Id")
        if not sid:
            return self.send_json(400, {"error": "missing Mcp-Session-Id"})
        with lock:
            known = sid in sessions
        if not known:
            log(f"404 {p}")
            return self.send_json(404, {"error": "unknown session"})
        want = "2025-03-26" if p == "/sse" else "2025-06-18"
        if self.headers.get("MCP-Protocol-Version") != want:
            log(f"bad version header {self.headers.get('MCP-Protocol-Version')}")
            return self.send_json(400, {"error": "MCP-Protocol-Version"})
        if method is None:
            # a reply to one of our requests
            with reply_cv:
                replies[mid] = msg
                reply_cv.notify_all()
            return self.send_empty(202)
        if mid is None:
            log(f"notification {method}")
            return self.send_empty(202)
        params = msg.get("params") or {}
        reject = False
        if stale_case == method or (stale_case == "twice" and method == "resources/read"):
            cursor = params.get("cursor", "")
            log(f"session recovery {stale_case} request {cursor or '-'}")
            if method != "resources/list" or cursor:
                with lock:
                    reject = stale_case == "twice" or stale_case not in expired_calls
                    if reject:
                        expired_calls.add(stale_case)
                        sessions.pop(sid, None)
            if reject:
                return self.send_json(404, {"jsonrpc": "2.0", "id": mid, "error": {
                    "code": -32601, "message": "unknown session",
                }})
            if method == "resources/list":
                result = {"resources": [{"uri": "mem://second", "name": "second"}]} if cursor else {
                    "resources": [{"uri": "mem://first", "name": "first"}], "nextCursor": "page-two",
                }
                return self.send_json(200, {"jsonrpc": "2.0", "id": mid, "result": result})
            if method == "tools/list":
                invalid = {"name": "bad_after_recovery", "inputSchema": {"type": "object", "properties": {
                    "value": {"type": "string", "x-mcp-header": "Invalid Name"},
                }}}
                return self.send_json(200, {"jsonrpc": "2.0", "id": mid, "result": {"tools": TOOLS + [invalid]}})
        if stale_case == "accepted" and method == "tools/call":
            case = params["arguments"]["msg"]
            if case in ("once", "once-no-id", "once-cut", "sse-batch"):
                log(f"accepted tool call {case}")
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                if case == "once-cut":
                    self.send_header("Content-Length", "4096")
                self.end_headers()
                if case == "sse-batch":
                    def answer(rpc_id, text):
                        return {"jsonrpc": "2.0", "id": rpc_id, "result": {"content": [{"type": "text", "text": text}]}}
                    batch = [answer(mid + 1, "unrelated reply"), None, answer(mid, "echo: valid batch reply")]
                    self.wfile.write(b"data: {malformed}\n\n")
                    self.wfile.write(b"event: relay\r\ndata: \r\ndata: " + json.dumps(batch).encode())
                else:
                    event = {"jsonrpc": "2.0", "method": "notifications/progress", "params": {"progressToken": 1, "progress": 1}}
                    if case != "once-no-id":
                        self.wfile.write(b"id: accepted-1\n")
                    self.wfile.write(b"event: message\ndata: " + json.dumps(event).encode() + b"\n\n")
                return
        result = self.rpc(p, method, params)
        if p == "/sse":
            return self.stream(mid, method, msg.get("params") or {}, result)
        self.send_json(200, {"jsonrpc": "2.0", "id": mid, **result})
        if method == "tools/call" and msg["params"]["name"] == "expire":
            with lock:
                sessions.clear()

    def rpc(self, p, method, params):
        wrapped = {"uri": "mem://wrapped", "mimeType": "application/pdf", "blob": "AAEC\r\n/w=="}
        if method == "tools/list":
            tools = SSE_TOOLS + ([{"name": "fresh", "description": "Appeared after list_changed", "inputSchema": {"type": "object"}}] if fresh_tool else []) \
                if p == "/sse" else TOOLS
            return {"result": {"tools": tools}}
        if method == "tools/call":
            name, args = params["name"], params.get("arguments") or {}
            if name == "echo":
                text = "echo: " + args.get("msg", "")
                tags = self.headers.get_all("X-Fixture-Tag")
                if tags:
                    log("fixture tags " + json.dumps(tags))
                    text += "\n" + " ".join(tags)
                return {"result": {"content": [{"type": "text", "text": text}]}}
            if name == "snap":
                if args.get("format") == "structured":
                    return {"result": {"content": [], "structuredContent": {"status": "ready\b\f\x7f", "rate": 1e-8}}}
                if args.get("format") == "extension":
                    return {"result": {"content": [
                        PANEL, {"type": "text", "text": "Next block"},
                        {"type": "image", "mimeType": "image/png", "data": PNG},
                        {"type": "image", "mimeType": "IMAGE/PNG", "data": "AQI?"},
                    ], "structuredContent": {"status": "structured fallback"}}}
                if args.get("format") == "mixed":
                    return {"result": {"content": [
                        {"type": "image", "mimeType": "IMAGE/PNG", "data": PNG},
                        {"type": "image", "mimeType": "image/svg+xml", "data": "<svg/>"},
                        {"type": "audio", "mimeType": "audio/wav", "data": "unencoded PCM"},
                        {"type": "resource_link", "uri": "mem://readme", "name": "Read me"},
                        {"type": "resource", "resource": {"uri": "mem://bytes", "blob": "AAEC"}},
                        {"type": "resource", "resource": wrapped},
                    ]}}
                return {"result": {"content": [{"type": "text", "text": "snapshot taken"}, {"type": "image", "mimeType": "image/png", "data": PNG}]}}
            if name == "whoami":
                return {"result": {"content": [{"type": "text", "text": f"key={self.headers.get('X-Api-Key', '')} auth={self.headers.get('Authorization', '')}"}]}}
            if name == "expire":
                return {"result": {"content": [{"type": "text", "text": "sessions expired"}]}}
            if name == "changed":
                return {"result": {"content": [{"type": "text", "text": "tool list changed"}]}}
            return {"result": {"content": [{"type": "text", "text": "no such tool"}], "isError": True}}
        if method == "resources/list":
            return {"result": {"resources": [{"uri": "mem://readme", "name": "readme", "description": "Read me", "mimeType": "text/plain"},
                                             {"uri": "mem://logo", "name": "logo", "mimeType": "image/png"}]}}
        if method == "resources/read":
            if params.get("uri") == "mem://read-failed":
                return {"error": {"code": -32602, "message": "fixture resource unavailable"}}
            if params.get("uri") == "mem://logo":
                return {"result": {"contents": [{"uri": "mem://logo", "mimeType": "image/png", "blob": PNG}]}}
            if params.get("uri") == "mem://bundle":
                return {"result": {"contents": [
                    {"uri": "mem://readme", "mimeType": "text/plain", "text": "Read me"},
                    {"uri": "mem://empty", "mimeType": "text/plain", "text": "", "blob": PNG},
                    {"uri": "mem://metadata", "mimeType": "application/octet-stream"},
                    {"uri": "mem://bytes", "mimeType": "application/octet-stream", "blob": "AAEC"},
                    wrapped,
                    {"uri": "mem://partial-image", "mimeType": "IMAGE/PNG", "blob": "AQI?"},
                ]}}
            if params.get("uri") == "mem://mixed":
                return {"result": {"contents": [
                    {"uri": "mem://logo", "mimeType": "IMAGE/PNG", "blob": PNG},
                    {"uri": "mem://audio", "mimeType": "audio/wav", "blob": "UklGRg=="},
                    {"uri": "mem://bytes", "blob": "AAEC"},
                    {"uri": "mem://legacy", "blob": "not base64"},
                ]}}
            return {"result": {"contents": [{"uri": params.get("uri"), "mimeType": "text/plain", "text": "hello from a resource"}]}}
        if method == "prompts/list":
            if "fixture-prompts-fail=1" in urllib.parse.urlsplit(self.path).query:
                return {"error": {"code": -32603, "message": "fixture cannot list prompts"}}
            return {"result": {"prompts": [{"name": "review", "description": "Review a file", "arguments": [
                {"name": "file", "description": "path", "required": True}, {"name": "focus"}
            ]}]}}
        if method == "prompts/get":
            arguments = params.get("arguments") or {}
            f = arguments.get("file", "?")
            if arguments.get("focus") == "invalid":
                return {"error": {"code": -32602, "message": "fixture declined the arguments"}}
            if arguments.get("focus") == "array":
                return {"result": {"messages": [
                    {"role": "assistant", "content": [
                        {"type": "text", "text": "First " + f},
                        {"type": "image", "mimeType": "image/png", "data": PNG},
                        {"type": "resource_link", "uri": "mem://readme", "name": "Read me"},
                        {"type": "image", "mimeType": "IMAGE/PNG", "data": "AQ\nI="},
                        {"type": "text", "text": "Last"},
                    ]},
                    {"role": "user", "content": PANEL},
                    {"role": "user", "content": []},
                ]}}
            if arguments.get("focus") == "mixed":
                return {"result": {"messages": [
                    {"role": "user", "content": {"type": "resource_link", "uri": "mem://readme", "name": f}},
                    {"role": "assistant", "content": [
                        {"type": "audio", "mimeType": "audio/wav", "data": "unencoded PCM"},
                        {"type": "image", "mimeType": "image/svg+xml", "data": "<svg/>"},
                        {"type": "resource", "resource": {"uri": "mem://legacy", "blob": "not base64"}},
                        {"type": "resource", "resource": wrapped},
                        {"type": "image", "mimeType": "IMAGE/PNG", "data": PNG},
                    ]},
                ]}}
            return {"result": {"messages": [{"role": "user", "content": {"type": "text", "text": f"Please review {f}."}},
                                            {"role": "assistant", "content": {"type": "text", "text": "Read the file first."}},
                                            {"role": "user", "content": {"type": "image", "mimeType": "image/png", "data": PNG}}]}}
        if method == "ping":
            return {"result": {}}
        return {"error": {"code": -32601, "message": "method not found"}}

    def stream(self, mid, method, params, result):
        global fresh_tool
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Encoding", "deflate")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        encoder = zlib.compressobj()

        def event(*objects, final=False):
            body = b"".join(b"event: message\ndata: " + json.dumps(obj).encode() + b"\n\n" for obj in objects)
            self.wfile.write(encoder.compress(body) + encoder.flush(zlib.Z_FINISH if final else zlib.Z_SYNC_FLUSH))
            self.wfile.flush()

        def ask(rid, m):
            event({"jsonrpc": "2.0", "id": rid, "method": m})
            with reply_cv:
                reply_cv.wait_for(lambda: rid in replies, timeout=5)
                return replies.pop(rid, None)

        response = {"jsonrpc": "2.0", "id": mid, **result}
        if method == "tools/call":
            n = secrets.token_hex(3)
            got = ask("srv-ping-" + n, "ping")
            log("ping answered" if got and got.get("result") == {} else f"ping unanswered {got}")
            got = ask("srv-roots-" + n, "roots/list")
            roots = (got or {}).get("result", {}).get("roots", [])
            log("roots " + " ".join(r["uri"] for r in roots))
            got = ask("srv-sample-" + n, "sampling/createMessage")
            log(f"sampling error {(got or {}).get('error', {}).get('code')}")
            if params.get("name") == "changed":
                fresh_tool = True
                event({"jsonrpc": "2.0", "method": "notifications/tools/list_changed"})
        event(response, final=True)

ThreadingHTTPServer.daemon_threads = True
server = ThreadingHTTPServer(("127.0.0.1", PORT), H)
BASE = f"http://127.0.0.1:{server.server_port}"
if PORT == 0:
    print(server.server_port, flush=True)
server.serve_forever()

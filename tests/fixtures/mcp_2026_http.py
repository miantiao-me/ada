"""Strict MCP 2026-07-28 Streamable HTTP + OAuth server for e2e tests.

usage: mcp_2026_http.py <port> <logfile>

Endpoints:
  /mcp            Stateless 2026-07-28 endpoint:
                  - Rejects DELETE/GET with 405, never sets Mcp-Session-Id
                  - Strictly validates MCP-Protocol-Version, Mcp-Method, Mcp-Name
                    (with =?base64?...?= decoding), and Mcp-Param-* (x-mcp-header),
                    returning HTTP 400 + -32020 HeaderMismatch on mismatch
                  - Includes an invalid x-mcp-header tool (`bad_header_tool`) to verify
                    client exclusion
                  - Tool `sql`: uses x-mcp-header (`Region`, `Limit`, `Dry-Run`)
                  - Tool `evolving`: schema adds `x-mcp-header: Tenant` after first
                    HeaderMismatch (-32020) so client refreshes tools/list and retries
                  - Tool `mrtr`: MRTR input_required -> roots/list + opaque requestState
                  - Tool `async_job`: Tasks extension (resultType: "task" -> tasks/get)
                  - Tool `publish_change`: pushes notifications/tools/list_changed over
                    active `subscriptions/listen` SSE stream
                  - Resources with ttlMs caching (counter increments on each server read)
  /auth/mcp       Protected 2026-07-28 endpoint with OAuth:
                  - AS advertises authorization_response_iss_parameter_supported=true,
                    client_id_metadata_document_supported=true, S256 PKCE
                  - Checks DCR includes application_type="native"
                  - Accepts CIMD client_id URL without DCR
                  - Returns 403 insufficient_scope (scope="mcp.write") on `write_op`
                    until the token has `mcp.write`
"""
import base64
import hashlib
import json
import secrets
import socket
import sys
import threading
import time
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT, LOG = int(sys.argv[1]), sys.argv[2]

lock = threading.Lock()
sub_cond = threading.Condition(lock)
sub_events = []      # list of (method, subscription variant)
fresh_tool = False
evolving_v2 = False
sql_rejected_once = False
resource_reads = 0
resource_revision = 1
version_probes = {}

# OAuth state
clients = {}         # client_id -> {redirect_uris, application_type}
codes = {}           # code -> query dict
tokens = {}          # access_token -> scope string
tasks = {}

def log(line):
    with lock, open(LOG, "a") as f:
        f.write(line + "\n")

def decode_header_val(raw):
    if raw is None:
        return None
    if raw.startswith("=?base64?") and raw.endswith("?="):
        b64 = raw[len("=?base64?"):-2]
        return base64.b64decode(b64).decode("utf-8")
    return raw

def current_tools():
    evolving_schema = {
        "type": "object",
        "properties": {"tenant": {"type": "string", **({"x-mcp-header": "Tenant"} if evolving_v2 else {})}},
    }
    out = [
        {
            "name": "sql",
            "description": "Run query with x-mcp-header params",
            "inputSchema": {
                "type": "object",
                "properties": {
                    "region": {"type": "string", "x-mcp-header": "Region"},
                    "opts": {
                        "type": "object",
                        "properties": {
                            "limit": {"type": "integer", "x-mcp-header": "Limit"},
                            "dry": {"type": "boolean", "x-mcp-header": "Dry"},
                        },
                    },
                },
            },
        },
        {
            "name": "bad_header_tool",
            "description": "Invalid x-mcp-header on number type (must be excluded)",
            "inputSchema": {"type": "object", "properties": {"n": {"type": "number", "x-mcp-header": "BadNum"}}},
        },
        {
            "name": "evolving",
            "description": "Schema changes to require Mcp-Param-Tenant",
            "inputSchema": evolving_schema,
        },
        {
            "name": "mrtr",
            "description": "Multi round-trip request for roots",
            "inputSchema": {"type": "object", "properties": {}},
        },
        {
            "name": "async_job",
            "description": "Long-running MCP task",
            "inputSchema": {"type": "object", "properties": {"x": {"type": "string"}}},
        },
        {
            "name": "publish_change",
            "description": "Push tools/list_changed over subscriptions/listen",
            "inputSchema": {"type": "object", "properties": {"subscription": {"type": "string"}}},
        },
        {
            "name": "write_op",
            "description": "Requires mcp.write OAuth scope on /auth/mcp",
            "inputSchema": {"type": "object", "properties": {}},
        },
    ]
    if fresh_tool:
        out.append({"name": "fresh_http26", "description": "Added via HTTP subscriptions/listen", "inputSchema": {"type": "object", "properties": {}}})
    return out

class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def send_json(self, code, obj, headers=None):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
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

    def do_GET(self):
        p = self.path_only()
        q = dict(urllib.parse.parse_qsl(urllib.parse.urlsplit(self.path).query))
        if p == "/mcp" and self.headers.get("Last-Event-ID") == "catalog-changed":
            log("subscribe26 resumed the stream")
            return self.send_empty(405)
        if p == "/mcp" and self.headers.get("Last-Event-ID") == "sql-accepted":
            log("sql26 resumed the call")
            return self.send_empty(405)
        if p == "/.well-known/oauth-protected-resource/auth/mcp":
            return self.send_json(200, {
                "resource": f"{BASE}/auth/mcp",
                "authorization_servers": [f"{BASE}/as"],
                "scopes_supported": ["mcp.read"],
                "bearer_methods_supported": ["header"],
            })
        if p == "/.well-known/oauth-authorization-server/as":
            return self.send_json(200, {
                "issuer": f"{BASE}/as",
                "authorization_endpoint": f"{BASE}/as/authorize",
                "token_endpoint": f"{BASE}/as/token",
                "registration_endpoint": f"{BASE}/as/register",
                "response_types_supported": ["code"],
                "grant_types_supported": ["authorization_code", "refresh_token"],
                "code_challenge_methods_supported": ["S256"],
                "token_endpoint_auth_methods_supported": ["none"],
                "authorization_response_iss_parameter_supported": True,
                "client_id_metadata_document_supported": True,
            })
        if p == "/as/authorize":
            cid = q.get("client_id", "")
            # Accept either registered client or HTTPS CIMD URL
            is_cimd = cid.startswith("https://") and "/" in cid[8:]
            c = clients.get(cid)
            ok = (is_cimd or (c is not None and q.get("redirect_uri") in c["redirect_uris"])) \
                and q.get("response_type") == "code" \
                and q.get("code_challenge_method") == "S256" \
                and bool(q.get("state")) \
                and q.get("resource") == f"{BASE}/auth/mcp"
            if not ok:
                log(f"authorize26 rejected cid={cid}")
                return self.send_json(400, {"error": "invalid_request"})
            code = "c26-" + secrets.token_hex(6)
            codes[code] = q
            log(f"authorize26 ok cimd={is_cimd} scope={q.get('scope', '')}")
            # Include RFC 9207 `iss` parameter!
            loc = q["redirect_uri"] + "?" + urllib.parse.urlencode({
                "code": code,
                "state": q["state"],
                "iss": f"{BASE}/as",
            })
            return self.send_empty(302, {"Location": loc})
        if p in ("/mcp", "/auth/mcp"):
            return self.send_empty(405)
        self.send_empty(404)

    def do_DELETE(self):
        log(f"DELETE {self.path_only()}")
        self.send_empty(405)

    def do_POST(self):
        global fresh_tool, evolving_v2, resource_reads, resource_revision, sql_rejected_once
        p = self.path_only()
        query = urllib.parse.parse_qs(urllib.parse.urlsplit(self.path).query)
        defer_results = query.get("deferred") == ["1"]
        catalog_input = query.get("catalog-input") == ["1"]
        version_case = query.get("versions", [""])[0]
        raw = self.body()
        if p == "/as/register":
            req = json.loads(raw)
            cid = "c26-" + secrets.token_hex(4)
            clients[cid] = {"redirect_uris": req.get("redirect_uris", []), "application_type": req.get("application_type")}
            log(f"register26 app_type={req.get('application_type')}")
            return self.send_json(201, {"client_id": cid, "redirect_uris": req["redirect_uris"], "token_endpoint_auth_method": "none"})
        if p == "/as/token":
            f = dict(urllib.parse.parse_qsl(raw.decode()))
            if f.get("grant_type") != "authorization_code":
                return self.send_json(400, {"error": "unsupported_grant_type"})
            q = codes.pop(f.get("code"), None)
            ch = base64.urlsafe_b64encode(hashlib.sha256(f.get("code_verifier", "").encode()).digest()).rstrip(b"=").decode()
            if not q or q["client_id"] != f.get("client_id") or q["code_challenge"] != ch or f.get("resource") != f"{BASE}/auth/mcp":
                return self.send_json(400, {"error": "invalid_grant"})
            at = "at26-" + secrets.token_hex(8)
            scope = q.get("scope", "mcp.read")
            tokens[at] = scope
            log(f"token26 scope={scope}")
            return self.send_json(200, {"access_token": at, "token_type": "Bearer", "expires_in": 3600, "scope": scope})

        if p not in ("/mcp", "/auth/mcp"):
            return self.send_empty(404)

        tok_scope = ""
        if p == "/auth/mcp":
            auth = self.headers.get("Authorization", "")
            if not auth.startswith("Bearer ") or auth[7:] not in tokens:
                return self.send_json(401, {"error": "invalid_token"}, {
                    "WWW-Authenticate": f'Bearer resource_metadata="{BASE}/.well-known/oauth-protected-resource/auth/mcp", scope="mcp.read"',
                })
            tok_scope = tokens[auth[7:]]

        msg = json.loads(raw)
        method, mid, params = msg.get("method"), msg.get("id"), msg.get("params") or {}
        if method == "initialize":
            if version_case:
                log(f"version26 {version_case} legacy initialize")
            return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {"code": -32601, "message": "initialize not supported"}})

        # Validate required 2026-07-28 headers & _meta
        meta = params.get("_meta") or {}
        body_ver = meta.get("io.modelcontextprotocol/protocolVersion")
        hdr_ver = self.headers.get("MCP-Protocol-Version")
        hdr_method = self.headers.get("Mcp-Method")
        if not hdr_ver or not hdr_method or hdr_ver != body_ver or hdr_method != method:
            return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {"code": -32020, "message": "HeaderMismatch: version or method header"}})
        if body_ver != "2026-07-28":
            return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {
                "code": -32022, "message": "Unsupported protocol version",
                "data": {"supported": ["2026-07-28"], "requested": body_ver},
            }})

        if method in ("tools/call", "resources/read", "prompts/get"):
            want_name = params.get("uri") if method == "resources/read" else params.get("name")
            got_name = decode_header_val(self.headers.get("Mcp-Name"))
            if got_name != want_name:
                return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {
                    "code": -32020, "message": f"HeaderMismatch: Mcp-Name '{got_name}' != '{want_name}'",
                }})

        def ok_res(res):
            res.setdefault("_meta", {})["io.modelcontextprotocol/serverInfo"] = {"name": "http-2026", "version": "2.0"}
            return self.send_json(200, {"jsonrpc": "2.0", "id": mid, "result": res})

        if version_case and method in ("server/discover", "resources/read"):
            item = params.get("uri", "discover")
            with lock:
                probe = version_probes.setdefault(version_case, {})
                probe[item] = probe.get(item, 0) + 1
                count, warmed = probe[item], "mem://warm" in probe
            log(f"version26 {version_case} {item} {count}")
            if method == "server/discover":
                if version_case == "initial-disconnect":
                    self.close_connection = True
                    self.connection.shutdown(socket.SHUT_RDWR)
                    self.connection.close()
                    return
                if version_case in ("initial-unauthorized", "initial-forbidden"):
                    status = 401 if version_case == "initial-unauthorized" else 403
                    return self.send_json(status, {"error": "authorization required"})
                if version_case == "initial-incompatible":
                    return ok_res({"resultType": "complete", "supportedVersions": ["2030-01-01"]})
                if version_case in ("initial-bounded", "initial-rejected"):
                    supported = ["2026-07-28"] if version_case == "initial-bounded" else ["2030-01-01"]
                    return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {
                        "code": -32022, "message": "Requested version not supported",
                        "data": {"supported": supported, "requested": body_ver},
                    }})
                if version_case == "initial-capabilities":
                    return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {
                        "code": -32021, "message": "Missing client capability",
                    }})
                if version_case == "stale" and count == 2:
                    return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {
                        "code": -32603, "message": "Temporary discovery failure",
                    }})
                caps = {"resources": {}}
                if warmed:
                    caps["prompts"] = {}
                return ok_res({"resultType": "complete", "supportedVersions": ["2026-07-28"],
                               "capabilities": caps, "ttlMs": 0 if version_case == "zero" else 10.5})
            if item == "mem://retry" and count == 1:
                return ok_res({"resultType": "input_required", "requestState": "version-retry-state",
                               "inputRequests": {"root": {"method": "roots/list", "params": {}}}})
            if item in ("mem://unavailable", "mem://bounded") or (item == "mem://retry" and count == 2):
                supported = ["2025-11-25"] if item == "mem://unavailable" else ["2026-07-28"]
                return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {
                    "code": -32022, "message": "Server requires another protocol version",
                    "data": {"supported": supported, "requested": body_ver},
                }})
            if item == "mem://warm":
                time.sleep(0.05)
                content = "warmed"
            else:
                root = params["inputResponses"]["root"]["roots"][0]["uri"]
                content = "version recovered " + params["requestState"] + " " + root
            return ok_res({"resultType": "complete", "contents": [{"uri": item, "text": content}]})

        def result_or_task(res):
            if not defer_results:
                return ok_res(res)
            tid = secrets.token_hex(8)
            tasks[tid] = {"n": 0, "result": res}
            return ok_res({"resultType": "task", "taskId": tid, "status": "working",
                           "ttlMs": 1, "pollIntervalMs": 20})

        if method == "server/discover":
            log(f"discover26 {p}")
            return ok_res({
                "resultType": "complete",
                "supportedVersions": ["2026-07-28"],
                "capabilities": {
                    "tools": {"listChanged": True},
                    "resources": {"listChanged": True},
                    "prompts": {"listChanged": True},
                    "extensions": {"io.modelcontextprotocol/tasks": {}},
                },
                "instructions": "Modern 2026-07-28 HTTP server.",
                "ttlMs": 60000,
                "cacheScope": "public",
            })

        if method == "subscriptions/listen":
            log(f"subscribe26 {p} id={mid}")
            filters = params.get("notifications", {})
            subscriptions = {"notifications/tools/list_changed": "toolsListChanged",
                             "notifications/resources/list_changed": "resourcesListChanged",
                             "notifications/prompts/list_changed": "promptsListChanged"}
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.send_header("X-Accel-Buffering", "no")
            self.end_headers()
            try:
                ack = {
                    "jsonrpc": "2.0",
                    "method": "notifications/subscriptions/acknowledged",
                    "params": {"_meta": {"io.modelcontextprotocol/subscriptionId": mid}, "notifications": filters},
                }
                self.wfile.write(b": keepalive\n\nevent: message\ndata: " + json.dumps(ack).encode() + b"\n\n")
                self.wfile.flush()
                seen = 0
                while True:
                    with sub_cond:
                        if seen >= len(sub_events):
                            sub_cond.wait(timeout=1.0)
                        pending = sub_events[seen:]
                        seen = len(sub_events)
                    for ev_m, variant in pending:
                        if not filters.get(subscriptions[ev_m]):
                            continue
                        notice_id = {"other": mid + 100, "string": str(mid)}.get(variant, mid)
                        ev_p = {} if variant == "missing" else {"_meta": {"io.modelcontextprotocol/subscriptionId": notice_id}}
                        ev = {"jsonrpc": "2.0", "method": ev_m, "params": ev_p}
                        if variant == "valid":
                            self.wfile.write(b"data: {invalid}\n\nid: catalog-changed\nevent: catalog\n")
                        self.wfile.write(b"data: " + json.dumps(ev).encode() + b"\n\n")
                        self.wfile.flush()
                        if variant == "valid" and ev_m == "notifications/prompts/list_changed":
                            return
            except (BrokenPipeError, ConnectionResetError, OSError):
                return
            return

        if catalog_input and method in ("tools/list", "resources/list", "prompts/list"):
            key = method.split("/")[0]
            first = {
                "tools": {"name": "first", "inputSchema": {"type": "object"}},
                "resources": {"uri": "mem://first", "name": "first"},
                "prompts": {"name": "first"},
            }
            page = {"resultType": "complete", "ttlMs": 60000, "cacheScope": "public"}
            cursor, state = params.get("cursor"), params.get("requestState")
            if cursor is None and state is None:
                return ok_res(dict(page, nextCursor="catalog-tail", **{key: [first[key]]}))
            if cursor == "catalog-tail":
                if state is None:
                    return ok_res({"resultType": "input_required", "requestState": "catalog-roots",
                                   "inputRequests": {"root": {"method": "roots/list", "params": {}}}})
                if state == "catalog-roots":
                    roots = params.get("inputResponses", {}).get("root", {}).get("roots", [])
                    if roots and roots[0]["uri"].endswith("/w-mcp-catalog-input") and roots[0]["name"] == "w-mcp-catalog-input":
                        return ok_res({"resultType": "input_required", "requestState": "catalog-complete"})
                if state == "catalog-complete" and "inputResponses" not in params:
                    tool = next(tool for tool in current_tools() if tool["name"] == "sql")
                    tail = {
                        "tools": dict(tool, description="Context query"),
                        "resources": {"uri": "mem://context", "name": "context"},
                        "prompts": {"name": "review", "description": "Context review"},
                    }
                    log(f"catalog26 complete {method}")
                    return ok_res(dict(page, **{key: [tail[key]]}))
            return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {
                "code": -32602, "message": "Expected the catalog cursor, roots and current request state",
            }})

        if method == "tools/list":
            log(f"list26 {p}")
            return result_or_task({
                "resultType": "complete",
                "tools": current_tools(),
                "ttlMs": 60000,
                "cacheScope": "private" if p == "/auth/mcp" else "public",
            })

        if method == "resources/list":
            return result_or_task({
                "resultType": "complete",
                "resources": [{"uri": "mem://count", "name": f"count-v{resource_revision}", "mimeType": "text/plain"}],
                "ttlMs": 60000,
                "cacheScope": "public",
            })

        if method == "resources/read":
            if params["uri"] == "mem://request-context":
                if "inputResponses" not in params:
                    log("resource input request")
                    return ok_res({"resultType": "input_required", "requestState": "resource-state",
                                   "inputRequests": {"root": {"method": "roots/list", "params": {}}}})
                root = params["inputResponses"]["root"]["roots"][0]["uri"]
                return ok_res({"resultType": "complete", "ttlMs": 60000,
                               "contents": [{"uri": params["uri"], "text": root + " " + params["requestState"]}]})
            with lock:
                resource_reads += 1
                n = resource_reads
            return result_or_task({
                "resultType": "complete",
                "contents": [{"uri": params.get("uri"), "mimeType": "text/plain", "text": f"read#{n}"}],
                "ttlMs": 60000,
                "cacheScope": "public",
            })

        if method == "prompts/list":
            return result_or_task({"resultType": "complete", "ttlMs": 60000,
                           "prompts": [{"name": "review", "arguments": [
                               {"name": f"arg{resource_revision}", "required": True}]}]})

        if method == "prompts/get":
            if defer_results and params["name"] == "denied":
                return ok_res({"resultType": "task", "taskId": "failed-prompt", "status": "failed",
                               "error": {"code": -32041, "message": "backend refused"}})
            if defer_results and params["name"] == "cancelled":
                return ok_res({"resultType": "task", "taskId": "cancelled-prompt", "status": "cancelled",
                               "statusMessage": "Prompt job was cancelled"})
            if defer_results and params["name"] == "unsupported":
                return ok_res({"resultType": "task", "taskId": "unsupported-prompt", "status": "input_required",
                               "inputRequests": {"other": {"method": "fixture/input", "params": {}}}})
            if defer_results and params["name"] == "inline":
                return ok_res({"resultType": "task", "taskId": "inline-prompt", "status": "completed",
                               "result": {"messages": [{"role": "assistant", "content": {
                                   "type": "fixture_task_detail", "value": 9007199254740993,
                               }}]}})
            return result_or_task({"resultType": "complete", "messages": [{"role": "user", "content": {
                "type": "text", "text": "review " + json.dumps(params["arguments"], sort_keys=True),
            }}]})

        if method == "tools/call":
            name, args = params.get("name"), params.get("arguments") or {}
            if name == "write_op" and p == "/auth/mcp":
                if "mcp.write" not in tok_scope.split():
                    return self.send_json(403, {"error": "insufficient_scope"}, {
                        "WWW-Authenticate": 'Bearer error="insufficient_scope", scope="mcp.write", error_description="Write permission required"',
                    })
                return ok_res({"resultType": "complete", "content": [{"type": "text", "text": f"write ok scopes={tok_scope}"}]})

            if name == "sql":
                region = decode_header_val(self.headers.get("Mcp-Param-Region"))
                limit = decode_header_val(self.headers.get("Mcp-Param-Limit"))
                dry = decode_header_val(self.headers.get("Mcp-Param-Dry"))
                want_region = args.get("region")
                opts = args.get("opts") or {}
                want_limit = str(opts["limit"]) if "limit" in opts and opts["limit"] is not None else None
                want_dry = ("true" if opts["dry"] else "false") if "dry" in opts and opts["dry"] is not None else None
                if region != want_region or limit != want_limit or dry != want_dry:
                    log(f"sql26 header_mismatch region={region}")
                    return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {
                        "code": -32020, "message": f"HeaderMismatch: region={region} limit={limit} dry={dry}",
                    }})
                if region == "retry-once":
                    with lock:
                        reject = not sql_rejected_once
                        sql_rejected_once = True
                    if reject:
                        log("sql26 rejected_once")
                        return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {
                            "code": -32020, "message": "HeaderMismatch: refresh required",
                        }})
                log(f"sql26 region={region} raw_region={self.headers.get('Mcp-Param-Region')} limit={limit} dry={dry}")
                if region == "sse-drop":
                    self.send_response(200)
                    self.send_header("Content-Type", "text/event-stream")
                    self.end_headers()
                    self.wfile.write(b"id: sql-accepted\n\n")
                    return
                return ok_res({"resultType": "complete", "content": [{"type": "text", "text": f"sql ok region={region} limit={limit} dry={dry}"}]})

            if name == "evolving":
                tenant = decode_header_val(self.headers.get("Mcp-Param-Tenant"))
                if tenant != args.get("tenant"):
                    with lock:
                        evolving_v2 = True
                    log("evolving26 header_mismatch")
                    return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {
                        "code": -32020, "message": "HeaderMismatch: missing Mcp-Param-Tenant",
                    }})
                log(f"evolving26 ok tenant={tenant}")
                return ok_res({"resultType": "complete", "content": [{"type": "text", "text": f"evolving ok tenant={tenant}"}]})

            if name == "mrtr":
                ir = params.get("inputResponses")
                rs = params.get("requestState")
                if not ir:
                    return ok_res({
                        "resultType": "input_required",
                        "inputRequests": {"r": {"method": "roots/list", "params": {}}},
                        "requestState": "http-state-99",
                    })
                roots = ir.get("r", {}).get("roots", [])
                return ok_res({"resultType": "complete", "content": [{"type": "text", "text": f"http-mrtr state={rs} root={roots[0]['uri'] if roots else ''}"}]})

            if name == "async_job":
                tid = "htask-1"
                tasks[tid] = {"n": 0, "result": {"resultType": "complete", "content": [
                    {"type": "fixture_task_detail", "status": "ready"},
                    {"type": "text", "text": f"http-task done x={args.get('x', '')}"},
                ]}}
                return ok_res({
                    "resultType": "task",
                    "taskId": tid,
                    "status": "working",
                    "createdAt": "2026-12-04T00:00:00Z",
                    "lastUpdatedAt": "2026-12-04T00:00:00Z",
                    "ttlMs": 30000,
                    "pollIntervalMs": 30,
                })

            if name == "publish_change":
                with sub_cond:
                    fresh_tool = True
                    resource_revision += 1
                    sub_events.extend((method, args.get("subscription")) for method in
                                      ("notifications/tools/list_changed", "notifications/resources/list_changed",
                                       "notifications/prompts/list_changed"))
                    sub_cond.notify_all()
                time.sleep(0.05)
                return ok_res({"resultType": "complete", "content": [{"type": "text", "text": "published"}]})

            return self.send_json(404, {"jsonrpc": "2.0", "id": mid, "error": {"code": -32602, "message": "unknown tool"}})

        if method == "tasks/get":
            tid = params.get("taskId")
            t = tasks.get(tid)
            if not t:
                return self.send_json(400, {"jsonrpc": "2.0", "id": mid, "error": {"code": -32602, "message": "unknown task"}})
            t["n"] += 1
            if t["n"] < 2:
                return ok_res({
                    "resultType": "complete", "taskId": tid, "status": "working",
                    "createdAt": "2026-12-04T00:00:00Z", "lastUpdatedAt": "2026-12-04T00:00:01Z",
                    "ttlMs": 30000, "pollIntervalMs": 30,
                })
            return ok_res({
                "resultType": "complete", "taskId": tid, "status": "completed",
                "createdAt": "2026-12-04T00:00:00Z", "lastUpdatedAt": "2026-12-04T00:00:02Z",
                "ttlMs": 30000,
                "result": t["result"],
            })

        if method == "tasks/cancel":
            tid = params["taskId"]
            log(f"task cancelled {tid}")
            return ok_res({"resultType": "complete", "taskId": tid, "status": "cancelled"})

        return self.send_json(404, {"jsonrpc": "2.0", "id": mid, "error": {"code": -32601, "message": "method not found"}})

ThreadingHTTPServer.daemon_threads = True
server = ThreadingHTTPServer(("127.0.0.1", PORT), H)
BASE = f"http://127.0.0.1:{server.server_port}"
if PORT == 0:
    print(server.server_port, flush=True)
server.serve_forever()

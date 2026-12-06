#!/usr/bin/env python3
"""Strict MCP 2026-07-28 stdio server for e2e tests.

Rejects legacy `initialize`, requires `_meta.io.modelcontextprotocol/*` on every
request, implements `server/discover`, `subscriptions/listen` (with
`io.modelcontextprotocol/subscriptionId`), MRTR (`resultType: "input_required"`
asking for `roots/list` + opaque `requestState`), and the Tasks extension
(`resultType: "task"`, `tasks/get`, `tasks/update`, `tasks/cancel`).
"""
import json, sys

sub_id = None
fresh_tool = False
tasks = {}

def base_tools():
    tools = [
        {"name": "echo", "description": "Echo a message (2026-07-28)", "inputSchema": {"type": "object", "properties": {"msg": {"type": "string"}}}},
        {"name": "mrtr_roots", "description": "Ask for roots via MRTR", "inputSchema": {"type": "object", "properties": {"tag": {"type": "string"}}}},
        {"name": "slow_task", "description": "Async MCP task with input_required + completion", "inputSchema": {"type": "object", "properties": {"val": {"type": "string"}}}},
        {"name": "trigger_change", "description": "Emit subscription tools/list_changed", "inputSchema": {"type": "object", "properties": {"subscription": {"type": "string"}}}},
    ]
    if fresh_tool:
        tools.append({"name": "fresh26", "description": "Added via subscriptions/listen", "inputSchema": {"type": "object", "properties": {}}})
    return tools

def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

def reply(mid, result=None, error=None):
    msg = {"jsonrpc": "2.0", "id": mid}
    if error is not None:
        msg["error"] = error
    else:
        if "_meta" not in result:
            result["_meta"] = {}
        result["_meta"]["io.modelcontextprotocol/serverInfo"] = {"name": "stdio-2026", "version": "2.0"}
        msg["result"] = result
    send(msg)

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    m, mid, params = req.get("method"), req.get("id"), req.get("params") or {}
    if mid is None:
        # Notification (e.g. notifications/cancelled)
        if m == "notifications/cancelled" and params.get("requestId") == sub_id:
            sub_id = None
        continue

    if m == "initialize":
        reply(mid, error={"code": -32601, "message": "initialize removed in 2026-07-28"})
        continue

    meta = params.get("_meta") or {}
    ver = meta.get("io.modelcontextprotocol/protocolVersion")
    caps = meta.get("io.modelcontextprotocol/clientCapabilities")
    if ver is None or caps is None:
        reply(mid, error={"code": -32602, "message": "missing required _meta fields"})
        continue
    if ver != "2026-07-28":
        reply(mid, error={"code": -32022, "message": "Unsupported protocol version", "data": {"supported": ["2026-07-28"], "requested": ver}})
        continue

    if m == "server/discover":
        reply(mid, {
            "resultType": "complete",
            "supportedVersions": ["2026-07-28"],
            "capabilities": {
                "tools": {"listChanged": True},
                "extensions": {"io.modelcontextprotocol/tasks": {}},
            },
            "instructions": "Modern 2026-07-28 stdio server.",
            "ttlMs": 60000,
            "cacheScope": "public",
        })
    elif m == "subscriptions/listen":
        sub_id = mid
        send({
            "jsonrpc": "2.0",
            "method": "notifications/subscriptions/acknowledged",
            "params": {
                "_meta": {"io.modelcontextprotocol/subscriptionId": mid},
                "notifications": {"toolsListChanged": True},
            },
        })
    elif m == "tools/list":
        reply(mid, {"resultType": "complete", "tools": base_tools(), "ttlMs": 60000, "cacheScope": "public"})
    elif m == "tools/call":
        name, args = params.get("name"), params.get("arguments") or {}
        if name == "echo":
            reply(mid, {"resultType": "complete", "content": [{"type": "text", "text": "2026-echo: " + args.get("msg", "")}]})
        elif name == "mrtr_roots":
            ir = params.get("inputResponses")
            rs = params.get("requestState")
            if not ir:
                reply(mid, {
                    "resultType": "input_required",
                    "inputRequests": {"need_roots": {"method": "roots/list", "params": {}}},
                    "requestState": "opaque-state-42",
                })
            else:
                roots = ir.get("need_roots", {}).get("roots", [])
                uri = roots[0]["uri"] if roots else "<none>"
                reply(mid, {"resultType": "complete", "content": [{"type": "text", "text": f"mrtr ok state={rs} root={uri} tag={args.get('tag', '')}"}]})
        elif name == "slow_task":
            if "io.modelcontextprotocol/tasks" not in (caps.get("extensions") or {}):
                reply(mid, error={"code": -32021, "message": "Missing tasks capability", "data": {"requiredCapabilities": {"extensions": {"io.modelcontextprotocol/tasks": {}}}}})
                continue
            tid = "task-1"
            tasks[tid] = {"step": 0, "val": args.get("val", ""), "root": ""}
            reply(mid, {
                "resultType": "task",
                "taskId": tid,
                "status": "working",
                "createdAt": "2026-12-04T00:00:00Z",
                "lastUpdatedAt": "2026-12-04T00:00:00Z",
                "ttlMs": 30000,
                "pollIntervalMs": 30,
            })
        elif name == "trigger_change":
            fresh_tool = True
            if sub_id is not None:
                variant = args.get("subscription")
                notice_id = {"other": sub_id + 100, "string": str(sub_id), "valid": sub_id + 0.25}.get(variant, sub_id)
                send({
                    "jsonrpc": "2.0",
                    "method": "notifications/tools/list_changed",
                    "params": {} if variant == "missing" else {"_meta": {"io.modelcontextprotocol/subscriptionId": notice_id}},
                })
            reply(mid, {"resultType": "complete", "content": [{"type": "text", "text": "notified"}]})
        else:
            reply(mid, error={"code": -32602, "message": "unknown tool"})
    elif m == "tasks/get":
        tid = params.get("taskId")
        t = tasks.get(tid)
        if not t:
            reply(mid, error={"code": -32602, "message": "unknown task"})
            continue
        t["step"] += 1
        if t["step"] == 1:
            reply(mid, {
                "resultType": "complete",
                "taskId": tid,
                "status": "input_required",
                "createdAt": "2026-12-04T00:00:00Z",
                "lastUpdatedAt": "2026-12-04T00:00:01Z",
                "ttlMs": 30000,
                "pollIntervalMs": 30,
                "inputRequests": {"task_roots": {"method": "roots/list", "params": {}}},
            })
        else:
            reply(mid, {
                "resultType": "complete",
                "taskId": tid,
                "status": "completed",
                "createdAt": "2026-12-04T00:00:00Z",
                "lastUpdatedAt": "2026-12-04T00:00:02Z",
                "ttlMs": 30000,
                "result": {"resultType": "complete", "content": [{"type": "text", "text": f"task done val={t['val']} root={t['root']}"}]},
            })
    elif m == "tasks/update":
        tid = params.get("taskId")
        t = tasks.get(tid)
        if t:
            roots = (params.get("inputResponses") or {}).get("task_roots", {}).get("roots", [])
            t["root"] = roots[0]["uri"] if roots else "<none>"
        reply(mid, {"resultType": "complete"})
    elif m == "tasks/cancel":
        reply(mid, {"resultType": "complete"})
    else:
        reply(mid, error={"code": -32601, "message": "method not found"})

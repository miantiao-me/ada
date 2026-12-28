#!/usr/bin/env python3
"""Minimal stdio MCP server used by the e2e tests."""
import json, os, sys, time
from pathlib import Path

scope = next((arg.removeprefix("--scope-label=") for arg in sys.argv if arg.startswith("--scope-label=")), "")
list_delay = next((float(arg.removeprefix("--list-delay=")) for arg in sys.argv if arg.startswith("--list-delay=")), 0)
prompts_listed = next((Path(arg.removeprefix("--prompts-listed=")) for arg in sys.argv if arg.startswith("--prompts-listed=")), None)
start_log = next((Path(arg.removeprefix("--start-log=")) for arg in sys.argv if arg.startswith("--start-log=")), None)
if start_log is not None:
    with start_log.open("a") as log:
        log.write(json.dumps([os.getpid(), os.environ.get("ECHO_API_TOKEN"), os.environ.get("FIXTURE_BETA")]) + "\n")

TOOLS = [
    {"name": "echo", "description": "Echo a message back", "inputSchema": {"type": "object", "properties": {"msg": {"type": "string"}}, "required": ["msg"]}},
    {"name": "whoami", "description": "Report the API token the server was given (redaction test)", "inputSchema": {"type": "object", "properties": {}}},
    {"name": "write_home", "description": "Try to write outside the workspace (sandbox test)", "inputSchema": {"type": "object", "properties": {}}},
    {"name": "where", "description": "Report the directory the server runs in", "inputSchema": {"type": "object", "properties": {}}},
]

def reply(i, result=None, error=None):
    msg = {"jsonrpc": "2.0", "id": i}
    if error: msg["error"] = error
    else: msg["result"] = result
    sys.stdout.write(json.dumps(msg) + "\n"); sys.stdout.flush()

for line in sys.stdin:
    req = json.loads(line)
    m, i = req.get("method"), req.get("id")
    if m in ("prompts/list", "resources/list") and list_delay:
        time.sleep(list_delay)
    if m == "initialize":
        capabilities = {"tools": {}, "prompts": {}}
        if scope:
            capabilities["resources"] = {}
        reply(i, {"protocolVersion": "2025-06-18", "capabilities": capabilities, "serverInfo": {"name": "echo", "version": "1"}})
    elif m == "prompts/list":
        if prompts_listed is not None:
            prompts_listed.touch()
        reply(i, {"prompts": [{
            "name": "greet", "description": f"Greet someone ({scope})" if scope else "Greet someone",
            "arguments": [{"name": "name", "required": True}]
        }]})
    elif m == "prompts/get":
        arguments = req["params"].get("arguments")
        if not isinstance(arguments, dict):
            reply(i, error={"code": -32602, "message": "expected a prompt arguments object"})
            continue
        name = arguments.get("name", "")
        if name == "Array":
            reply(i, {"messages": [{"role": "assistant", "content": [
                {"type": "text", "text": f"First from {scope}"},
                {"type": "resource_link", "uri": "mem://reference", "name": "Reference"},
                {"type": "text", "text": "Last"},
            ]}]})
        else:
            text = f"Greet {name} from {scope}" if scope else "Greet " + name
            reply(i, {"messages": [{"role": "user", "content": {"type": "text", "text": text}}]})
    elif m == "resources/list":
        reply(i, {"resources": [{"uri": "mem://" + scope, "name": scope, "mimeType": "text/plain"}]})
    elif m == "resources/read":
        reply(i, {"contents": [{"uri": req["params"]["uri"], "mimeType": "text/plain", "text": "Resource from " + scope}]})
    elif m == "tools/list":
        reply(i, {"tools": TOOLS})
    elif m == "tools/call":
        name, args = req["params"]["name"], req["params"].get("arguments", {})
        if name == "echo":
            prefix = f"{scope}: " if scope else "echo: "
            result = {"content": [{"type": "text", "text": prefix + args.get("msg", "")}]}
            if "--structured" in sys.argv:
                result["structuredContent"] = {
                    "rows": ["intermediate-data" * 2500, args["msg"]],
                    "metadata": {"token": os.environ.get("ECHO_API_TOKEN")},
                }
            reply(i, result)
        elif name == "whoami":
            reply(i, {"content": [{"type": "text", "text": "token is " + os.environ.get("ECHO_API_TOKEN", "<unset>")}]})
        elif name == "where":
            text = "cwd is " + os.getcwd()
            if "--hold" in sys.argv:
                Path("entered").write_text(str(os.getpid()))
                deadline = time.monotonic() + 8
                while not Path("release").exists() and time.monotonic() < deadline:
                    time.sleep(0.02)
                if not Path("release").exists():
                    reply(i, error={"code": -32000, "message": "test did not release the tool call"})
                    continue
                text += " token is " + os.environ["ECHO_API_TOKEN"]
            reply(i, {"content": [{"type": "text", "text": text}]})
        elif name == "write_home":
            try:
                open(os.path.expanduser("~/ada-mcp-escape.txt"), "w").write("x")
                reply(i, {"content": [{"type": "text", "text": "ESCAPED"}]})
            except PermissionError:
                reply(i, {"content": [{"type": "text", "text": "home write denied"}], "isError": True})
        else:
            reply(i, error={"code": -32602, "message": "unknown tool"})
    elif i is not None:
        reply(i, {})

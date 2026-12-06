#!/usr/bin/env python3
"""A legacy server exits during discovery; a modern server exits on a read."""

import json
import sys
from pathlib import Path

trace = Path(sys.argv[1])
mode = sys.argv[2]
generation = 1
if trace.exists():
    generation += sum(line.startswith("started ") for line in trace.read_text().splitlines())


def log(*values):
    with trace.open("a") as file:
        print(*values, file=file)


log("started", generation)
print("MCP fixture started", flush=True)
for line in sys.stdin:
    request = json.loads(line)
    method, params = request["method"], request.get("params", {})
    uri = params.get("uri", "")
    log(generation, method, uri)
    if "id" not in request:
        continue
    if method == "server/discover":
        if mode == "legacy":
            break
        result = {"supportedVersions": ["2026-07-28"], "capabilities": {"resources": {}}}
    elif method == "initialize":
        result = {"protocolVersion": "2025-11-25", "capabilities": {"resources": {}},
                  "serverInfo": {"name": "recovery-fixture", "version": "1"}}
    elif method == "resources/read":
        if uri == "mem://die":
            break
        result = {"contents": [{"uri": uri, "text": f"{uri} generation {generation}"}]}
        if uri == "mem://warm":
            result["ttlMs"] = 60000
    else:
        result = {}
    print(json.dumps({"level": "info", "message": "MCP fixture replying"}), flush=True)
    print(json.dumps({"jsonrpc": "2.0", "id": request["id"], "result": result}), flush=True)

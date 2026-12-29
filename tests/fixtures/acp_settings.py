"""Exercise ACP selectors and a permission change while a model request is in flight."""

import json
import os
import sys
import tempfile
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from itertools import count
from pathlib import Path
from queue import Queue
from threading import Event, Thread

from acp_queue import Client


class Responses(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        assert self.path == "/v1/responses", self.path
        messages = body["input"]
        last_user = max(i for i, item in enumerate(messages) if item.get("role") == "user")
        finished = any(item.get("type") == "function_call_output" for item in messages[last_user + 1:])
        if not finished:
            self.server.requests.put(body)
            assert self.server.release.wait(5), "ACP did not change the permission mode"
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()

        def emit(kind, **fields):
            self.wfile.write(f"event: {kind}\ndata: {json.dumps(dict(type=kind, **fields))}\n\n".encode())

        if finished:
            emit("response.output_text.delta", output_index=0, content_index=0, delta="Done.")
            emit("response.output_item.done", output_index=0, item={
                "type": "message", "id": "msg_1", "role": "assistant", "content": [{"type": "output_text", "text": "Done."}],
            })
        else:
            call = {"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "write"}
            arguments = json.dumps({"path": "settings.txt", "content": "passed\n"})
            emit("response.output_item.added", output_index=0, item=call)
            emit("response.function_call_arguments.delta", output_index=0, delta=arguments)
            emit("response.output_item.done", output_index=0, item=dict(call, arguments=arguments))
        emit("response.completed", response={"id": "resp_1", "status": "completed"})


def run(binary, version, root, server):
    order = [f"model-{i:02}" for i in range(45, -1, -1)]
    ordered = {"unsupported": {"api": "unsupported"}} | {model: {} for model in order}
    endpoint = f"http://127.0.0.1:{server.server_port}/v1"
    cfg = {"model": "google/gemini-pro-latest", "titles": False, "permission_mode": "ask",
           "plugins": {"provider.grok": {"enabled": False}}, "providers": {
        "openai": {"base_url": endpoint},
        "ordered": {"name": "Local models", "api": "openai-responses", "base_url": endpoint, "models": ordered},
    }}
    (root / ".ada").mkdir()
    (root / ".ada/config.json").write_text(json.dumps(cfg))
    (root / ".ada/commands").mkdir()
    (root / ".ada/commands/review.md").write_text(
        "---\ndescription: Review the example\nmodel: openai/gpt-6.2-sol\n---\nReview the example.\n"
    )
    (root / "secrets.json").write_text(json.dumps({"login:codex": "fixture-subscription"}))
    env = dict(os.environ, ADA_OFFLINE="1", ADA_DB=str(root / "db"), DEEPSEEK_API_KEY="fixture-deepseek",
               XDG_CONFIG_HOME=str(root / "config"), XDG_DATA_HOME=str(root / "data"),
               XDG_CACHE_HOME=str(root / "cache"), ADA_KEYCHAIN_FILE=str(root / "secrets.json"))
    for key in ("ADA_MODEL", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "OPENAI_API_KEY", "OPENAI_BASE_URL"):
        env.pop(key, None)
    client = Client(binary, root, env, version)
    ids = count()
    try:
        def options(reply):
            key = "id" if version == 1 else "configId"
            return {item[key]: item for item in reply["result"]["configOptions"]}

        def setting(key, value, params=client.params):
            request_id = next(ids)
            client.send("session/set_config_option", dict(params, configId=key, value=value), request_id)
            return client.reply(request_id)

        def reported_context(start):
            for message in client.messages[start:]:
                params = message.get("params", {})
                update = params.get("update", {})
                if params.get("sessionId") == client.params["sessionId"] and update.get("sessionUpdate") == "usage_update":
                    return update["size"]
            raise AssertionError("the turn did not report its context window")

        current = options(client.reply("new"))
        assert list(current) == ["model", "mode", "effort"], current
        group_id = "group" if version == 1 else "groupId"
        groups = {group[group_id]: group for group in current["model"]["options"]}
        assert next(iter(groups)) == "google"
        assert "anthropic" not in groups
        assert groups["ordered"]["name"] == "Local models"
        for provider in ("openai", "deepseek", "codex", "ordered"):
            assert groups[provider]["options"], groups
        assert "fixture-subscription" not in json.dumps(current)
        assert "fixture-deepseek" not in json.dumps(current)
        assert setting("model", "grok/grok-build")["error"]["code"] == -32602
        assert setting("model", "ordered/unsupported")["error"]["code"] == -32602
        custom = options(setting("model", "ordered/custom"))["model"]
        assert custom["currentValue"] == custom["options"][0]["options"][0]["value"] == "ordered/custom"
        assert [item["value"] for item in current["effort"]["options"]] == [
            "none", "minimal", "low", "medium", "high", "xhigh", "max",
        ]
        assert current["mode"]["name"] == "Permissions"
        assert setting("effort", "invalid")["error"]["code"] == -32602
        assert setting("fast", True)["error"]["code"] == -32602
        assert "fast" not in options(setting("fast", "on"))
        selected = options(setting("model", "ordered/model-15"))["model"]
        siblings = [model for model in order if model != "model-15"]
        first = selected["options"][0]
        assert first[group_id] == "ordered"
        assert [item["value"] for item in first["options"]] == [f"ordered/{m}" for m in ["model-15", *siblings]]
        assert options(setting("model", "openai/gpt-6.2-sol"))["fast"]["currentValue"] == "on"
        assert options(setting("effort", "none"))["effort"]["currentValue"] == "none"

        client.send("session/new", {"cwd": str(root)}, "second")
        second = {"sessionId": client.reply("second")["result"]["sessionId"]}
        assert options(client.reply("second"))["model"]["currentValue"] == "google/gemini-pro-latest"
        client.prompt("prompt", "Write the example file.")
        body = server.requests.get(timeout=5)
        assert (body["model"], body["service_tier"], body["reasoning"]["effort"]) == ("gpt-6.2-sol", "priority", "none")
        assert options(setting("model", "google/gemini-pro-latest"))["model"]["currentValue"] == "google/gemini-pro-latest"
        assert options(setting("mode", "yolo", second))["mode"]["currentValue"] == "yolo"
        if version == 2:
            assert client.reply("prompt")["result"]["messageId"]
        start = len(client.messages)
        server.release.set()
        terminal = client.until(lambda message: message.get("method") == "session/request_permission" or (
            message.get("id") == "prompt" if version == 1 else
            message.get("params", {}).get("update", {}).get("state") == "idle"
        ), start)
        assert terminal.get("method") == "session/request_permission", terminal
        assert terminal["params"]["sessionId"] == client.params["sessionId"]
        client.write({"jsonrpc":"2.0","id":terminal["id"],"result":{"outcome":{"outcome":"selected","optionId":"session"}}})
        terminal = client.reply("prompt") if version == 1 else client.until(
            lambda m: m.get("params", {}).get("update", {}).get("state") == "idle", start)
        if version == 1:
            assert terminal.get("result") == {"stopReason": "end_turn"}, terminal
        assert reported_context(start) == 1048576
        assert (root / "settings.txt").is_file(), client.messages[start:]
        assert (root / "settings.txt").read_text() == "passed\n"
        start = len(client.messages)
        client.prompt("review", "/review")
        assert server.requests.get(timeout=5)["model"] == "gpt-6.2-sol"
        review = client.reply("review")
        if version == 1:
            assert review["result"] == {"stopReason": "end_turn"}, review
        else:
            assert review["result"]["messageId"], review
            client.until(lambda message: message.get("params", {}).get("update", {}).get("state") == "idle", start)
        assert reported_context(start) == 1048576
        assert options(setting("mode", "read-only", second))["mode"]["currentValue"] == "read-only"
        print(f"ACP v{version} settings passed")
    finally:
        server.release.set()
        client.close()


if __name__ == "__main__":
    for protocol in (1, 2):
        with tempfile.TemporaryDirectory(prefix="ada-acp-settings-") as temp, ThreadingHTTPServer(("127.0.0.1", 0), Responses) as server:
            server.requests = Queue()
            server.release = Event()
            worker = Thread(target=server.serve_forever)
            worker.start()
            try:
                run(str(Path(sys.argv[1]).resolve()), protocol, Path(temp).resolve(), server)
            finally:
                server.shutdown()
                worker.join()

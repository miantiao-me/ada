"""Async client for a local Ada executable over ACP v2."""

import asyncio
import inspect
import json
import os
from contextlib import asynccontextmanager, suppress
from copy import deepcopy
from pathlib import Path


class AdaError(Exception):
    pass


async def _invoke(callback, *args):
    result = callback(*args)
    return await result if inspect.isawaitable(result) else result


async def _cleanup(action, error):
    try:
        await action
    except Exception:
        # An explicit close should still report its own failure.
        if error is None or isinstance(error, GeneratorExit):
            raise


@asynccontextmanager
async def _close_on_error(resource):
    try:
        yield
    except BaseException as error:
        await _cleanup(resource.close(), error)
        raise


class _PromptStream(asyncio.Queue):
    def __init__(self):
        super().__init__()
        self.ack = asyncio.get_running_loop().create_future()


class Ada:
    def __init__(self, *, binary="ada", cwd=".", env=None, mode=None, model=None,
                 save=True, on_permission=None, on_question=None, tools=None, workspaces=()):
        self.cwd = Path(cwd).resolve()
        self.model, self.mode = model, mode
        self.tools = dict(tools or {})
        self.on_question = on_question
        self.on_permission = on_permission
        self._env = {**os.environ, **(env or {}), "ADA_NO_UPDATE": "1"}
        self._args = [binary]
        if not save:
            self._args.append("--no-save")
        for path in workspaces:
            self._args.extend(["--workspace", str((self.cwd / path).resolve())])
        self._args.append("acp")
        self._pending, self._streams, self._sessions = {}, {}, {}
        self._listeners, self._workers = set(), set()
        self._handlers = {}
        self._seq = 0
        self._proc = None

    async def __aenter__(self):
        if self._proc is not None:
            raise AdaError("Client already open")
        self._proc = await asyncio.create_subprocess_exec(
            *self._args, cwd=self.cwd, env=self._env, stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE, limit=64 << 20)
        self._reader = asyncio.create_task(self._read())
        async with _close_on_error(self):
            defs = [{"name": name, "description": tool["description"],
                     "inputSchema": tool.get("input_schema", {"type": "object"})}
                    for name, tool in self.tools.items()]
            await self._call("initialize", protocolVersion=2, capabilities={},
                             _meta={"taskEvents": True, "questions": bool(self.on_question), "tools": defs})
        return self

    async def __aexit__(self, *exc_info):
        await _cleanup(self.close(), exc_info[1] if len(exc_info) > 1 else None)

    def subscribe(self, callback):
        self._listeners.add(callback)
        return lambda: self._listeners.discard(callback)

    def _spawn(self, coroutine, request_id=None):
        job = asyncio.create_task(coroutine)
        self._workers.add(job)
        job.add_done_callback(self._workers.discard)
        if request_id is not None:
            self._handlers[request_id] = job

            def forget(done):
                if self._handlers.get(request_id) is done:
                    del self._handlers[request_id]

            job.add_done_callback(forget)

    def _send(self, **msg):
        if not self._proc or self._reader.done():
            raise AdaError("Client closed")
        frame = json.dumps({"jsonrpc": "2.0", **msg}, allow_nan=False, ensure_ascii=False)
        try:
            data = frame.encode()
        except UnicodeEncodeError:
            # Explicit UTF-16 pairs are valid in JSON. Strict decoding rejects lone surrogates.
            data = frame.encode("utf-16-le", "surrogatepass").decode("utf-16-le").encode()
        self._proc.stdin.write(data + b"\n")

    async def _call(self, method, *, _reply=None, **params):
        self._seq += 1
        key = self._seq
        reply = self._pending[key] = _reply or asyncio.get_running_loop().create_future()
        try:
            self._send(id=key, method=method, params=params)
            return await reply
        finally:
            self._pending.pop(key, None)

    async def _host_result(self, method, params):
        # A host callback may raise any exception. Never send its details or grant permission on failure.
        with suppress(Exception, asyncio.CancelledError):
            if method == "_ada/question":
                return await _invoke(self.on_question, params) or {"cancelled": True}
            if method == "_ada/tool":
                tool = self.tools[params["name"]]
                args = [params["input"], params["sessionId"]]
                if tool.get("execution_id"):
                    args.append(params["executionId"])
                value = await _invoke(tool["execute"], *args)
                return {"content": value if isinstance(value, str) else json.dumps(value, allow_nan=False)}
            if self.on_permission and await _invoke(self.on_permission, params) is True:
                return {"outcome": {"outcome": "selected", "optionId": "allow"}}

        if method == "_ada/question":
            return {"cancelled": True}
        if method == "_ada/tool":
            return {"content": "Host tool failed", "isError": True}
        return {"outcome": {"outcome": "selected", "optionId": "reject"}}

    async def _answer(self, msg):
        # Even an eager task must wait for _spawn to register the request.
        if msg["id"] not in self._handlers:
            await asyncio.sleep(0)
        result = await self._host_result(msg["method"], msg["params"])
        # A cancelled callback future needs a reply unless Ada cancelled the request.
        if not self._reader.done() and self._handlers.get(msg["id"]) is asyncio.current_task():
            try:
                self._send(id=msg["id"], result=result)
            except (TypeError, ValueError, RecursionError):
                # A callback returned data that cannot be sent as UTF-8 JSON.
                fallback = {"cancelled": True} if msg["method"] == "_ada/question" else {
                    "content": "Host tool failed", "isError": True}
                self._send(id=msg["id"], result=fallback)

    async def _read(self):
        failure = AdaError("Ada exited")
        try:
            async for line in self._proc.stdout:
                frame = json.loads(line)
                method = frame.get("method")
                if not method:
                    if frame.get("id") is None:
                        failure = AdaError(frame["error"]["message"] if "error" in frame else "Invalid ACP frame")
                        break
                    reply = self._pending.get(frame["id"])
                    if reply and not reply.done():
                        if "error" in frame:
                            reply.set_exception(AdaError(frame["error"]["message"]))
                        else:
                            reply.set_result(frame.get("result"))
                elif method in ("_ada/question", "_ada/tool", "session/request_permission"):
                    self._spawn(self._answer(frame), frame["id"])
                elif method == "$/cancel_request":
                    handler = self._handlers.pop(frame["params"]["requestId"], None)
                    if handler:
                        handler.cancel()
                elif method in ("session/update", "_ada/task"):
                    params = frame["params"]
                    if self._listeners:
                        event = {"type": "task" if method == "_ada/task" else "update", **params}
                        for listener in tuple(self._listeners):
                            self._spawn(_invoke(listener, deepcopy(event)))
                    queue = self._streams.get(params["sessionId"])
                    # A previous turn may still be finishing when a resumed prompt is queued.
                    if queue and queue.ack.done() and method == "session/update":
                        queue.put_nowait(params["update"])
        except (OSError, ValueError, TypeError, KeyError, AttributeError, RecursionError) as error:
            failure = error
        finally:
            for job in self._handlers.values():
                job.cancel()
            for reply in self._pending.values():
                if not reply.done():
                    reply.set_exception(failure)
            for queue in self._streams.values():
                queue.put_nowait(failure)

    async def _open(self, session_id, model, cwd="."):
        if session_id is not None:
            if not session_id or session_id in self._sessions:
                raise AdaError("Invalid or already open session")
            self._sessions[session_id] = None
            try:
                info = await self._call("session/resume", sessionId=session_id)
            except BaseException:
                del self._sessions[session_id]
                raise
        else:
            info = await self._call("session/new", cwd=str((self.cwd / cwd).resolve()))
            session_id = info["sessionId"]
        session = Session(self, session_id, info.get("_meta", {}).get("interrupted", False))
        self._sessions[session_id] = session
        async with _close_on_error(session):
            for key, value in (("mode", self.mode), ("model", model or self.model)):
                if value:
                    await self._call("session/set_config_option", sessionId=session_id,
                                     configId=key, value=value)
        return session

    async def create_session(self, *, cwd=".", model=None):
        return await self._open(None, model, cwd)

    async def resume_session(self, session_id, *, model=None):
        return await self._open(session_id, model)

    async def list_sessions(self, cwd="."):
        return (await self._call("session/list", cwd=str((self.cwd / cwd).resolve())))["sessions"]

    async def run(self, prompt, *, task=None, **options):
        session = await self.create_session(**options)
        result = {"sessionId": session.id, "text": ""}
        async with _close_on_error(session):
            async for event in session.prompt(prompt, task=task):
                if event["type"] == "text":
                    result["text"] += event["text"]
                elif event["type"] == "usage":
                    result["usage"] = event
                elif event["type"] == "done":
                    result["stopReason"] = event["stopReason"]
        await session.close()
        return result

    async def close(self):
        if not self._proc:
            return
        self._proc.stdin.close()
        try:
            await asyncio.wait_for(self._proc.wait(), 2)
        except asyncio.TimeoutError:
            self._proc.kill()
            await self._proc.wait()
        await self._reader
        for worker in self._workers:
            worker.cancel()
        await asyncio.gather(*self._workers, return_exceptions=True)
        self._sessions.clear()


class Session:
    def __init__(self, client, session_id, interrupted):
        self._client, self.id, self.interrupted = client, session_id, interrupted

    def _check(self):
        if self._client._sessions.get(self.id) is not self:
            raise AdaError("Session closed")

    async def prompt(self, text, *, task=None, _recover=False):
        self._check()
        client = self._client
        if self.id in client._streams:
            raise AdaError("Prompt already running")
        queue = client._streams[self.id] = _PromptStream()
        running = True
        try:
            try:
                await client._call("session/prompt", _reply=queue.ack, sessionId=self.id,
                                   prompt=[{"type": "text", "text": text}],
                                   _meta={"task": task or {}, "recover": _recover})
            except Exception:
                running = False
                raise
            while True:
                u = await queue.get()
                if isinstance(u, Exception):
                    running = False
                    raise u
                kind = u["sessionUpdate"]
                if kind == "agent_message_chunk":
                    yield {"type": "text", "text": u["content"]["text"]}
                elif kind in ("tool_call", "tool_call_update"):
                    yield {"type": "tool", "tool": u}
                elif kind == "usage_update":
                    yield {"type": "usage", **u}
                elif kind == "state_update" and u["state"] == "idle" and u.get("stopReason"):
                    if u["stopReason"] == "end_turn" and u.get("background"):
                        continue
                    running = False
                    if u.get("error"):
                        raise AdaError(u["error"]["message"])
                    break
        except BaseException as error:
            if running and client._sessions.get(self.id) is self and not client._reader.done():
                await _cleanup(client._call("_ada/cancel_tree", sessionId=self.id), error)
            raise
        finally:
            if client._streams.get(self.id) is queue:
                del client._streams[self.id]
        yield {"type": "done", "stopReason": u["stopReason"]}

    def recover(self, *, task=None):
        return self.prompt("", task=task, _recover=True)

    async def _control(self, method, **params):
        self._check()
        return await self._client._call("_ada/" + method, sessionId=self.id, **params)

    async def steer(self, text):
        return (await self._control("steer", text=text))["messageId"]

    async def interrupt(self, text):
        return (await self._control("interrupt", text=text))["messageId"]

    async def follow_up(self, text):
        return (await self._control("follow_up", text=text))["messageId"]

    async def withdraw(self, message_id):
        await self._control("withdraw", messageId=message_id)

    async def input_status(self, message_id):
        return (await self._control("input_status", messageId=message_id))["state"]

    async def fork(self, event_id=None, *, summary=False):
        result = await self._control("fork", eventId=event_id, summary=summary)
        return await self._client.resume_session(result["sessionId"])

    async def clone(self):
        result = await self._control("clone")
        return await self._client.resume_session(result["sessionId"])

    async def export(self, format="markdown"):
        return (await self._control("export", format=format))["text"]

    async def cancel(self):
        self._check()
        queue = self._client._streams.get(self.id)
        if queue:
            await self._client._call("_ada/cancel_tree", sessionId=self.id)
            queue.put_nowait({"sessionUpdate": "state_update", "state": "idle", "stopReason": "cancelled"})

    async def close(self):
        if self._client._sessions.get(self.id) is not self:
            return
        del self._client._sessions[self.id]
        queue = self._client._streams.pop(self.id, None)
        if queue:
            queue.put_nowait(AdaError("Session closed"))
        if not self._client._reader.done():
            await self._client._call("session/close", sessionId=self.id)

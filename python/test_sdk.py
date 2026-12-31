import asyncio
import json
import os
import tempfile
import unittest
from pathlib import Path

from ada import Ada, AdaError


def fixture_client(cwd, script, **options):
    env = {
        "HOME": cwd, "USERPROFILE": cwd, "XDG_CONFIG_HOME": cwd, "XDG_DATA_HOME": cwd,
        "XDG_CACHE_HOME": cwd, "ADA_DB": str(Path(cwd, "test.db")), "ADA_OFFLINE": "1",
        "ADA_MOCK_SCRIPT": str(script), "ADA_KEYCHAIN_FILE": str(Path(cwd, "keys")),
    }
    return Ada(cwd=cwd, env=env, binary=os.environ["ADA_SDK_TEST_BINARY"], **options)


class SDKTest(unittest.IsolatedAsyncioTestCase):
    async def test_inherit_read_only(self):
        with tempfile.TemporaryDirectory() as cwd:
            config = Path(cwd, "ada")
            config.mkdir()
            (config / "config.json").write_text('{"permission_mode":"read-only"}')
            script = Path(cwd, "mock.jsonl")
            script.write_text('{"text":"ok"}')
            async with fixture_client(cwd, script) as client:
                self.assertEqual((await client.run("hello"))["text"], "ok")

    async def test_resume_while_previous_turn_is_closing(self):
        with tempfile.TemporaryDirectory() as cwd:
            script = Path(cwd, "mock.jsonl")
            script.write_text('{"text":"one","delay_ms":1000}\n{"text":"two"}\n{"text":"three"}')
            async with fixture_client(cwd, script) as client:
                first = await client.create_session()
                stream = first.prompt("first")
                self.assertEqual((await anext(stream))["text"], "one")
                await first.close()
                with self.assertRaisesRegex(AdaError, "Session closed"):
                    await anext(stream)
                session = await client.resume_session(first.id)
                for text in ("two", "three"):
                    events = [e async for e in session.prompt(text)]
                    self.assertEqual([e["text"] for e in events if e["type"] == "text"], [text])
                    self.assertEqual(events[-1]["stopReason"], "end_turn")

    async def test_done_releases_session_before_next_iteration(self):
        with tempfile.TemporaryDirectory() as cwd:
            script = Path(cwd, "mock.jsonl")
            script.write_text('{"text":"one"}\n{"text":"two"}')
            async with fixture_client(cwd, script) as client:
                session = await client.create_session()
                first = session.prompt("first")
                async for event in first:
                    if event["type"] == "done":
                        break
                second = [e async for e in session.prompt("second")]
                self.assertEqual(second[0]["text"], "two")
                await first.aclose()

    async def test_invalid_unicode_does_not_block_session(self):
        with tempfile.TemporaryDirectory() as cwd:
            script = Path(cwd, "mock.jsonl")
            script.write_text('{"text":"ok"}')
            async with fixture_client(cwd, script) as client:
                session = await client.create_session()
                with self.assertRaises(UnicodeError):
                    await asyncio.wait_for(anext(session.prompt("abc\ud83d")), 2)
                events = [e async for e in session.prompt("abc😀\ud83d\ude00")]
                self.assertEqual(events[0]["text"], "ok")
                self.assertIn("abc😀😀", await session.export())

    @unittest.skipIf(os.name == "nt", "uses a POSIX shell child")
    async def test_run_preserves_protocol_error_during_cleanup(self):
        with tempfile.TemporaryDirectory() as cwd:
            binary = Path(cwd, "fail-prompt")
            binary.write_text('''#!/bin/sh
read request
echo '{"id":1,"result":{}}'
read request
echo '{"id":2,"result":{"sessionId":"one"}}'
read request
echo '{"id":3,"result":{"messageId":"m"}}'
echo '{"id":null,"error":{"message":"parse error"}}'
cat >/dev/null
''')
            binary.chmod(0o700)
            async with Ada(binary=str(binary), cwd=cwd) as client:
                with self.assertRaisesRegex(AdaError, "parse error"):
                    await asyncio.wait_for(client.run("one"), 3)

    @unittest.skipIf(os.name == "nt", "uses a POSIX shell child")
    async def test_result_without_id_releases_pending_request(self):
        with tempfile.TemporaryDirectory() as cwd:
            binary = Path(cwd, "no-id")
            binary.write_text('''#!/bin/sh
read request
echo '{"method":"unknown/notification"}'
echo '{"id":1,"result":{}}'
read request
echo "$REPLY"
cat >/dev/null
''')
            binary.chmod(0o700)
            for reply in ({"result": {}}, {"id": None, "result": {}}):
                with self.subTest(reply=reply):
                    async with Ada(binary=str(binary), cwd=cwd, env={"REPLY": json.dumps(reply)}) as client:
                        with self.assertRaisesRegex(AdaError, "Invalid ACP frame"):
                            await asyncio.wait_for(client.list_sessions(), 1)

    async def test_cleanup_preserves_errors_and_cancellation(self):
        with tempfile.TemporaryDirectory() as cwd:
            script = Path(cwd, "mock.jsonl")
            script.write_text('{"text":"ok"}\n{"text":"later","delay_ms":1000}')
            async with fixture_client(cwd, script) as client:
                call = client._call
                started = asyncio.Event()
                cleanup = []

                async def fail_cleanup(method, **params):
                    if method == "session/prompt":
                        started.set()
                    result = await call(method, **params)
                    if method in ("session/close", "_ada/cancel_tree"):
                        cleanup.append(method)
                        raise AdaError(f"{method} failed")
                    return result

                client._call = fail_cleanup
                with self.subTest("configuration"), self.assertRaises(UnicodeError):
                    await client.create_session(model="\ud83d")
                with self.subTest("prompt"), self.assertRaises(UnicodeError):
                    await client.run("\ud83d")
                with self.subTest("successful run"), self.assertRaisesRegex(AdaError, "session/close failed"):
                    await client.run("ok")
                started.clear()
                turn = asyncio.create_task(client.run("start"))
                await asyncio.wait_for(started.wait(), 3)
                turn.cancel()
                with self.assertRaises(asyncio.CancelledError):
                    await turn
                self.assertEqual(cleanup, ["session/close"] * 3 + ["_ada/cancel_tree", "session/close"])

    async def test_subscribers_and_prompt_own_their_updates(self):
        with tempfile.TemporaryDirectory() as cwd:
            script = Path(cwd, "mock.jsonl")
            script.write_text('{"tool":"lookup","input":{"items":[1]}}\n{"text":"ok"}')
            tools = {"lookup": {"description": "Look up", "execute": lambda *_: "ok"}}
            async with fixture_client(cwd, script, tools=tools) as client:
                events = []
                for _ in range(2):
                    client.subscribe(lambda event: events.append(event))
                session = await client.create_session()
                tool, = [e["tool"] async for e in session.prompt("lookup") if e.get("tool", {}).get("rawInput")]
                first, second = [e for e in events if e.get("update", {}).get("rawInput")]
                first["sessionId"] = "changed"
                first["update"]["rawInput"]["items"][0] = 2
                self.assertEqual(second["sessionId"], session.id)
                self.assertEqual(second["update"]["rawInput"]["items"], [1])
                self.assertEqual(tool["rawInput"]["items"], [1])

    async def test_cancelled_question_future_does_not_stall_prompt(self):
        with tempfile.TemporaryDirectory() as cwd:
            script = Path(cwd, "mock.jsonl")
            script.write_text('{"tool":"ask_user","input":{"question":"Choose"}}\n'
                              '{"text":"worked"}\n{"text":"next"}')
            answer = asyncio.get_running_loop().create_future()
            answer.cancel()
            async with fixture_client(cwd, script, on_question=lambda _: answer) as client:
                session = await client.create_session()

                async def consume(text):
                    return [e async for e in session.prompt(text)]

                first = await asyncio.wait_for(consume("choose"), 3)
                self.assertEqual(first[-1]["stopReason"], "end_turn")
                self.assertEqual((await consume("again"))[0]["text"], "next")

    async def test_round_trip(self):
        with tempfile.TemporaryDirectory() as cwd:
            script = Path(cwd, "mock.jsonl")
            script.write_text('\n'.join(map(json.dumps, [
                {"tool": "lookup", "input": {"key": "b"}},
                {"text": '{"value":3}'},
                {"tool": "lookup", "input": {"key":"c"}},
                {"text": "revised"},
                {"text": "invalid"},
            ])))
            calls, events = [], []
            tools = {"lookup": {"description": "Read data", "execute": lambda args, sid: calls.append(args) or 3}}
            approval = asyncio.Event()
            approval.set()
            async with fixture_client(cwd, script, tools=tools, on_permission=lambda req: approval.wait()) as client:
                off = client.subscribe(events.append)
                result = await client.run("read", task={"schema": {"type": "object"}})
                self.assertEqual(json.loads(result["text"]), {"value": 3})
                self.assertEqual(calls, [{"key": "b"}])
                self.assertEqual((await client.list_sessions())[0]["sessionId"], result["sessionId"])
                off()
                self.assertIn("waiting_permission", [e.get("state") for e in events])
                session = await client.resume_session(result["sessionId"])
                approval.clear()
                pending = asyncio.Event()

                def waiting(event):
                    if event["type"] == "task" and event["state"] == "waiting_permission" and event["sessionId"] == session.id:
                        pending.set()

                off = client.subscribe(waiting)

                async def steer():
                    try:
                        await asyncio.wait_for(pending.wait(), 5)
                        await session.steer("revise")
                    finally:
                        approval.set()
                steering = asyncio.create_task(steer())
                stream = [e async for e in session.prompt("compose")]
                await steering
                off()
                self.assertEqual(stream[-1]["stopReason"], "end_turn")
                self.assertIn("revised", await session.export("html"))
                self.assertIn("## steer\n\nrevise", await session.export("markdown"))
                with self.assertRaises(AdaError):
                    async for _ in session.prompt("bad schema", task={"schema":{"type":"object"}}):
                        pass
                await session.close()

    async def test_callback_failures_are_private_and_deny_permission(self):
        with tempfile.TemporaryDirectory() as cwd:
            script = Path(cwd, "mock.jsonl")
            script.write_text("\n".join(map(json.dumps, [
                {"tool": "write", "input": {"path": "denied.txt", "content": "x"}},
                {"tool": "lookup", "input": {}},
                {"tool": "ask_user", "input": {"question": "Choose"}},
                {"text": "done"},
            ])))
            calls = []

            def fail(name):
                calls.append(name)
                raise RuntimeError("private callback details")

            def approve(_):
                return fail("permission") if not calls else True

            tools = {"lookup": {"description": "Read data", "execute": lambda *_: fail("tool")}}
            async with fixture_client(cwd, script, tools=tools, mode="ask", on_permission=approve,
                                      on_question=lambda _: fail("question")) as client:
                events = []
                client.subscribe(events.append)
                result = await asyncio.wait_for(client.run("start"), 5)
                self.assertEqual(result["text"], "done")
                self.assertEqual(calls, ["permission", "tool", "question"])
                self.assertFalse(Path(cwd, "denied.txt").exists())
                updates = json.dumps(events)
                self.assertIn("Host tool failed", updates)
                self.assertNotIn("private callback details", updates)

    async def test_cancellation(self):
        with tempfile.TemporaryDirectory() as cwd:
            script = Path(cwd, "mock.jsonl")
            script.write_text('\n'.join(map(json.dumps, [
                {"tool": "wait", "input": {}},
                {"tool": "wait", "input": {}},
                {"text": "ready"},
            ])))
            started, stopped = asyncio.Event(), asyncio.Event()

            async def wait(args, sid):
                started.set()
                try:
                    await asyncio.sleep(5)
                except asyncio.CancelledError:
                    stopped.set()
                    raise

            tools = {"wait": {"description": "Wait", "execute": wait}}
            async with fixture_client(cwd, script, tools=tools, on_permission=lambda _: True) as client:
                session = await client.create_session()

                async def consume(**kw):
                    return [e async for e in session.prompt("start", **kw)]

                turn = asyncio.create_task(consume())
                await asyncio.wait_for(started.wait(), 3)
                await session.cancel()
                self.assertEqual((await turn)[-1]["stopReason"], "cancelled")
                await asyncio.wait_for(stopped.wait(), 1)
                stopped.clear()
                with self.assertRaisesRegex(AdaError, "timeout"):
                    await consume(task={"timeout_ms": 300})
                await asyncio.wait_for(stopped.wait(), 1)
                self.assertEqual((await consume())[0]["text"], "ready")

    async def test_cancel_before_prompt_acknowledgement(self):
        with tempfile.TemporaryDirectory() as cwd:
            script = Path(cwd, "mock.jsonl")
            script.write_text(json.dumps({"delay_ms": 200, "tool": "write",
                                         "input": {"path": "unexpected", "content": "bad"}}))
            async with fixture_client(cwd, script, mode="auto") as client:
                session = await client.create_session()
                states = []
                client.subscribe(lambda e: states.append(e["state"]) if e["type"] == "task" else None)
                turn = asyncio.create_task(anext(session.prompt("start")))
                await asyncio.sleep(0)
                turn.cancel()
                with self.assertRaises(asyncio.CancelledError):
                    await turn
                await asyncio.sleep(0)
                self.assertIn("cancelled", states)
                self.assertFalse(Path(cwd, "unexpected").exists())

    @unittest.skipUnless(hasattr(asyncio, "eager_task_factory"), "requires Python 3.12+")
    async def test_eager_question_callback(self):
        loop = asyncio.get_running_loop()
        factory = loop.get_task_factory()
        try:
            loop.set_task_factory(asyncio.eager_task_factory)
            await asyncio.wait_for(self._question_and_clone(), 3)
        finally:
            loop.set_task_factory(factory)

    async def test_question_and_clone(self):
        await self._question_and_clone()

    async def _question_and_clone(self):
        with tempfile.TemporaryDirectory() as cwd:
            script = Path(cwd, "questions")
            script.write_text('{"tool":"ask_user","input":{"question":"Choose"}}\n{"text":"answered"}\n')
            requests = []
            async with fixture_client(cwd, script, on_question=lambda p: requests.append(p) or {"answers":["yes"]}) as client:
                result = await client.run("choose")
                self.assertEqual(requests[0]["sessionId"], result["sessionId"])
                session = await client.resume_session(result["sessionId"])
                clone = await session.clone()
                self.assertNotEqual(session.id, clone.id)
                self.assertIn("answered", await clone.export())

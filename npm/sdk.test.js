import assert from "node:assert/strict"
import { existsSync, mkdtempSync, writeFileSync, rmSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import test from "node:test"
import { setTimeout as delay } from "node:timers/promises"
import { createAda } from "ada/sdk"

function fixture(t, steps, options = {}) {
  const cwd = mkdtempSync(join(tmpdir(), "ada-sdk-"))
  const script = join(cwd, "model.jsonl")
  writeFileSync(script, steps.map(step => JSON.stringify(step)).join("\n") + "\n")
  const clean = Object.fromEntries(Object.keys(process.env).filter(key => /^ADA_/i.test(key)).map(key => [key, undefined]))
  const env = { ...clean, ADA_DB: join(cwd, "ada.db"), HOME: cwd, USERPROFILE: cwd, XDG_CONFIG_HOME: cwd, XDG_CACHE_HOME: cwd, XDG_DATA_HOME: cwd,
    ADA_OFFLINE: "1", ADA_MOCK_SCRIPT: script, ADA_KEYCHAIN_FILE: join(cwd, "keys.json") }
  const ada = createAda({ cwd, env, binary: process.env.ADA_SDK_TEST_BINARY, ...options })
  t.after(async () => {
    await ada.close()
    rmSync(cwd, { recursive: true, force: true })
  })
  return ada
}

test("run and resume stream until idle", { timeout: 10000 }, async t => {
  const ada = fixture(t, [{ text: "first" }, { tool: "read", input: { path: "model.jsonl" } }, { text: "second" }])
  const result = await ada.run("hello")
  assert.equal(result.text, "first")
  assert.equal(result.stopReason, "end_turn")
  assert.ok(result.usage)
  assert.equal((await ada.listSessions())[0].sessionId, result.sessionId)
  const session = await ada.resumeSession(result.sessionId)
  const updates = await Array.fromAsync(session.prompt("continue"))
  assert.equal(updates.filter(event => event.type === "text").map(event => event.text).join(""), "second")
  assert.ok(updates.some(event => event.type === "tool"))
  assert.equal(updates.at(-1).type, "done")
  await session.close()
})

test("permission requests default to rejection", { timeout: 10000 }, async t => {
  const ada = fixture(t, [{ tool: "write", input: { path: "denied.txt", content: "x" } }, { text: "done" }])
  await ada.run("write")
  const [{ cwd }] = await ada.listSessions()
  assert.equal(existsSync(join(cwd, "denied.txt")), false)
})

test("wait for background reports before closing a one-shot run", { timeout: 10000 }, async t => {
  const ada = fixture(t, [
    { tool: "agent", input: { description: "count in background", task: "count", background: true } },
    { text: "started" },
    { agent: "general", text: "42", delay_ms: 150 },
    { text: "finished" },
  ], { mode: "auto" })
  const result = await ada.run("count")
  assert.match(result.text, /finished$/)
})

test("cancel while waiting for permission", { timeout: 10000 }, async t => {
  const controller = new AbortController()
  const ada = fixture(t, [{ tool: "write", input: { path: "pending.txt", content: "x" } }], {
    onPermission: () => { controller.abort(); return false },
  })
  await assert.rejects(ada.run("write", { signal: controller.signal }), { name: "AbortError" })
})

test("cancelling after the parent is idle stops background follow-up work", { timeout: 10000 }, async t => {
  const ada = fixture(t, [
    { tool: "agent", input: { description: "count in background", task: "count", background: true } },
    { text: "started" },
    { agent: "general", text: "42", delay_ms: 1000 },
    { tool: "write", input: { path: "after.txt", content: "too late" } },
    { text: "finished" },
  ], { mode: "auto" })
  const session = await ada.createSession()
  const [{ cwd }] = await ada.listSessions()
  const controller = new AbortController()
  await assert.rejects(async () => {
    for await (const event of session.prompt("count", { signal: controller.signal })) {
      if (event.type === "usage") {
        await delay(50)
        controller.abort()
      }
    }
  }, { name: "AbortError" })
  assert.equal(existsSync(join(cwd, "after.txt")), false)
  const updates = await Array.fromAsync(session.prompt("continue"))
  assert.equal(updates.at(-1).stopReason, "end_turn")
})

test("a completed stream's signal cannot cancel its successor", { timeout: 10000 }, async t => {
  const controller = new AbortController()
  const ada = fixture(t, [
    { text: "first" },
    { tool: "write", input: { path: "allowed.txt", content: "ok" } },
    { text: "second" },
  ], { onPermission: async () => { controller.abort(); await delay(50); return true } })
  const session = await ada.createSession()
  const first = session.prompt("first", { signal: controller.signal })
  let event
  do { event = await first.next() } while (!event.done && event.value.type !== "done")
  assert.equal(event.done, false)
  const updates = await Array.fromAsync(session.prompt("second"))
  assert.equal(updates.at(-1).stopReason, "end_turn")
  await first.return()
})

test("only one concurrent resume owns a session and a failed resume can be retried", { timeout: 10000 }, async t => {
  const ada = fixture(t, [{ text: "ok" }])
  const session = await ada.createSession()
  await session.close()
  const attempts = await Promise.allSettled([ada.resumeSession(session.id), ada.resumeSession(session.id)])
  assert.deepEqual(attempts.map(a => a.status), ["fulfilled", "rejected"])
  assert.match(attempts[1].reason.message, /already open/)
  const updates = await Array.fromAsync(attempts[0].value.prompt("hello"))
  assert.equal(updates.at(-1).stopReason, "end_turn")
  for (let i = 0; i < 2; i++) await assert.rejects(ada.resumeSession("missing"), { code: -32002 })
})

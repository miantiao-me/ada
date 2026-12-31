import assert from "node:assert/strict"
import { existsSync, mkdirSync, mkdtempSync, writeFileSync, rmSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import test from "node:test"
import { setTimeout as delay } from "node:timers/promises"
import { createAda } from "ada/sdk"

function fixture(t, steps, options = {}, config = {}) {
  const cwd = mkdtempSync(join(tmpdir(), "ada-sdk-"))
  mkdirSync(join(cwd, "ada"))
  writeFileSync(join(cwd, "ada", "config.json"), JSON.stringify(config))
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

test("the host can start a read-only session without a mode override", async t => {
  const ada = fixture(t, [{ text: "ok" }], {}, { permission_mode: "read-only" })
  assert.equal((await ada.run("hello")).text, "ok")
})

test("new and resumed sessions enforce the selected directory's permissions", { timeout: 10000 }, async t => {
  const cwd = mkdtempSync(join(tmpdir(), "ada-project-"))
  t.after(() => rmSync(cwd, { recursive: true, force: true }))
  mkdirSync(join(cwd, ".ada"))
  const config = join(cwd, ".ada", "config.json")
  const write = { tool: "write", input: { path: "denied.txt", content: "x" } }
  const ada = fixture(t, [write, { text: "first" }, write, { text: "second" }], {}, { titles: false })
  writeFileSync(config, JSON.stringify({ permissions: { deny: ["write(denied.txt)"] } }))
  const result = await ada.run("write", { cwd })
  assert.equal(result.text, "first")
  assert.equal(existsSync(join(cwd, "denied.txt")), false)
  writeFileSync(config, JSON.stringify({ permission_mode: "read-only" }))
  const session = await ada.resumeSession(result.sessionId)
  const updates = await Array.fromAsync(session.prompt("write again"))
  assert.ok(updates.some(event => event.type === "text" && event.text === "second"))
  assert.equal(existsSync(join(cwd, "denied.txt")), false)
  await session.close()
})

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

test("a resumed prompt ignores the closing turn's final updates", { timeout: 10000 }, async t => {
  const ada = fixture(t, [{ text: "one", delay_ms: 1000 }, { text: "two" }, { text: "three" }])
  const first = await ada.createSession()
  const stream = first.prompt("first")
  assert.equal((await stream.next()).value.text, "one")
  await first.close()
  await assert.rejects(stream.next(), /Session closed/)
  const session = await ada.resumeSession(first.id)
  for (const text of ["two", "three"]) {
    const events = await Array.fromAsync(session.prompt(text))
    assert.equal(events.filter(event => event.type === "text").map(event => event.text).join(""), text)
    assert.equal(events.at(-1).stopReason, "end_turn")
  }
  await session.close()
})

test("an output EOF ends pending calls while the child waits for input", { timeout: 5000, skip: process.platform === "win32" }, async t => {
  const cwd = mkdtempSync(join(tmpdir(), "ada-eof-"))
  t.after(() => rmSync(cwd, { recursive: true, force: true }))
  const binary = join(cwd, "close-output")
  writeFileSync(binary, "#!/bin/sh\nexec 1>&-\ncat >/dev/null\n", { mode: 0o700 })
  const ada = createAda({ binary, cwd })
  t.after(() => ada.close())
  await assert.rejects(ada.createSession(), /closed its output stream/)
})

test("invalid child output rejects pending requests without dispatching later frames", { timeout: 5000, skip: process.platform === "win32" }, async t => {
  const cwd = mkdtempSync(join(tmpdir(), "ada-invalid-"))
  t.after(() => rmSync(cwd, { recursive: true, force: true }))
  const binary = join(cwd, "invalid-output")
  writeFileSync(binary, `#!/bin/sh
read request
printf '%s\\n' 'null' '{"id":"q","method":"_ada/question","params":{}}'
cat >/dev/null
`, { mode: 0o700 })
  let called = false
  const ada = createAda({ binary, cwd, onQuestion() { called = true } })
  t.after(() => ada.close())
  await assert.rejects(ada.createSession(), /Invalid ACP frame/)
  assert.equal(called, false)
})

test("a failed close preserves configuration and prompt errors", { timeout: 5000, skip: process.platform === "win32" }, async t => {
  const cwd = mkdtempSync(join(tmpdir(), "ada-close-"))
  t.after(() => rmSync(cwd, { recursive: true, force: true }))
  const binary = join(cwd, "fail-close")
  writeFileSync(binary, `#!/bin/sh
id=0
while read request; do
  id=$((id+1))
  case "$request" in
    *session/new*) reply='"result":{"sessionId":"one"}' ;;
    *session/set_config_option*) reply='"error":{"message":"config failed"}' ;;
    *session/prompt*bad*) reply='"error":{"message":"prompt failed"}' ;;
    *session/close*) reply='"error":{"message":"close failed"}' ;;
    *) reply='"result":{}' ;;
  esac
  printf '{"id":%d,%s}\\n' "$id" "$reply"
  case "$request" in
    *session/prompt*good*) echo '{"method":"session/update","params":{"sessionId":"one","update":{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn"}}}' ;;
  esac
done
`, { mode: 0o700 })
  const ada = createAda({ binary, cwd })
  t.after(() => ada.close())
  await assert.rejects(ada.createSession({ model: "bad" }), /config failed/)
  await assert.rejects(ada.run("bad"), /prompt failed/)
  await assert.rejects(ada.run("good"), /close failed/)
})

async function checkWithdrawal(t, method) {
  const cwd = mkdtempSync(join(tmpdir(), "ada-withdraw-"))
  t.after(() => rmSync(cwd, { recursive: true, force: true }))
  const binary = join(cwd, "withdraw-question")
  writeFileSync(binary, `#!/bin/sh
read request
echo '{"id":1,"result":{}}'
echo '{"id":"q","method":"${method}","params":{}}'
read request
echo '{"method":"$/cancel_request","params":{"requestId":"q"}}'
echo '{"id":2,"result":{"sessions":[]}}'
read request
case "$request" in
  *'"id":"q"'*) echo '{"id":null,"error":{"message":"late reply"}}' ;;
  *) echo '{"id":3,"result":{"sessions":[]}}' ;;
esac
cat >/dev/null
`, { mode: 0o700 })
  const answer = Promise.withResolvers()
  const ada = createAda({ binary, cwd, onQuestion: () => answer.promise, onPermission: () => answer.promise })
  t.after(() => ada.close())
  await ada.listSessions()
  answer.resolve(method === "_ada/question" ? { answers: ["yes"] } : true)
  await delay(0)
  assert.deepEqual(await ada.listSessions(), [])
}

for (const method of ["_ada/question", "session/request_permission"]) {
  test(`a withdrawn ${method} cannot send a late answer`, { timeout: 5000, skip: process.platform === "win32" }, t => checkWithdrawal(t, method))
}

test("invalid Unicode in a question answer leaves the session usable", { timeout: 5000 }, async t => {
  const ada = fixture(t, [
    { tool: "ask_user", input: { question: "Choose" } }, { text: "worked" }, { text: "next" },
  ], { onQuestion: () => ({ answers: [JSON.rawJSON('"\\ud83d"')] }) })
  const session = await ada.createSession()
  const events = await Array.fromAsync(session.prompt("choose"))
  assert.equal(events.at(-1).stopReason, "end_turn")
  assert.equal((await Array.fromAsync(session.prompt("again")))[0].text, "next")
})

test("an unpaired surrogate rejects the prompt without blocking later requests", { timeout: 5000 }, async t => {
  const ada = fixture(t, [{ text: "ok" }])
  const session = await ada.createSession()
  await assert.rejects(Array.fromAsync(session.prompt("abc😀".slice(0, 4))), TypeError)
  const events = await Array.fromAsync(session.prompt("abc😀"))
  assert.equal(events[0].text, "ok")
})

test("an unserializable prompt rejects once and leaves the session usable", { timeout: 10000 }, async t => {
  const ada = fixture(t, [{ text: "ok" }])
  const session = await ada.createSession()
  const schema = { type: "object" }
  schema.properties = { child: schema }
  await assert.rejects(Array.fromAsync(session.prompt("invalid", { task: { schema } })), TypeError)
  const events = await Array.fromAsync(session.prompt("valid"))
  assert.equal(events.at(-1).stopReason, "end_turn")
  await session.close()
})

test("unanswered approval requests in ask mode default to rejection", { timeout: 10000 }, async t => {
  const ada = fixture(t, [{ tool: "write", input: { path: "denied.txt", content: "x" } }, { text: "done" }], { mode: "ask" })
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
    mode: "ask", onPermission: () => { controller.abort(); return false },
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
  ], { mode: "ask", onPermission: async () => { controller.abort(); await delay(50); return true } })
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

test("subscriber mutations cannot alter other subscribers or the prompt", { timeout: 5000 }, async t => {
  const ada = fixture(t, [{ text: "ok" }])
  const seen = []
  ada.subscribe(event => {
    if (event.update?.sessionUpdate === "agent_message_chunk") {
      event.sessionId = "changed"
      event.update.content.text = "changed"
    }
  })
  ada.subscribe(event => {
    if (event.update?.sessionUpdate === "agent_message_chunk") seen.push(event)
  })
  const result = await ada.run("hello")
  assert.equal(result.text, "ok")
  assert.equal(seen[0].sessionId, result.sessionId)
  assert.equal(seen[0].update.content.text, "ok")
})

test("host tool approval, task notifications and export", { timeout: 10000 }, async t => {
  let received
  const states = []
  const ada = fixture(t, [{ tool: "lookup", input: { item: "tea" } }, { text: '{"count":3}' }], {
    tools: { lookup: { description: "Read stock", execute: input => { received = input; return 3 } } },
    onPermission: () => true,
  })
  const off = ada.subscribe(e => { if (e.type === "task") states.push(e.state) })
  const result = await ada.run("stock", { task: { schema: { type: "object", required: ["count"] } } })
  off()
  assert.deepEqual(received, { item: "tea" })
  assert.equal(JSON.parse(result.text).count, 3)
  assert.deepEqual(states, ["running", "waiting_permission", "running", "completed"])
  const session = await ada.resumeSession(result.sessionId)
  assert.equal(JSON.parse(await session.export("json"))[0].text, "stock")
  await session.close()
})

test("steering reaches an active turn without a second prompt", { timeout: 10000 }, async t => {
  const approval = Promise.withResolvers()
  const ada = fixture(t, [{ tool: "lookup", input: {} }, { text: "revised" }], {
    tools: { lookup: { description: "Read data", execute: () => "data" } },
    onPermission: () => approval.promise,
  })
  const session = await ada.createSession()
  const pending = Promise.withResolvers()
  const off = ada.subscribe(event => {
    if (event.type === "task" && event.state === "waiting_permission" && event.sessionId === session.id) pending.resolve()
  })
  const turn = Array.fromAsync(session.prompt("start"))
  await pending.promise
  off()
  await session.steer("summarize instead")
  approval.resolve(false)
  assert.match(JSON.stringify(await turn), /revised/)
  assert.match(await session.export(), /summarize instead/)
  await assert.rejects(session.steer("late"))
})

test("schema mismatches fail the turn", { timeout: 10000 }, async t => {
  const ada = fixture(t, [{ text: '{"count":false}' }])
  await assert.rejects(ada.run("stock", { task: { schema: {
    type: "object", properties: { count: { type: "integer" } },
  } } }), /schema/)
})

test("cancelling a prompt aborts its host tool", { timeout: 10000 }, async t => {
  const started = Promise.withResolvers()
  const ada = fixture(t, [{ tool: "wait", input: {} }, { text: "next" }], {
    tools: { wait: { description: "Wait for cancellation", execute: async (_, { signal }) => {
      started.resolve(signal)
      await delay(5000, undefined, { signal })
    } } },
    onPermission: () => true,
  })
  const session = await ada.createSession()
  const turn = Array.fromAsync(session.prompt("wait"))
  const signal = await started.promise
  session.cancel()
  assert.equal((await turn).at(-1).stopReason, "cancelled")
  assert.equal(signal.aborted, true)
  const next = await Array.fromAsync(session.prompt("continue"))
  assert.equal(next.find(e => e.type === "text").text, "next")
})

test("structured answers wait for delegated work and resume clipped JSON", { timeout: 10000 }, async t => {
  const ada = fixture(t, [
    { tool: "agent", input: { description: "count", task: "count", background: true } },
    { agent: "general", text: "42", delay_ms: 80 },
    { text: '{"n":4', stop_reason: "max_tokens" }, { text: "2}" },
  ], { mode: "auto" })
  const result = await ada.run("count", { task: { schema: { type: "object" } } })
  assert.deepEqual(JSON.parse(result.text), { n: 42 })
})

test("rejects steering during the last model request", { timeout: 10000 }, async t => {
  const pending = Promise.withResolvers()
  const approval = Promise.withResolvers()
  const ada = fixture(t, [{ tool: "lookup", input: {} }], {
    tools: { lookup: { description: "Look up", execute: () => "ok" } },
    onPermission: () => { pending.resolve(); return approval.promise },
  })
  const session = await ada.createSession()
  const turn = Array.fromAsync(session.prompt("start", { task: { max_steps: 1 } }))
  await pending.promise
  try {
    await assert.rejects(session.steer("late"), /no active task/)
  } finally {
    approval.resolve(false)
    await turn
  }
})

test("host tool schemas and callbacks preserve large integer IDs", { timeout: 10000 }, async t => {
  const received = []
  const ada = fixture(t, [
    { tool: "lookup", input: { id: JSON.rawJSON("9007199254740992") } },
    { tool: "lookup", input: { id: JSON.rawJSON("9007199254740993") } },
    { text: '{"id":9007199254740993}' },
  ], {
    tools: { lookup: {
      description: "Get entry",
      inputSchema: { type: "object", properties: { id: { const: 9007199254740993n } } },
      execute: input => { received.push(input.id); return input },
    } },
    onPermission: () => true,
  })
  const session = await ada.createSession()
  const events = await Array.fromAsync(session.prompt("lookup"))
  assert.deepEqual(received, [9007199254740993n])
  assert.ok(events.some(e => e.type === "tool" && e.tool.status === "completed"
    && JSON.stringify(e.tool.content).includes("9007199254740993")))
  assert.equal(events.filter(e => e.type === "text").map(e => e.text).join(""), '{"id":9007199254740993}')
})

test("questions accept input and follow-ups can be withdrawn", { timeout: 10000 }, async t => {
  let session, message
  const ada = fixture(t, [{ tool: "ask_user", input: { question: "Choose" } }, { text: "done" }], {
    async onQuestion(request) {
      assert.equal(request.sessionId, session.id)
      message = await session.followUp("later")
      await session.withdraw(message)
      return { answers: ["yes"] }
    },
  })
  session = await ada.createSession()
  await Array.fromAsync(session.prompt("choose"))
  assert.equal(await session.inputStatus(message), "withdrawn")
  const branch = await session.fork()
  assert.notEqual(branch.id, session.id)
  assert.match(await branch.export(), /done/)
})

test("interrupt and follow-up reach different model boundaries", { timeout: 10000 }, async t => {
  const ada = fixture(t, [
    { text: "starting", delay_ms: 30000 }, { text: "revised" }, { text: "followed up" },
  ])
  const session = await ada.createSession()
  const input = session.prompt("begin")
  let interrupt, later
  const text = []
  for await (const event of input) {
    if (event.type !== "text") continue
    text.push(event.text)
    if (!interrupt) {
      later = await session.followUp("afterwards")
      interrupt = await session.interrupt("change direction")
    }
  }
  assert.equal(await session.inputStatus(interrupt), "applied")
  assert.equal(await session.inputStatus(later), "applied")
  assert.match(text.join(""), /revisedfollowed up/)
  const log = await session.export()
  assert.ok(log.indexOf("change direction") < log.indexOf("afterwards"))
})

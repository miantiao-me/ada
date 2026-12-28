import { spawn } from "node:child_process"
import { EventEmitter, on } from "node:events"
import { resolve } from "node:path"
import { createInterface } from "node:readline"
import { nativeBinary } from "./native.js"

// Keep integer identifiers exact across schema checks, approvals and host callbacks.
function parseNumber(_, value, context) {
  if (typeof value === "number" && !Number.isSafeInteger(value) && /^-?\d+$/.test(context.source)) {
    return BigInt(context.source)
  }
  return value
}

function encode(value) {
  return JSON.stringify(value, (_, v) => typeof v === "bigint" ? JSON.rawJSON(v.toString()) : v)
}

function rpcError({ message, code, data }) {
  return Object.assign(new Error(message), { code, data })
}

export function createAda(options = {}) {
  const cwd = resolve(options.cwd ?? ".")
  const args = options.save === false ? ["--no-save", "acp"] : ["acp"]
  for (const path of options.workspaces ?? []) args.unshift("--workspace", resolve(cwd, path))
  const subscribers = new Set()
  function publish(event) {
    for (const fn of subscribers) {
      try { Promise.resolve(fn(event)).catch(() => {}) } catch {}
    }
  }
  const hostCalls = new Map()
  async function host({ id, params }) {
    const controller = new AbortController()
    const { signal } = controller
    hostCalls.set(id, controller)
    try {
      const result = await options.tools[params.name].execute(params.input, { sessionId: params.sessionId, executionId: params.executionId, signal })
      if (!signal.aborted) send({ id, result: { content: typeof result === "string" ? result : encode(result ?? null) } })
    } catch {
      if (!signal.aborted) send({ id, result: { isError: true, content: "Host tool failed" } })
    } finally {
      hostCalls.delete(id)
    }
  }
  const child = spawn(options.binary ?? nativeBinary(), args, {
    cwd, env: { ...process.env, ...options.env, ADA_MANAGED_BY: "npm", ADA_NO_UPDATE: "1" },
    stdio: ["pipe", "pipe", "inherit"], windowsHide: true,
  })
  const pending = new Map()
  const turns = new Map()
  const sessions = new Map()
  const exited = Promise.withResolvers()
  let nextId = 0
  let failure

  function finish(id, error, stopReason) {
    const turn = turns.get(id)
    if (!turn) return
    turns.delete(id)
    turn.signal?.removeEventListener("abort", turn.abort)
    if (stopReason) turn.events.emit("update", { type: "done", stopReason })
    turn.error = error
    turn.events.emit("end")
    turn.done.resolve()
  }

  function stop(error) {
    if (failure) return
    failure = error
    for (const call of pending.values()) call.reject(error)
    pending.clear()
    for (const controller of hostCalls.values()) controller.abort()
    hostCalls.clear()
    for (const id of turns.keys()) finish(id, error)
    sessions.clear()
    child.stdin.end()
  }
  child.once("error", stop)
  child.stdin.on("error", stop)
  child.once("close", (code, signal) => {
    stop(new Error(`Ada exited (${signal ?? code})`))
    exited.resolve()
  })

  function send(frame) {
    if (failure) return
    child.stdin.write(encode({ jsonrpc: "2.0", ...frame }) + "\n")
  }
  function call(method, params) {
    if (failure) return Promise.reject(failure)
    const id = ++nextId
    const result = Promise.withResolvers()
    pending.set(id, result)
    send({ id, method, params })
    return result.promise
  }

  async function approve({ id, params }) {
    let optionId = "reject"
    try {
      if (await options.onPermission?.(params) === true) optionId = "allow"
    } catch {
      // An approval handler failure must never grant permission.
    }
    send({ id, result: { outcome: { outcome: "selected", optionId } } })
  }

  const lines = createInterface({ input: child.stdout, crlfDelay: Infinity })
  lines.on("error", stop)
  lines.on("line", line => {
    let frame
    try { frame = JSON.parse(line, parseNumber) } catch (error) { return stop(error) }
    if (!frame.method) {
      const call = pending.get(frame.id)
      pending.delete(frame.id)
      if (frame.error) call?.reject(rpcError(frame.error))
      else call?.resolve(frame.result)
      return
    }
    if (frame.method === "$/cancel_request") return hostCalls.get(frame.params.requestId)?.abort()
    if (frame.method === "_ada/question") {
      const controller = new AbortController()
      hostCalls.set(frame.id, controller)
      void Promise.resolve().then(() => options.onQuestion(frame.params, controller.signal))
        .then(result => send({ id: frame.id, result: result ?? { cancelled: true } }))
        .catch(() => send({ id: frame.id, result: { cancelled: true } }))
        .finally(() => hostCalls.delete(frame.id))
      return
    }
    if (frame.method === "_ada/tool") return void host(frame)
    if (frame.method === "_ada/task") {
      publish({ type: "task", ...frame.params })
      return
    }
    if (frame.method === "session/update") publish({ type: "update", ...frame.params })
    if (frame.method === "session/request_permission") return void approve(frame)
    if (frame.method !== "session/update") return
    const { sessionId, update } = frame.params
    const turn = turns.get(sessionId)
    if (!turn || turn.cancelling) return
    switch (update.sessionUpdate) {
      case "agent_message_chunk":
        turn.events.emit("update", { type: "text", text: update.content.text })
        break
      case "tool_call": case "tool_call_update":
        turn.events.emit("update", { type: "tool", tool: update })
        break
      case "usage_update":
        turn.events.emit("update", { type: "usage", used: update.used, size: update.size, cost: update.cost })
        break
      case "state_update":
        // ACP v2 acknowledges a saved prompt before its completion.
        if (update.state !== "idle" || !update.stopReason) break
        if (update.error) return finish(sessionId, rpcError(update.error))
        if (update.stopReason === "end_turn" && update.background?.length) break
        finish(sessionId, undefined, update.stopReason)
    }
  })

  const tools = Object.entries(options.tools ?? {}).map(([name, tool]) => ({
    name, description: tool.description, inputSchema: tool.inputSchema ?? { type: "object" },
  }))
  const ready = call("initialize", { protocolVersion: 2, capabilities: {}, _meta: { taskEvents: true, questions: !!options.onQuestion, tools } })
  ready.catch(stop)

  async function open(sessionId, settings = {}) {
    await ready
    if (sessionId !== undefined && !sessionId) throw new TypeError("A session ID is required")
    if (sessions.has(sessionId)) throw new Error("Session is already open")
    const handle = Symbol()
    if (sessionId) sessions.set(sessionId, handle)
    let info
    try {
      info = sessionId
        ? await call("session/resume", { sessionId })
        : await call("session/new", { cwd: resolve(cwd, settings.cwd ?? ".") })
    } catch (error) {
      if (sessionId) sessions.delete(sessionId)
      throw error
    }
    const id = sessionId ?? info.sessionId
    sessions.set(id, handle)
    const cancel = () => {
      const turn = turns.get(id)
      if (sessions.get(id) !== handle || !turn || turn.cancelling) return
      turn.cancelling = true
      call("_ada/cancel_tree", { sessionId: id }).then(
        () => { if (turns.get(id) === turn) finish(id, undefined, "cancelled") },
        error => { if (turns.get(id) === turn) finish(id, error) },
      )
    }
    async function control(method, params) {
      if (sessions.get(id) !== handle) throw new Error("Session closed")
      return call("_ada/" + method, { ...params, sessionId: id })
    }
    async function close() {
      if (sessions.get(id) !== handle) return
      sessions.delete(id)
      finish(id, new Error("Session closed"))
      await call("session/close", { sessionId: id })
    }
    try {
      for (const [configId, value] of Object.entries({ mode: options.mode ?? "ask", model: settings.model ?? options.model })) {
        if (value !== undefined) await call("session/set_config_option", { sessionId: id, configId, value })
      }
    } catch (error) {
      await close()
      throw error
    }
    return {
      id, interrupted: info._meta?.interrupted === true, cancel, close,
      async steer(text) {
        if (sessions.get(id) !== handle) throw new Error("Session closed")
        return (await call("_ada/steer", { sessionId: id, text })).messageId
      },
      async interrupt(text) { return (await control("interrupt", { text })).messageId },
      async followUp(text) { return (await control("follow_up", { text })).messageId },
      async withdraw(messageId) { await control("withdraw", { messageId }) },
      async inputStatus(messageId) { return (await control("input_status", { messageId })).state },
      async fork(eventId, summary = false) { return open((await control("fork", { eventId, summary })).sessionId) },
      async clone() { return open((await control("clone", {})).sessionId) },
      async export(format = "markdown") {
        if (sessions.get(id) !== handle) throw new Error("Session closed")
        return (await call("_ada/export", { sessionId: id, format })).text
      },
      recover(settings) { return this.prompt("", { ...settings, recover: true }) },
      async *prompt(text, { signal, task, recover } = {}) {
        signal?.throwIfAborted()
        if (sessions.get(id) !== handle) throw new Error("Session closed")
        if (turns.has(id)) throw new Error("A prompt is already running in this session")
        const turn = { signal, abort: cancel, events: new EventEmitter(), done: Promise.withResolvers() }
        turns.set(id, turn)
        const updates = on(turn.events, "update", { close: ["end"] })
        signal?.addEventListener("abort", cancel, { once: true })
        try {
          await call("session/prompt", { sessionId: id, prompt: [{ type: "text", text }], _meta: { task, recover } }).catch(error => {
            if (turns.get(id) === turn) finish(id, error)
            throw error
          })
          for await (const [event] of updates) {
            signal?.throwIfAborted()
            yield event
          }
          signal?.throwIfAborted()
          if (turn.error) throw turn.error
        } finally {
          if (turns.get(id) === turn) {
            cancel()
            await turn.done.promise
          }
        }
      },
    }
  }

  return {
    subscribe(fn) {
      subscribers.add(fn)
      return () => { subscribers.delete(fn) }
    },
    createSession: settings => open(undefined, settings),
    resumeSession: (id, settings) => open(id, settings),
    async listSessions(directory = ".") {
      await ready
      return (await call("session/list", { cwd: resolve(cwd, directory) })).sessions
    },
    async run(prompt, settings = {}) {
      settings.signal?.throwIfAborted()
      const session = await open(undefined, settings)
      const result = { sessionId: session.id, text: "" }
      try {
        for await (const event of session.prompt(prompt, settings)) {
          if (event.type === "text") result.text += event.text
          if (event.type === "usage") result.usage = event
          if (event.type === "done") result.stopReason = event.stopReason
        }
        return result
      } finally {
        await session.close()
      }
    },
    async close() {
      stop(new Error("Ada closed"))
      const timer = setTimeout(() => child.kill("SIGKILL"), 2000)
      try { await exited.promise } finally { clearTimeout(timer) }
    },
  }
}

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
  const json = JSON.stringify(value, (_, v) => typeof v === "bigint" ? JSON.rawJSON(v.toString()) : v)
  // Boxed strings and JSON.rawJSON can produce surrogate escapes after the replacer runs.
  if (json && (!json.isWellFormed() || /\\ud[89a-f]/i.test(json))) {
    JSON.parse(json, (key, v) => {
      if (!key.isWellFormed() || (typeof v === "string" && !v.isWellFormed())) {
        throw new TypeError("ACP strings must contain valid Unicode")
      }
      return v
    })
  }
  return json
}

function rpcError({ message, code, data }) {
  return Object.assign(new Error(message), { code, data })
}

async function closeAfterError(close, error) {
  try { await close() } catch {}
  throw error
}

export function createAda(options = {}) {
  const cwd = resolve(options.cwd ?? ".")
  const args = options.save === false ? ["--no-save", "acp"] : ["acp"]
  for (const path of options.workspaces ?? []) args.unshift("--workspace", resolve(cwd, path))
  const subscribers = new Set()
  function publish(type, params) {
    if (!subscribers.size) return
    const event = { type, ...params }
    for (const fn of subscribers) {
      try { Promise.resolve(fn(structuredClone(event))).catch(() => {}) } catch {}
    }
  }
  const hostCalls = new Map()
  async function host({ id, method, params }) {
    const controller = new AbortController()
    const { signal } = controller
    hostCalls.set(id, controller)
    let fallback = { isError: true, content: "Host tool failed" }
    try {
      // A cancellation can follow in the same stdout chunk.
      await Promise.resolve()
      if (signal.aborted) return
      let result
      if (method === "session/request_permission") {
        fallback = approval("reject")
        result = await options.onPermission?.(params) === true ? approval("allow") : fallback
      } else if (method === "_ada/question") {
        fallback = { cancelled: true }
        result = await options.onQuestion(params, signal) ?? fallback
      } else {
        const value = await options.tools[params.name].execute(params.input, { sessionId: params.sessionId, executionId: params.executionId, signal })
        result = { content: typeof value === "string" ? value : encode(value ?? null) }
      }
      if (!signal.aborted) send({ id, result })
    } catch {
      if (!signal.aborted) send({ id, result: fallback })
    } finally {
      if (hostCalls.get(id) === controller) hostCalls.delete(id)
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
  function call(method, params, turn) {
    if (failure) return Promise.reject(failure)
    const id = ++nextId
    return new Promise((resolve, reject) => {
      send({ id, method, params })
      pending.set(id, { resolve, reject, turn })
    })
  }

  function approval(optionId) {
    return { outcome: { outcome: "selected", optionId } }
  }

  const lines = createInterface({ input: child.stdout, crlfDelay: Infinity })
  lines.on("error", stop)
  lines.once("close", () => stop(new Error("Ada closed its output stream")))
  lines.on("line", line => {
    if (failure) return
    try { receive(JSON.parse(line, parseNumber)) } catch (error) { stop(error) }
  })
  function receive(frame) {
    if (!frame?.method && frame?.id == null && !frame?.error) throw new Error("Invalid ACP frame")
    if (!frame.method) {
      if (frame.id == null && frame.error) return stop(rpcError(frame.error))
      const call = pending.get(frame.id)
      pending.delete(frame.id)
      if (frame.error) call?.reject(rpcError(frame.error))
      else if (call) {
        // The same stdout chunk can contain both the acknowledgement and the first updates.
        if (call.turn) call.turn.acknowledged = true
        call.resolve(frame.result)
      }
      return
    }
    if (frame.method === "$/cancel_request") return hostCalls.get(frame.params.requestId)?.abort()
    if (frame.method === "_ada/question" || frame.method === "_ada/tool" || frame.method === "session/request_permission") return void host(frame)
    if (frame.method === "_ada/task") return publish("task", frame.params)
    if (frame.method !== "session/update") return
    publish("update", frame.params)
    const { sessionId, update } = frame.params
    const turn = turns.get(sessionId)
    // A resumed session can still deliver the previous prompt's final idle state.
    if (!turn?.acknowledged || turn.cancelling) return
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
  }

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
      for (const [configId, value] of Object.entries({ mode: options.mode, model: settings.model ?? options.model })) {
        if (value !== undefined) await call("session/set_config_option", { sessionId: id, configId, value })
      }
    } catch (error) {
      return closeAfterError(close, error)
    }
    return {
      id, interrupted: info._meta?.interrupted === true, cancel, close,
      async steer(text) { return (await control("steer", { text })).messageId },
      async interrupt(text) { return (await control("interrupt", { text })).messageId },
      async followUp(text) { return (await control("follow_up", { text })).messageId },
      async withdraw(messageId) { await control("withdraw", { messageId }) },
      async inputStatus(messageId) { return (await control("input_status", { messageId })).state },
      async fork(eventId, summary = false) { return open((await control("fork", { eventId, summary })).sessionId) },
      async clone() { return open((await control("clone", {})).sessionId) },
      async export(format = "markdown") { return (await control("export", { format })).text },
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
          await call("session/prompt", { sessionId: id, prompt: [{ type: "text", text }], _meta: { task, recover } }, turn).catch(error => {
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
      } catch (error) {
        return closeAfterError(session.close, error)
      }
      await session.close()
      return result
    },
    async close() {
      stop(new Error("Ada closed"))
      const timer = setTimeout(() => child.kill("SIGKILL"), 2000)
      try { await exited.promise } finally { clearTimeout(timer) }
    },
  }
}

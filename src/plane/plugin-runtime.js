(function (sync, call, register,
    canRunTimer, reportTimerError, timerPollInterval, timeoutArmed, holdTimerWakes, requestTimerTick) {
  "use strict";
  const fmt = (a) => a.map((x) => {
    if (typeof x === "string") return x;
    try { return JSON.stringify(x); } catch { return String(x); }
  }).join(" ");
  const log = (...a) => sync("log", fmt(a));
  globalThis.console = Object.freeze({ log, info: log, warn: log, error: log, debug: log });
  globalThis.ada = Object.freeze({
    version: sync("version", ""),
    // {cwd, model, mode, plugin, options}: options from plugins.<name>.options
    config: JSON.parse(sync("config", "")),
    log,
    // Every registration is tagged with this plugin's handle in the kernel and
    // swept when the plugin is unloaded or reloaded.
    // handler(input, {session_id, agent, call_id})
    registerTool(spec, handler) {
      if (!spec || typeof spec.name !== "string") throw new TypeError("registerTool: spec.name is required");
      if (typeof handler !== "function") throw new TypeError("registerTool: a handler function is required");
      register("tool", JSON.stringify(spec), (p) => handler(p.input, p.ctx));
    },
    on(hook, fn) { register("hook", JSON.stringify({ hook }), fn); },
    registerPrompt(id, text) { sync("prompt", JSON.stringify({ id: String(id), text: String(text) })); },
    // A sub-agent profile: {name, description, prompt?, tools?, mode?, model?, effort?, max_steps?, context?, isolation?, background?, spawn?}
    registerAgent(spec) {
      if (!spec || typeof spec.name !== "string") throw new TypeError("registerAgent: spec.name is required");
      sync("agent", JSON.stringify(spec));
    },
    // A slash command: {name, description?, argument_hint?, model?, prompt} where prompt may use $ARGUMENTS, $1..$9
    registerCommand(spec) {
      if (!spec || typeof spec.name !== "string" || typeof spec.prompt !== "string") throw new TypeError("registerCommand: spec.name and spec.prompt are required");
      sync("command", JSON.stringify(spec));
    },
    state: Object.freeze({
      get: (key, opts) => call("state", JSON.stringify({key, scope:opts?.scope, session_id:opts?.session_id})),
      set: (key, value, opts) => call("state", JSON.stringify({key, value, scope:opts?.scope, session_id:opts?.session_id})),
    }),
    tools: Object.freeze({
      // -> Promise<{content: string, is_error: boolean}>; gated like any other call.
      // opts.session_id: the session to act for (its agent's permissions apply).
      call: (name, input, opts) => call("tool.call", JSON.stringify({ name, input: input ?? {}, session_id: opts?.session_id ?? "" })),
    }),
    // A placeholder for a credential in plugins.<name>.secrets: ada.fetch sends the
    // value in its place; the plugin never sees it.
    secret: (name) => sync("secret", String(name)),
    // HTTP to the hosts in plugins.<name>.net -> {url, status, ok, headers, body, encoding?, json()}
    async fetch(url, opts) {
      opts = opts ?? {};
      const headers = {};
      for (const [k, v] of Object.entries(opts.headers ?? {})) headers[String(k)] = String(v);
      let body = opts.body ?? null;
      if (body !== null && typeof body !== "string") {
        body = JSON.stringify(body);
        if (!Object.keys(headers).some((h) => h.toLowerCase() === "content-type")) headers["content-type"] = "application/json";
      }
      const r = await call("fetch", JSON.stringify({ url: String(url), method: String(opts.method ?? "GET").toUpperCase(), headers: Object.entries(headers), body, timeout_ms: Number(opts.timeout_ms) || 0 }));
      r.json = () => JSON.parse(r.body);
      return Object.freeze(r);
    },
    llm: Object.freeze({
      // {prompt | messages, system?, model? ("provider/model" | "small"), max_tokens?, effort?, session_id?}
      // -> {text, stop_reason, model, usage}
      complete: async (req) => call("llm", JSON.stringify(req ?? {})),
      decide: async ({model, session_id, state, questions}) =>
        call("llm", JSON.stringify({model, session_id, decision:{state, questions}})),
    }),
    agents: Object.freeze({
      // {task, profile?, description?, background?, isolation?, output_schema?} for a running session
      // -> {report, is_error, child, usage}; throws when the agent could not start
      async spawn(spec, opts) {
        const r = await call("tool.call", JSON.stringify({ name: "agent", input: spec ?? {}, session_id: opts?.session_id ?? "" }));
        if (r.is_error && !r.child) throw new Error(r.content);
        return { report: r.content, is_error: r.is_error, child: r.child ?? "", usage: r.usage ?? {} };
      },
    }),
  });

  delete globalThis.setImmediate;
  delete globalThis.clearImmediate;
  const scheduleTimeout = globalThis.setTimeout;
  const cancelTimer = globalThis.clearTimeout;
  const now = performance.now;
  const { ceil, max, min, trunc } = Math;
  const timers = new Map();
  const eachTimer = timers.forEach.bind(timers);
  const addTimer = timers.set.bind(timers);
  const getTimer = timers.get.bind(timers);
  const removeTimer = timers.delete.bind(timers);
  const timerCount = Object.getOwnPropertyDescriptor(Map.prototype, "size").get.bind(timers);
  let nextTimer = 0;
  let pendingTimeouts = 0;
  let lastTick = now();
  let pollUntil = 0;
  const forgetTimer = (timer) => {
    removeTimer(timer.id);
    if (!timer.repeat && --pendingTimeouts === 0) timeoutArmed?.(false);
  };
  const runPendingTimers = (elapsed = 0, nextPoll = 0) => {
    if (canRunTimer?.() === false) return;
    // A tick runs the due callbacks in registration order before draining jobs.
    const tick = lastTick = now() - elapsed;
    pollUntil = tick + nextPoll;
    eachTimer((timer) => {
      if (timer.due > tick || canRunTimer?.() === false) return;
      cancelTimer(timer.handle);
      if (timer.repeat) armTimer(timer, tick + timer.delay);
      else forgetTimer(timer);
      const { callback } = timer;
      try { callback(); } catch (error) { reportTimerError(error); }
    });
  };
  const wakeAt = (due) => {
    const interval = timerPollInterval?.(pendingTimeouts > 0) ?? 0;
    if (interval === 0) return max(due, pollUntil, lastTick);
    const next = due > lastTick ? lastTick + interval * ceil((due - lastTick) / interval) : due;
    return max(next, pollUntil);
  };
  const armTimer = (timer, due) => {
    timer.due = due;
    const wake = () => {
      timer.handle = undefined;
      if (holdTimerWakes?.() || canRunTimer?.() === false) return;
      const wait = wakeAt(due) - now();
      if (wait > 0) timer.handle = scheduleTimeout(wake, max(1, ceil(wait)));
      else if (requestTimerTick) requestTimerTick();
      else runPendingTimers();
    };
    // Check the client's mode when the timer is due, not when it is armed.
    timer.handle = scheduleTimeout(wake, max(1, ceil(due - now())));
  };
  const schedule = (repeat) => (fn, ms, ...args) => {
    if (typeof fn !== "function") throw new TypeError("the callback must be a function");
    const callback = args.length ? () => fn(...args) : fn;
    if (timerCount() >= 10000) throw new Error("too many timers (at most 10000 per plugin)");
    const delay = max(repeat ? 10 : 1, min(trunc(ms) || 0, 86400000));
    nextTimer = (nextTimer + 1) >>> 0 || 1;
    const timer = { id: nextTimer, callback, repeat, delay };
    const registeredAt = now();
    if (timerCount() === 0 && pollUntil <= registeredAt) lastTick = registeredAt;
    if (!repeat && ++pendingTimeouts === 1) timeoutArmed?.(true);
    armTimer(timer, registeredAt + timer.delay);
    addTimer(timer.id, timer);
    return timer.id;
  };
  const clear = (id) => {
    const timer = getTimer(Number(String(id)));
    if (timer) {
      forgetTimer(timer);
      cancelTimer(timer.handle);
    }
  };
  const resumeTimerWakes = () => {
    if (canRunTimer?.() === false) return;
    eachTimer((timer) => {
      if (timer.handle === undefined) armTimer(timer, timer.due);
    });
  };
  globalThis.setTimeout = schedule(false);
  globalThis.setInterval = schedule(true);
  globalThis.clearTimeout = globalThis.clearInterval = clear;
  return {runPendingTimers, resumeTimerWakes, promiseThen: Promise.prototype.then};
});

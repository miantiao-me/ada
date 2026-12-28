(function (sync, call) {
  "use strict";
  const fmt = (a) => a.map((x) => {
    if (typeof x === "string") return x;
    try { return JSON.stringify(x, null, 2); } catch { return String(x); }
  }).join(" ");
  const log = (...a) => sync("log", fmt(a));
  globalThis.console = Object.freeze({ log, info: log, warn: log, error: log, debug: log });
  globalThis.print = log;
  const invoke = async (name, input) => {
    const r = await call("tool.call", JSON.stringify({ name: String(name), input: input ?? {} }));
    if (r.is_error) { const e = new Error(r.content); e.toolResult = r; throw e; }
    return r.structured ? JSON.parse(r.content) : r.content;
  };
  globalThis.codemode = Object.freeze({
    search: (query, limit) => invoke("tool_search", {query, limit}),
    describe: (name) => invoke("tool_search", {query: name, describe: true}),
  });
  // tools.read({path}), tools.bash({command}), tools["mcp__srv__x"]({...}), tools.call(name, input)
  globalThis.tools = new Proxy(Object.create(null), {
    get: (_, name) => name === "call" ? invoke : (typeof name === "string" && name !== "then" ? (input) => invoke(name, input) : undefined),
  });
  delete globalThis.setTimeout; delete globalThis.clearTimeout;
  delete globalThis.setInterval; delete globalThis.clearInterval;
  delete globalThis.setImmediate; delete globalThis.clearImmediate;
  return Promise.prototype.then;
})

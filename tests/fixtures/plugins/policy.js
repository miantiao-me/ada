// Fixture plugin: a deferred tool, an always-on tool, a policy hook,
// a context hook and a prompt section — all swept on unload.
ada.registerPrompt("house-style", "House style: answer in one short paragraph.");

ada.registerTool({
  name: "word_count",
  description: "Count words in a piece of text",
  deferred: true,
  input_schema: { type: "object", properties: { text: { type: "string" } }, required: ["text"] },
}, async ({ text }) => `${text.trim().split(/\s+/).length} words`);

ada.registerTool({
  name: "git_branch",
  description: "Current git branch (via the gated bash tool)",
  input_schema: { type: "object", properties: {} },
}, async (_, ctx) => {
  const r = await ada.tools.call("bash", { command: "git rev-parse --abbrev-ref HEAD 2>/dev/null || echo none" }, { session_id: ctx.session_id });
  return { content: r.content, is_error: r.is_error };
});

ada.on("before_tool", ({ name, input }) => {
  if (name === "bash" && /\brm\s+-rf\b/.test(input.command ?? "")) {
    return { deny: "rm -rf is not allowed in this repo" };
  }
});

ada.on("before_model", ({ messages }) => {
  ada.log(`context has ${messages.length} messages`);
});

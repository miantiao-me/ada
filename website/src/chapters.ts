const order = [
  "getting-started", "tasks", "configuration", "providers", "permissions", "prompts", "tools",
  "rewind", "subagents", "codemode", "mcp", "hooks", "plugins", "integrations",
  "security", "architecture", "platforms",
]
export function rank(slug: string) {
  const i = order.indexOf(slug)
  return i === -1 ? order.length : i
}

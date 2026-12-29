const tools = new Map(),
  operations = new Map()
function register(name, description, fields, required, access, run, deferred = false) {
  const properties = {}
  for (const [key, value] of Object.entries(fields)) {
    properties[key] = typeof value === 'string' ? { type: value } : value
    if (value === 'array') properties[key].items = { type: 'string' }
  }
  const input_schema = { type: 'object', properties, required }
  tools.set(name, { name, description, input_schema, access, run, deferred })
}
const range = (v, fallback, min, max) =>
  Math.max(min, Math.min(max, Number.isFinite(v) && Math.abs(v) < 2 ** 63 ? Math.trunc(v) : fallback))

function discoveryHints(hints) {
  const examples = []
  if (hints.history_search) examples.push('history_search for earlier messages in this branch')
  if (hints.web_search) examples.push('web_search for sources')
  if (hints.web_fetch) examples.push('web_fetch for URLs')
  if (hints.wait_for) examples.push('wait_for to pause')
  if (hints.agent_message) examples.push('agent_message to contact your parent')
  if (hints.plugin) examples.push('a plugin keyword')
  if (hints.mcp) examples.push('an MCP server name')
  return examples.length ? ' Try ' + examples.join(', ') + '.' : ''
}

function invoke(name, json) {
  if (name === 'catalog') return JSON.stringify([...tools.values()])
  const args = JSON.parse(json)
  if (name === 'describe') {
    const tool = JSON.parse(JSON.stringify(tools.get(args.name)))
    describe(tool, args)
    return JSON.stringify(tool)
  }
  if (operations.has(name)) return JSON.stringify(operations.get(name)(args))
  return JSON.stringify(tools.get(name).run(args.input, args))
}

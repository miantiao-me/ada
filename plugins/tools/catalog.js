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

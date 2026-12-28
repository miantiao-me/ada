const protocols = Object.create(null), routers = Object.create(null), providers = Object.create(null)
const add = (store, spec) => {
  if (!spec || !/^[a-z][a-z0-9_-]{0,47}$/.test(spec.id) || store[spec.id]) throw Error('Invalid or duplicate registration')
  store[spec.id] = spec
}
const ada = Object.freeze({
  registerProvider: spec => add(providers, spec),
  registerRouter: spec => add(routers, spec),
  registerProtocol: spec => add(protocols, spec)
})
function extension(op, raw) {
  const input = JSON.parse(raw)
  if (op === 'manifest') return JSON.stringify({providers, routers:Object.keys(routers), protocols:Object.keys(protocols)})
  if (op === 'route') return JSON.stringify(routers[input.id].select(input))
  const handler = providers[input.id][op]
  return JSON.stringify(typeof handler === 'function' ? handler(input.data) : input.data)
}

// A fresh closure owns each stream. Go frames SSE and validates tool arguments.
const result = { content: [], stop_reason: '', tokens_in: 0, tokens_out: 0 }
const blocks = new Map(),
  pending = new Map()
const argumentsByBlock = new Map()
let done = false,
  started = false,
  failure,
  deltas = []
const text = (v) => (typeof v === 'string' ? v : '')
const number = (v) => (Number.isFinite(v) ? Math.trunc(v) : 0)
const list = (v) => (Array.isArray(v) ? v : [])
const object = (v) => (v && typeof v === 'object' && !Array.isArray(v) ? v : {})
const incomplete = 'stream ended before the response completed'
function fail(message, retry = false, missing = false) {
  failure = { message, retry, missing }
}
function emit(kind, value) {
  if (value) deltas.push([kind, value])
}
function startCall() {
  started = true
  deltas.push(['tool', ''])
}
function identity(id, model) {
  result.id ||= text(id)
  result.model ||= text(model)
}
function tool(index, id, name, args, input) {
  const block = { type: 'tool_use', id: text(id), name: text(name), input: object(input) }
  blocks.set(index, block)
  if (args) argumentsByBlock.set(index, args)
  else argumentsByBlock.delete(index)
  return block
}
function append(index, kind, value) {
  if (!value) return
  started = true
  if (!blocks.has(index)) blocks.set(index, { type: kind, [kind]: '' })
  blocks.get(index)[kind] += value
  emit(kind, value)
}
function cache(ttl) {
  return ttl === '1h' ? { type: 'ephemeral', ttl } : { type: 'ephemeral' }
}
function idFor(id, limit = 64) {
  if (!id) return 'call_empty'
  const clean = encodeURIComponent(id).replace(/%[A-Fa-f0-9]{2}|[^A-Za-z0-9_-]/g, '_')
  if (clean.length <= limit) return clean
  let hash = 2166136261
  for (let i = 0; i < clean.length; i++) hash = Math.imul(hash ^ clean.charCodeAt(i), 16777619)
  return clean.slice(0, limit - 9) + '_' + (hash >>> 0).toString(16).padStart(8, '0')
}
function media(b, responses) {
  const s = b.source
  if (!s?.media_type || !s.data) return
  const url = 'data:' + s.media_type + ';base64,' + s.data
  const mime = s.media_type.split(';')[0].trim().toLowerCase()
  if (mime === 'application/pdf') {
    const filename = (b.title || b.name || s.name || 'document.pdf').split('/').pop()
    const file = { filename, file_data: url }
    return responses ? { type: 'input_file', ...file } : { type: 'file', file }
  }
  if (mime.startsWith('audio/')) {
    const format = ['audio/wave', 'audio/x-wav', 'audio/wav'].includes(mime)
      ? 'wav'
      : ['audio/mp3', 'audio/mpeg'].includes(mime)
        ? 'mp3'
        : ''
    if (!responses && format) return { type: 'input_audio', input_audio: { format, data: s.data } }
    return
  }
  return responses ? { type: 'input_image', image_url: url } : { type: 'image_url', image_url: { url } }
}
function bodyText(b) {
  return (b.is_error ? '[tool error]\n' : '') + b._text
}
function finish(stream) {
  if (typeof closeStream === 'function') closeStream(stream)
  const args = []
  for (const i of [...blocks.keys()].sort((a, b) => a - b)) {
    const b = blocks.get(i)
    if (
      b.type === 'tool_use' &&
      (!stream || typeof strictStop === 'undefined') &&
      (!result.stop_reason || result.stop_reason === 'end_turn')
    )
      result.stop_reason = 'tool_use'
    if (argumentsByBlock.has(i)) args.push({ index: result.content.length, raw: argumentsByBlock.get(i) })
    result.content.push(b)
  }
  if (!result.stop_reason && (!stream || typeof strictStop === 'undefined')) result.stop_reason = 'end_turn'
  return { result, args, done, started, failure }
}
function invoke(op, raw) {
  if (op === 'badRequest')
    return JSON.stringify(typeof badRequest === 'function' ? badRequest(JSON.parse(raw)) : {})
  if (op === 'encode') {
    const r = JSON.parse(raw)
    r.Tools ||= []
    r.Messages ||= []
    const plan = encode(r)
    if (r.BaseURL?.includes('opencode.ai/inference') && (r.RootKey || r.Session))
      (plan.headers ||= {})['x-opencode-session'] = r.RootKey || r.Session
    return JSON.stringify(plan)
  }
  if (op === 'finish') return JSON.stringify(finish(raw === 'stream'))
  deltas = []
  if (op === 'done') done = true
  else {
    const o = JSON.parse(raw)
    receive(o, op !== 'json', op.slice(4))
  }
  return JSON.stringify(deltas)
}

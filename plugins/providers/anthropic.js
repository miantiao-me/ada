const strictStop = true
function callID(id) {
  if (!id) return 'toolu_empty'
  return encodeURIComponent(id)
    .replace(/%[A-Fa-f0-9]{2}|[^A-Za-z0-9_-]/g, '_')
    .slice(0, 64)
}
function attachment(b) {
  if (b.source) {
    if (b.type === 'image') delete b.title
    else if (!b.title && b.source.name) b.title = b.source.name
    delete b.source.name
  }
  return b
}
function block(part) {
  const b = {}
  for (const key of Object.keys(part)) if (!key.startsWith('_')) b[key] = part[key]
  if (b.type === 'thinking' && (!part._same || !b.signature)) return
  if (b.type === 'text' && !b.text) return
  if (
    [
      'redacted_thinking',
      'fallback',
      'server_tool_use',
      'web_search_tool_result',
      'web_fetch_tool_result'
    ].includes(b.type) &&
    !part._same
  )
    return
  if (b.type !== 'thinking' && !part._native) delete b.signature
  if (b.type === 'tool_use') b.id = callID(b.id)
  if (b.type === 'tool_result') {
    b.tool_use_id = callID(b.tool_use_id)
    if (!part._native || b.images || b.attachments) {
      delete b.images
      delete b.attachments
      b.content = part._text
      if (part._media.length) {
        b.content = part._media.map(attachment)
        if (part._text) b.content.unshift({ type: 'text', text: part._text })
      }
    }
  }
  return attachment(b)
}
function encode(r) {
  const fallbacks = /^anthropic\/claude-(opus-5(-5)?|sonnet-5-5|(fable|mythos)-5-[12])$/.test(r.ModelRef)
  const inline = fallbacks || /^anthropic\/claude-(opus-4-8|fable-5|mythos-5|haiku-5-5)$/.test(r.ModelRef)
  const additions = new Map(),
    tools = [],
    messages = []
  for (const t of r.Tools) {
    const def = {
      name: t.name,
      description: t.description,
      input_schema: t.input_schema,
      eager_input_streaming: true
    }
    if (inline && t.deferred) additions.set(t.name, def)
    else tools.push(def)
  }
  for (const m of r.Messages) {
    const content =
      m.role === 'system'
        ? list(m._tool_additions)
            .filter((name) => additions.has(name))
            .map((name) => ({
              type: 'tool_addition',
              tool: { type: 'tool_definition', definition: additions.get(name) }
            }))
        : m.content.map(block).filter(Boolean)
    if (content.length) messages.push({ role: m.role, content })
  }
  const body = {
    model: r.Model,
    messages,
    max_tokens: r.MaxTokens,
    stream: r.Stream,
    system: [{ type: 'text', text: r.System }]
  }
  if (r.Tools.length) body.tools = tools
  if (r.AllowReasoning) {
    body.thinking = { type: 'adaptive', display: 'summarized' }
    if (r.Effort) body.output_config = { effort: r.Effort }
  }
  if (r.PromptCache !== 'off') body.system[0].cache_control = body.cache_control = cache(r.PromptCache)
  if (fallbacks) body.fallbacks = 'default'
  if (r.FastTier === 'fast') body.speed = 'fast'
  const headers = { 'anthropic-version': '2026-10-21' },
    betas = []
  if (messages.some((m) => m.role === 'system')) betas.push('inline-tools-2026-09-15')
  if (fallbacks) betas.push('server-side-fallback-2026-07-01')
  if (r.Bearer && r.Provider === 'anthropic') betas.push('oauth-2025-04-20')
  if (betas.length) headers['anthropic-beta'] = betas.join(',')
  return { path: '/messages', keyHeader: 'x-api-key', headers, body }
}
function counter(v, fallback) {
  if (typeof v === 'string' && v.startsWith('ada-number-')) return v
  return Number.isSafeInteger(v) ? v : fallback
}
function usage(u, initial) {
  u ||= {}
  if (initial || u.speed) result.fast = u.speed === 'fast'
  if (initial || u.output_tokens > 0) result.tokens_out = number(u.output_tokens)
  if (initial || u.input_tokens > 0) {
    result.CacheRead = counter(u.cache_read_input_tokens, initial ? 0 : result.CacheRead)
    result.CacheWrite = counter(u.cache_creation_input_tokens, initial ? 0 : result.CacheWrite)
    result.tokens_in = number(u.input_tokens)
    result.addCache = true
  }
}
let last = 0
function begin(i, b) {
  if (!b) return
  started = true
  last = Math.max(last, i)
  if (b.type === 'tool_use') startCall()
  blocks.set(i, b)
  pending.set(i, { value: text(b.text), signature: '', args: '' })
}
function receive(o, stream) {
  const i = Math.max(0, number(o.index)),
    d = object(o.delta)
  const p = pending.get(i),
    b = blocks.get(i)
  switch (o.type) {
    case 'message_start':
      identity(o.message?.id, o.message?.model)
      usage(o.message?.usage, true)
      break
    case 'content_block_start':
      begin(i, o.content_block)
      break
    case 'content_block_delta':
      if (!p && i >= last) break
      if (d.type === 'text_delta' || d.type === 'thinking_delta') {
        const kind = d.type.slice(0, -6),
          value = text(d[kind])
        if (p) p.value += value
        emit(kind, value)
      } else if (p && d.type === 'input_json_delta') p.args += text(d.partial_json)
      else if (p && d.type === 'signature_delta') p.signature += text(d.signature)
      else if (b?.type === 'text' && d.type === 'citations_delta' && d.citation != null)
        (b.citations ||= []).push(d.citation)
      break
    case 'content_block_stop':
      if (!p) break
      if (b.type === 'thinking' || b.type === 'text') b[b.type] = p.value
      if (p.signature) b.signature = p.signature
      if (b.type === 'tool_use' || b.type === 'server_tool_use') {
        b.input = {}
        if (p.args) argumentsByBlock.set(i, p.args)
      }
      pending.set(i, { value: '', signature: '', args: '' })
      break
    case 'message_delta':
      if (d.stop_reason) result.stop_reason = d.stop_reason
      usage(o.usage, false)
      break
    case 'message_stop':
      done = true
      break
    case 'error':
      fail(text(o.error?.type) + ': ' + text(o.error?.message), o.error?.type === 'overloaded_error')
      break
    default:
      if (!stream) {
        if (o.error) return fail(o.error.message || 'provider error: ' + JSON.stringify(o.error))
        identity(o.id, o.model)
        list(o.content).forEach((item, index) => {
          begin(index, item)
          emit('text', text(item.text))
          emit('thinking', text(item.thinking))
        })
        result.stop_reason = text(o.stop_reason)
        usage(o.usage, true)
      }
  }
}

function encode(r) {
  const base = r.BaseURL || ''
  const native = base.includes('api.openai.com')
  const router = base.includes('openrouter.ai') && !native
  const limit = native ? 40 : 64
  const messages = [{ role: native && r.AllowReasoning ? 'developer' : 'system', content: r.System }]
  for (const m of r.Messages) {
    if (m.role === 'assistant') {
      const msg = { role: 'assistant', content: null },
        calls = []
      let answer = ''
      for (const b of m.content) {
        if (b.type === 'text') answer += b.text
        if (
          b.type === 'thinking' &&
          b._same &&
          ['reasoning_content', 'reasoning', 'reasoning_text'].includes(b._reasoning_field)
        )
          msg[b._reasoning_field] = b.thinking
        if (b.type === 'tool_use')
          calls.push({
            id: idFor(b.id, limit),
            type: 'function',
            function: { name: b.name, arguments: b._args }
          })
      }
      if (answer) msg.content = answer
      if (calls.length) msg.tool_calls = calls
      if (answer || calls.length) messages.push(msg)
    }
    if (m.role !== 'user') continue
    const parts = [],
      attached = []
    let prompt = ''
    for (const b of m.content) {
      if (b.type === 'text') prompt += (prompt ? '\n\n' : '') + b.text
      else if (b.type === 'tool_result') {
        const id = idFor(b.tool_use_id, limit),
          count = b._media.length
        let output = bodyText(b)
        if (count) {
          const noun =
            b._attachments || b._media.some((p) => p.type !== 'image') ? 'attachment' : 'image'
          output += '\n[' + count + ' ' + noun + (count > 1 ? 's' : '') + ' attached in the next message]'
          attached.push(
            { type: 'text', text: 'Media returned by tool call ' + id + ':' },
            ...b._media.map((p) => media(p, false)).filter(Boolean)
          )
        }
        messages.push({ role: 'tool', tool_call_id: id, content: output })
      } else {
        const part = media(b, false)
        if (part) parts.push(part)
      }
    }
    if (attached.length) messages.push({ role: 'user', content: attached })
    if (prompt && parts.length) parts.unshift({ type: 'text', text: prompt })
    if (prompt || parts.length) messages.push({ role: 'user', content: parts.length ? parts : prompt })
  }
  const body = { model: r.Model, messages, stream: r.Stream }
  body[native ? 'max_completion_tokens' : 'max_tokens'] = r.MaxTokens
  if (r.Stream) body.stream_options = { include_usage: true }
  if (r.Tools.length)
    body.tools = r.Tools.map((t) => ({
      type: 'function',
      function: { name: t.name, description: t.description, parameters: t.input_schema }
    }))
  if (native) {
    body.store = false
    if (r.PromptCache !== 'off' && r.CacheKey) {
      body.prompt_cache_key = r.CacheKey
      if (r.PromptCache === '1h') body.prompt_cache_retention = '24h'
    }
  }
  if (r.PromptCache !== 'off' && (r.CacheControl || (router && r.Model.startsWith('anthropic/')))) {
    for (const m of [
      messages[0],
      messages
        .slice()
        .reverse()
        .find((v) => v.role === 'user')
    ]) {
      if (typeof m?.content === 'string')
        m.content = [{ type: 'text', text: m.content, cache_control: cache(r.PromptCache) }]
    }
  }
  if (r.AllowReasoning && r.Effort) {
    if (router) body.reasoning = { effort: r.Effort }
    else if (
      native ||
      ['opencode.ai', 'groq.com', 'api.mistral.ai', 'cerebras.ai'].some((v) => base.includes(v)) ||
      !['x.ai', 'together', 'moonshot', 'z.ai', 'bigmodel'].some((v) => base.includes(v))
    )
      body.reasoning_effort = r.Effort
  }
  if (r.GatewayTier) body.providerOptions = { gateway: { serviceTier: r.GatewayTier } }
  else if (r.FastTier) body.service_tier = r.FastTier
  const headers = base.includes('openrouter.ai') && r.RootKey ? { 'x-session-id': r.RootKey } : {}
  return { path: '/chat/completions', body, headers }
}
let next = 0
function usage(u) {
  if (!u?.prompt_tokens && !u?.completion_tokens) return
  result.tokens_in = number(u.prompt_tokens)
  result.tokens_out = number(u.completion_tokens)
  result.CacheRead = number(u.prompt_tokens_details?.cached_tokens) || number(u.prompt_cache_hit_tokens)
  result.CacheWrite = number(u.prompt_tokens_details?.cache_write_tokens)
  if (typeof u.cost === 'number') result.Cost = u.cost
}
function receive(o, stream) {
  if (o.error != null) return fail('provider error: ' + (o.error.message || JSON.stringify(o.error)))
  identity(o.id, o.model)
  usage(o.usage)
  const g = o.provider_metadata?.gateway
  if (o.service_tier) result.fast = ['priority', 'fast', 'ultrafast'].includes(o.service_tier)
  else if (g?.routing?.speed) result.fast = g.routing.speed === 'fast'
  else if (g?.serviceTier) result.fast = g.serviceTier === 'priority'
  for (const c of list(o.choices)) {
    usage(c.usage)
    const msg = object(stream ? c.delta : c.message)
    for (const key of ['reasoning_content', 'reasoning', 'reasoning_text']) {
      if (text(msg[key])) {
        append(-2, 'thinking', msg[key])
        blocks.get(-2)._reasoning_field = key
        break
      }
    }
    append(-1, 'text', text(msg.content))
    list(msg.tool_calls).forEach((call, n) => {
      const index = Number.isSafeInteger(call.index) ? call.index : next
      const i = stream ? Math.min(65536, Math.max(0, index)) : n
      next = Math.min(65536, Math.max(next, i + 1))
      const f = object(call.function)
      const b = blocks.get(i) || tool(i, call.id, f.name)
      if (f.name && !pending.has(i)) {
        startCall()
        pending.set(i, true)
      }
      b.id ||= text(call.id)
      b.name ||= text(f.name)
      if (f.arguments) argumentsByBlock.set(i, (argumentsByBlock.get(i) || '') + text(f.arguments))
    })
    if (c.finish_reason) {
      done = true
      result.stop_reason =
        {
          length: 'max_tokens',
          content_filter: 'refusal',
          tool_calls: 'tool_use',
          function_call: 'tool_use'
        }[c.finish_reason] || 'end_turn'
    }
  }
}
function closeStream() {
  for (const [i, b] of blocks)
    if (b.type === 'tool_use') {
      if (!b.name) blocks.delete(i)
      else b.id ||= 'call_' + i
    }
}

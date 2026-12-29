function encode(r) {
  const input = []
  for (const m of r.Messages) {
    if (m.role === 'user') {
      const parts = []
      for (const b of m.content) {
        if (b.type === 'tool_result') {
          const value = bodyText(b)
          const attachments = b._media.map((p) => media(p, true)).filter(Boolean)
          if (attachments.length && value) attachments.unshift({ type: 'input_text', text: value })
          input.push({
            type: 'function_call_output',
            call_id: idFor(b.tool_use_id),
            output: attachments.length ? attachments : value
          })
        } else if (b.type === 'text') parts.push({ type: 'input_text', text: b.text })
        else {
          const part = media(b, true)
          if (part) parts.push(part)
        }
      }
      if (parts.length) input.push({ role: 'user', content: parts })
    }
    if (m.role !== 'assistant') continue
    for (const b of m.content) {
      let item
      if (b.type === 'thinking' && b._same && b._openai_item) input.push(b._openai_item)
      if (b.type === 'text' && b.text)
        item = {
          type: 'message',
          role: 'assistant',
          content: [{ type: 'output_text', text: b.text }],
          status: 'completed'
        }
      if (b.type === 'tool_use')
        item = { type: 'function_call', call_id: idFor(b.id), name: b.name, arguments: b._args }
      if (item) {
        if (b._same && b._openai_id) item.id = b._openai_id
        input.push(item)
      }
    }
  }
  const body = {
    model: r.Model,
    instructions: r.System,
    input,
    stream: r.Stream,
    max_output_tokens: r.MaxTokens,
    store: false,
    parallel_tool_calls: true
  }
  if (r.CacheKey) body.prompt_cache_key = r.CacheKey
  if (r.Provider === 'openai' && r.PromptCache === '1h') body.prompt_cache_retention = '24h'
  if (r.Tools.length) {
    body.tools = r.Tools.map((t) => ({
      type: 'function',
      name: t.name,
      description: t.description,
      parameters: t.input_schema,
      strict: false
    }))
    body.tool_choice = 'auto'
  }
  if (r.AllowReasoning) {
    body.include = ['reasoning.encrypted_content']
    body.reasoning = { summary: 'auto', effort: r.Effort || undefined }
  }
  if (r.FastTier) body.service_tier = r.FastTier
  const headers = {}
  if (typeof customize === 'function') customize(r, body, headers)
  return { path: '/responses', headers, body, outputLimit: 'max_output_tokens' }
}
function itemAt(i) {
  if (!pending.has(i)) pending.set(i, { value: '', args: '' })
  return pending.get(i)
}
function commit(i, item, stream) {
  const p = itemAt(i)
  let b
  if ((p.kind || item.type) === 'reasoning') {
    let value = p.value.replace(/^[ \t\r\n]+|[ \t\r\n]+$/g, '')
    if (!stream)
      for (const part of list(item.summary)) {
        value += text(part.text)
        emit('thinking', text(part.text))
      }
    b = { type: 'thinking', thinking: value, _openai_item: item }
  } else if ((p.kind || item.type) === 'message') {
    let value = p.value
    if (!value)
      for (const part of list(item.content)) {
        value += text(part.text) + text(part.refusal)
        if (!stream) {
          emit('text', text(part.text))
          emit('text', text(part.refusal))
        }
      }
    b = { type: 'text', text: value, _openai_id: item.id }
  } else if ((p.kind || item.type) === 'function_call') {
    b = tool(i, item.call_id || p.id, item.name || p.name, item.arguments || p.args)
    if (item.id) b._openai_id = item.id
  }
  p.value = p.args = ''
  if (b) blocks.set(i, b)
}
const missingModel = (e) => e?.code === 'model_not_found'
function badRequest(e) {
  return {
    missing: missingModel(e),
    unsupportedOutputLimit:
      (e.code === 'unsupported_parameter' && e.param === 'max_output_tokens') ||
      /^unsupported parameter:[ \t"'.]*max_output_tokens[ \t"'.]*$/i.test(e.message.trim())
  }
}
function rejected(e) {
  fail('response failed: ' + (e?.message ?? (text(e) || 'unknown error')), e?.code === 'server_error', missingModel(e))
}
function complete(o, stream) {
  if (o.status === 'failed' && (!stream || (!blocks.size && missingModel(o.error))))
    return rejected(o.error)
  if (!stream) {
    if (!['completed', 'incomplete'].includes(o.status) && (o.status || !list(o.output).length))
      return fail(incomplete, true)
    list(o.output).forEach((item, i) => commit(i, item, false))
    identity(o.id, o.model)
  }
  result.fast = o.service_tier === 'priority'
  if ('usage' in o) {
    result.tokens_in = number(o.usage?.input_tokens)
    result.tokens_out = number(o.usage?.output_tokens)
    result.CacheRead = number(o.usage?.input_tokens_details?.cached_tokens)
  }
  if (result.stop_reason !== 'refusal') {
    result.stop_reason =
      o.status === 'incomplete'
        ? { max_output_tokens: 'max_tokens', content_filter: 'refusal' }[o.incomplete_details?.reason] || ''
        : ''
  }
}
function closeStream() {
  if (result.stop_reason === 'max_tokens' && [...blocks.values()].some((b) => b.type === 'tool_use'))
    result.stop_reason = 'tool_use'
}
function receive(o, stream, label) {
  const type = o.type || label
  if (['response.completed', 'response.incomplete', 'response.done'].includes(type)) {
    done = true
    return complete(object(o.response), stream)
  }
  if (type === 'response.failed') return rejected(object(o.response?.error))
  if (type === 'error')
    return fail(
      (o.code ?? 'error') + ': ' + text(o.message),
      failure?.retry,
      failure?.missing || missingModel(o)
    )
  if (!stream) {
    if (o.status !== 'failed' && o.error)
      return fail(
        o.error.message || 'provider error: ' + JSON.stringify(o.error),
        false,
        missingModel(o.error)
      )
    return complete(o, false)
  }
  const i = Math.max(0, Math.min(1048576, number(o.output_index)))
  const p = itemAt(i)
  switch (type) {
    case 'response.created':
    case 'response.in_progress':
      result.id = o.response?.id || result.id
      result.model = o.response?.model || result.model
      break
    case 'response.output_text.delta':
    case 'response.refusal.delta':
    case 'response.reasoning_summary_text.delta':
    case 'response.reasoning_text.delta':
      started = true
      p.value += text(o.delta)
      emit(type.startsWith('response.reasoning') ? 'thinking' : 'text', text(o.delta))
      if (type === 'response.refusal.delta') result.stop_reason = 'refusal'
      break
    case 'response.reasoning_summary_part.done':
      p.value += '\n\n'
      break
    case 'response.output_item.added':
      p.kind = o.item?.type
      p.id = o.item?.call_id
      p.name = o.item?.name
      if (p.kind === 'function_call') startCall()
      break
    case 'response.output_item.done':
      commit(i, object(o.item), true)
      break
    case 'response.function_call_arguments.delta':
      p.args += text(o.delta)
      break
  }
}

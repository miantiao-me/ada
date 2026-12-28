function clean(value) {
  if (Array.isArray(value)) return value.map(clean)
  if (!value || typeof value !== 'object') return value
  for (const key of Object.keys(value)) {
    if (['$schema', '$id', '$comment'].includes(key)) delete value[key]
    else clean(value[key])
  }
  if (Array.isArray(value.required)) {
    value.required = value.required.filter(
      (name) => typeof name === 'string' && Object.hasOwn(value.properties || {}, name)
    )
    if (!value.required.length) delete value.required
  }
  return value
}
function inline(b) {
  return { inlineData: { mimeType: b.source.media_type, data: b.source.data } }
}
function encode(r) {
  const contents = [],
    calls = new Map()
  for (const m of r.Messages) {
    if (m.role === 'system') continue
    const parts = []
    for (const b of m.content) {
      const signature = b._same && (b._gemini_sig || b.signature)
      if (b.type === 'text' && b.text) {
        const part = { text: b.text }
        if (signature) part.thoughtSignature = signature
        parts.push(part)
      } else if (b.type === 'thinking' && signature)
        parts.push({ text: b.thinking, thought: true, thoughtSignature: signature })
      else if (b.type === 'tool_use') {
        const call = { name: b.name, args: b.input }
        if (b._same && b._gemini_id) call.id = b._gemini_id
        calls.set(b.id, call)
        parts.push({ functionCall: call, thoughtSignature: signature || 'skip_thought_signature_validator' })
      } else if (b.type === 'tool_result') {
        const { id, name } = calls.get(b.tool_use_id) || { name: 'tool' }
        parts.push(
          { functionResponse: { id, name, response: { [b.is_error ? 'error' : 'output']: b._text } } },
          ...b._media.map(inline)
        )
      } else if (b.source?.media_type && b.source.data) parts.push(inline(b))
    }
    if (parts.length) contents.push({ role: m.role === 'assistant' ? 'model' : m.role, parts })
  }
  const generationConfig = { maxOutputTokens: r.MaxTokens }
  if (r.AllowReasoning)
    generationConfig.thinkingConfig = r.EffortLevels
      ? { includeThoughts: true, thinkingLevel: r.Effort.replace(/[a-z]/g, (c) => c.toUpperCase()) }
      : { includeThoughts: true, thinkingBudget: -1 }
  const body = { systemInstruction: { parts: [{ text: r.System }] }, contents, generationConfig }
  if (r.Tools.length)
    body.tools = [
      {
        functionDeclarations: r.Tools.map((t) => ({
          name: t.name,
          description: t.description,
          parametersJsonSchema: clean(t.input_schema)
        }))
      }
    ]
  return {
    path: '/models/' + r.ModelPath + (r.Stream ? ':streamGenerateContent?alt=sse' : ':generateContent'),
    keyHeader: 'x-goog-api-key',
    body
  }
}
let calls = 0,
  reason
function receive(o) {
  if ('error' in o) return fail((o.error?.status ?? 'error') + ': ' + text(o.error?.message))
  identity(o.responseId, o.modelVersion)
  if (o.promptFeedback?.blockReason) {
    done = true
    result.stop_reason = 'refusal'
  }
  if ('usageMetadata' in o) {
    const u = object(o.usageMetadata)
    result.tokens_in = number(u.promptTokenCount)
    result.CacheRead = number(u.cachedContentTokenCount)
    result.tokens_out = number(u.candidatesTokenCount) + number(u.thoughtsTokenCount)
  }
  for (const candidate of list(o.candidates)) {
    for (const part of list(candidate.content?.parts)) {
      let i = blocks.size,
        b
      if ('functionCall' in part) {
        const call = object(part.functionCall),
          name = text(call.name)
        startCall()
        calls++
        b = tool(i, call.id || 'call_' + name + '_' + calls, name, '', call.args)
        if (call.id) b._gemini_id = call.id
      } else {
        const kind = part.thought ? 'thinking' : 'text'
        if (blocks.get(i - 1)?.type === kind) i--
        if (!blocks.has(i)) blocks.set(i, { type: kind, [kind]: '' })
        b = blocks.get(i)
        if ('text' in part) started = true
        append(i, kind, text(part.text))
      }
      if (part.thoughtSignature) b._gemini_sig = part.thoughtSignature
    }
    if (candidate.finishReason) {
      reason = candidate.finishReason
      done = true
    }
  }
}
function closeStream() {
  for (const [i, b] of blocks)
    if (b.type !== 'tool_use' && !b.text && !b.thinking && !b._gemini_sig) blocks.delete(i)
  if (result.stop_reason === 'refusal') return
  if (reason === 'MAX_TOKENS') result.stop_reason = 'max_tokens'
  if (['SAFETY', 'RECITATION', 'PROHIBITED_CONTENT', 'BLOCKLIST', 'SPII'].includes(reason))
    result.stop_reason = 'refusal'
  if (reason === 'MALFORMED_FUNCTION_CALL') fail('the model produced a malformed function call')
}

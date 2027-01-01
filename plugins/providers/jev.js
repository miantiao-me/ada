// A decision endpoint can answer multiple named choice questions in one call.
function encode(r) {
  const model = r.ModelRef === 'typesafeai/jev' ? 'jev-latest' : r.Model
  let path = r.API === 'typesafe-system-one' ? '/systemone' : '/decisions'
  if (r.API === 'system-one') {
    const base = r.BaseURL || ''
    if (base.endsWith('/ai/run/@cf/cloudflare')) path = '/' + r.ModelPath
    else if (base.includes('/ai/run/') || base.endsWith('/systemone')) path = ''
    else path = base.endsWith('/v1') ? '/systemone' : '/v1/systemone'
  }
  return { path, body: { ...r.Decision, model } }
}
function receive(o) {
  if ('success' in o || 'result' in o) {
    if (o.success !== true || o.error || o.errors?.length) return fail('invalid decision response')
    o = object(o.result)
  }
  if (o.error || o.errors?.length || !Object.keys(object(o.answers)).length) return fail('invalid decision response')
  const answers = Object.create(null)
  for (const [name, answer] of Object.entries(o.answers)) {
    if (!text(answer?.choice) || (answer.type !== undefined && answer.type !== 'choice'))
      return fail('invalid decision response')
    answers[name] = answer.choice
  }
  identity(o.id, o.model)
  result.answers = answers
  result.tokens_in = number(o.usage?.input_tokens)
  result.tokens_out = number(o.usage?.output_tokens)
  result.Cost = o.usage?.cost || 0
  done = true
}

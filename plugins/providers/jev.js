// A decision endpoint can answer multiple named choice questions in one call.
function encode(r) {
  const model = r.ModelRef === 'typesafeai/jev' ? 'jev-latest' : r.Model
  const path = r.API === 'typesafe-system-one' ? '/systemone' : '/decisions'
  return { path, body: { ...r.Decision, model } }
}
function receive(o) {
  if (o.error || !o.answers || !Object.keys(o.answers).length) return fail('invalid decision response')
  const answers = Object.create(null)
  for (const [name, answer] of Object.entries(o.answers)) {
    if (answer?.type !== 'choice' || !text(answer.choice)) return fail('invalid decision response')
    answers[name] = answer.choice
  }
  result.answers = answers
  result.tokens_in = number(o.usage?.input_tokens)
  result.tokens_out = number(o.usage?.output_tokens)
  result.Cost = o.usage?.cost || 0
  done = true
}

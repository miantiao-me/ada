function customize(r, body, headers) {
  headers['OpenAI-Beta'] = 'responses=experimental'
  if (r.CacheKey) headers.session_id = r.CacheKey
}

function catalog(data) {
  return data.models
}

function model(row, { images, pdf }, levels) {
  if (typeof row.visibility === 'string' && row.visibility !== 'list') return
  const id = text(row.slug)
  return { id, spec: {
    name: text(row.display_name) || id,
    context: integer(row.context_window, 272000),
    max_output: 128000,
    efforts: list(row.supported_reasoning_levels).map(level => level?.effort).filter(e => levels.includes(e)),
    images, pdf: images || pdf, temperature: false
  } }
}

function usage(data) {
  const rate = data.rate_limit
  const windows = []
  for (const [key, label] of [['primary_window', 'short window'], ['secondary_window', 'weekly']]) {
    const w = rate?.[key]
    if (!w) continue
    windows.push({ label, seconds: integer(w.limit_window_seconds),
      used: Math.min(100, Math.max(0, integer(w.used_percent))), reset: integer(w.reset_after_seconds) })
  }
  const balance = text(data.credits?.balance)
  let credits
  if (data.credits?.unlimited) credits = 'unlimited'
  else if (/^[0-9]{1,32}(\.[0-9]+)?$/.test(balance)) {
    const [units, fraction = ''] = balance.split('.')
    credits = String(BigInt(units) + (fraction[0] >= '5' ? 1n : 0n))
  }
  return { plan: typeof data.plan_type === 'string' ? data.plan_type : undefined,
    windows, reached: rate?.limit_reached === true, credits }
}

function customize(r, body, headers) {
  delete body.prompt_cache_key
  if (!r.EffortLevels) delete body.reasoning
  headers['x-grok-model-override'] = r.Model
  if (r.CacheKey) headers['x-grok-conv-id'] = r.CacheKey
}

function catalog(data) {
  return data.data
}

function model(row, media) {
  const id = text(row.id)
  return { id, spec: {
    name: text(row.name) || text(row.display_name) || id,
    context: integer(row.context_window) || integer(row.context_length) || integer(row.max_context_length) || 256000,
    max_output: integer(row.max_output_tokens) || 64000,
    reasoning: true, ...media
  } }
}

function usage(data) {
  const cfg = data.config
  if (!cfg) return {}
  const used = cfg.creditUsagePercent
  const period = cfg.currentPeriod
  const label = { USAGE_PERIOD_TYPE_WEEKLY: 'weekly', USAGE_PERIOD_TYPE_MONTHLY: 'monthly' }[period?.type]
  if (!Number.isFinite(used) || used < 0 || used > 100) return {}
  const end = text(period?.end)
  return { plan: text(data.subscription_tier) || undefined,
    windows: [{ label: label || 'current', used, end }], reached: used === 100 }
}

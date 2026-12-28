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

// Older plans expose cents. An empty protobuf wrapper represents zero.
function cents(entry) {
  if (!entry || typeof entry !== 'object' || Array.isArray(entry)) return
  const n = entry.val
  if (n === undefined && !Object.keys(entry).length) return 0n
  if ((Number.isSafeInteger(n) && n >= 0) || /^[0-9]{1,19}$/.test(text(n))) return BigInt(n)
}

function usage(data) {
  const cfg = data.config
  if (!cfg) return {}
  let used = cfg.creditUsagePercent
  const period = cfg.currentPeriod
  let label = { USAGE_PERIOD_TYPE_WEEKLY: 'weekly', USAGE_PERIOD_TYPE_MONTHLY: 'monthly' }[period?.type]
  if (used == null) {
    const limit = cents(cfg.monthlyLimit), spent = cents(cfg.used)
    if (!limit || spent === undefined) return {}
    used = Number((spent * 10000n + limit / 2n) / limit) / 100
    label ||= 'monthly'
  }
  if (!Number.isFinite(used) || used < 0 || used > 100) return {}
  const end = text(period?.end) || text(cfg.billingPeriodEnd)
  return { plan: text(data.subscription_tier) || undefined,
    windows: [{ label: label || 'current', used, end }], reached: used === 100 }
}

function catalog(data) {
  return data.data
}

// OpenRouter-compatible prices are decimal dollars per token. Shift the decimal
// point before converting to the catalog's per-million rate.
function rate(price) {
  const match = /^(\d+)(?:\.(\d+))?$/.exec(String(price))
  if (!match) return
  const fraction = (match[2] || '').padEnd(6, '0')
  return Number(match[1] + fraction.slice(0, 6) + '.' + fraction.slice(6))
}

function model(row, media) {
  const id = text(row.id)
  if (!id || /[\s\x00-\x1f\x7f]/.test(id) || (row.kind && row.kind !== 'chat')) return
  const efforts = list(row.reasoning_levels ?? row.supported_reasoning_levels)
    .map(level => text(level?.effort ?? level)).filter(Boolean)
  const price = row.pricing
  return { id, spec: {
    name: text(row.display_name) || text(row.name) || id,
    context: integer(row.context_window) || integer(row.context_length) || undefined,
    max_output: integer(row.max_output_tokens) || integer(row.max_tokens) || undefined,
    reasoning: row.reasoning === true || efforts.length > 0,
    efforts: efforts.length ? efforts : undefined,
    no_tools: row.tool_call === false || undefined, ...media,
    cost: price && {
      input: rate(price.prompt), output: rate(price.completion),
      cache_read: rate(price.input_cache_read), cache_write: rate(price.input_cache_write)
    }
  } }
}

function quotaWindow(w) {
  if (w.notReadSince) return 'unavailable'
  if (w.unlimited) return 'unlimited'
  if (w.balanceText || w.balance != null)
    return 'balance ' + (w.balanceText || [w.balance, w.unit].filter(v => v != null).join(' '))
  if (w.text) return w.display
  const share = w.remaining != null ? w.remaining + '% left' : w.used != null ? w.used + '% used' : ''
  return [share, w.display].filter(Boolean).join(' ')
}

function usage({ usage: today, quotas, limit, unavailable }) {
  const lines = []
  if (today?.calls != null) {
    const totals = [today.calls + ' calls']
    for (const [key, label] of Object.entries({ input: 'in', output: 'out', cache_read: 'cache read', cache_write: 'cache write', errors: 'errors' })) {
      if (today[key] != null) totals.push(today[key] + ' ' + label)
    }
    if (today.cost != null) totals.push('$' + today.cost)
    if (today.unpriced) totals.push(today.unpriced + ' unpriced')
    lines.push('Gateway today · ' + totals.join(' · '))
  }
  for (const cap of list(limit?.limits ?? (limit?.limit && [limit.limit]))) {
    const left = []
    if (cap?.costLimit && cap.costLeft != null) left.push('$' + cap.costLeft + ' of $' + cap.costLimit + ' left')
    if (cap?.tokenLimit && cap.tokensLeft != null) left.push(cap.tokensLeft + ' of ' + cap.tokenLimit + ' tokens left')
    if (left.length) lines.push(['Key budget', cap.period, ...left, cap.reset && 'resets ' + cap.reset].filter(Boolean).join(' · '))
  }
  if (limit?.limited === false) lines.push('Key budget · no cap')
  for (const account of list(quotas?.data)) {
    if (!account) continue
    const label = [account.name || account.provider, account.alias || account.user, account.plan].filter(Boolean).join(' ')
    const details = []
    if (account.balance) details.push('balance ' + account.balance)
    if (account.sharedBalance) details.push('shared with ' + account.sharedBalance)
    for (const w of list(account.windows)) {
      if (!w) continue
      details.push([w.name, quotaWindow(w), w.resetsAt && 'resets ' + w.resetsAt].filter(Boolean).join(' '))
    }
    if (account.until) details.push('plan until ' + account.until)
    if (!details.length || account.error || account.readError) details.push('quota unavailable')
    if (account.asOf) details.push('as of ' + account.asOf)
    lines.push([label, ...details].filter(Boolean).join(' · '))
  }
  if (list(unavailable).length) lines.push('Unavailable · ' + unavailable.join(', '))
  return { lines }
}

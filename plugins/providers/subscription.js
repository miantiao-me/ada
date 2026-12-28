const text = (value) => typeof value === 'string' ? value : ''
const list = (value) => Array.isArray(value) ? value : []
const integer = (value, fallback = 0) => Number.isSafeInteger(value) ? value : fallback

function invoke(op, raw) {
  const data = JSON.parse(raw)
  if (op === 'usage') return JSON.stringify(usage(data))
  const models = Object.create(null)
  for (const row of list(catalog(data.response))) {
    if (!row || typeof row !== 'object') continue
    const types = list(row.input_modalities ?? row.modalities?.input ?? row.modalities).map(text)
    const images = types.some(t => t.startsWith('image'))
    const pdf = types.includes('pdf') || types.includes('application/pdf')
    const audio = types.some(t => t.startsWith('audio'))
    const entry = model(row, { images, pdf, audio }, data.efforts)
    if (entry?.id) models[entry.id] = entry.spec
  }
  return JSON.stringify(models)
}

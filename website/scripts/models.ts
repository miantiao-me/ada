// Builds ada's model catalog, served at /v1/models.json,
// from models.dev's v2 catalog (https://models.dev/experimental/v2.0/api.json).
//
// The catalog has the shape of `providers` in ada's config.json, so ada reads
// both with one parser:
//
//   {"<provider>": {"name", "api", "base_url", "env": [...], "models": {
//     "<model>": {"name", "context", "max_output", "reasoning", "efforts": [...],
//                 "temperature": false, "images": true,
//                 "cost": {"input", "output", "cache_read", "cache_write"},
//                 "fast": {"tier": "fast" | "priority", "factor": n},
//                 "api", "base_url"}}}}
//
// `api` is the wire protocol ada speaks (anthropic-messages, openai-responses,
// openai-completions, google-generative-ai); a model carries `api` and
// `base_url` only where they differ from its provider's (gateways serving
// Claude over the Messages API). `fast` is the model's faster service tier on
// this provider and its price over the standard one: on the Messages API ada
// asks for "fast" with `speed`, elsewhere with `service_tier`.
//
// Left out: deprecated models, models that don't chat, APIs ada doesn't speak
// and endpoints that need account-specific URLs (`${AZURE_RESOURCE_NAME}`;
// configure those in config.json).
//
// Usage: node scripts/models.ts [out.json]   (default public/v1/models.json)

import { mkdirSync, writeFileSync } from "node:fs"
import { dirname, resolve } from "node:path"
import { type } from "arktype"

const SOURCE = "https://models.dev/experimental/v2.0/api.json"

// ArkType's string index signatures also accept arrays. JSON maps must be objects.
const record = type("object").narrow((v, ctx) => !Array.isArray(v) || ctx.mustBe("a JSON object"))
const price = type({
  "price?": "number",
  "cache?": type({
    "read?": "number",
    "write?": type("number").or(record.and({ "[string]": "number" })),
  }).and(record),
}).and(record)
const multiplier = type({
  when: record.and({ "service_tier?": { equals: "string" } }),
  // Split input/output factors and non-text modalities don't define a single text price.
  factor: type("number").or(record.and({ "text?": type("number").or(record) })),
})
const sourceModel = type({
  name: "string",
  "type?": "string",
  "status?": "string",
  api: record.and({ "[string]": { base_url: "string" } }),
  "recommended_api?": "string",
  "limit?": record.and({ "context?": "number", "output?": "number" }),
  "modalities?": record.and({ "input?": "string[]" }),
  "capabilities?": record.and({
    "reasoning?": record.and({ "supported?": "boolean", "effort?": "string[]" }),
    "service_tier?": "string[]",
    "temperature?": "boolean",
  }),
  "cost?": record.and({
    "text?": record.and({ "input?": price, "output?": price }),
    "multipliers?": multiplier.array(),
  }),
})
const sourceCatalog = record.and({
  "[string]": { name: "string", "env?": "string[]", models: record.and({ "[string]": sourceModel }) },
})
type Model = typeof sourceModel.infer

/** models.dev API kinds → ada's wire protocols, most preferred first: a
 * model's native API over chat completions. */
const APIS: Record<string, string> = {
  messages: "anthropic-messages",
  responses: "openai-responses",
  "generate-content": "google-generative-ai",
  "chat-completions": "openai-completions",
}

/** The API ada uses for a model: models.dev's recommendation when ada speaks it
 * (Gemini's recommended Interactions API it doesn't: then the most native). */
function pickApi(m: Model) {
  const usable = Object.keys(APIS).filter((k) => {
    const url = m.api[k]?.base_url
    return url && !url.includes("${")
  })
  const k = m.recommended_api && usable.includes(m.recommended_api) ? m.recommended_api : usable[0]
  if (!k) return undefined
  return { api: APIS[k], base_url: m.api[k].base_url.replace(/\/+$/, "") }
}

/** The tier ada's fast mode means: "fast", or else "priority". */
function fastTier(tiers: string[] = []) {
  return tiers.includes("fast") ? "fast" : tiers.includes("priority") ? "priority" : undefined
}

/** The text price multiplier for a tier, when models.dev lists a plain one. */
function tierFactor(cost: Model["cost"], tier: string) {
  for (const { when, factor } of cost?.multipliers ?? []) {
    if (Object.keys(when).length !== 1 || when.service_tier?.equals !== tier) continue
    const f = typeof factor === "number" ? factor : factor.text
    if (typeof f === "number" && f > 0) return f
  }
}

/** USD per million tokens, from the standard (short-context) text prices. */
function cost(c: Model["cost"]) {
  const text = c?.text
  if (!text) return undefined
  const write = text.input?.cache?.write
  const prices = {
    input: text.input?.price,
    output: text.output?.price,
    cache_read: text.input?.cache?.read,
    // per cache lifetime ({"5m": 5, "1h": 8}): the shortest is listed first
    cache_write: typeof write === "object" ? Object.values(write)[0] : write,
  }
  return Object.values(prices).some(x => x !== undefined) ? prices : undefined
}

function model(m: Model, api: ReturnType<typeof pickApi>) {
  const caps = m.capabilities ?? {}
  const efforts = caps.reasoning?.effort
  const tier = fastTier(caps.service_tier)
  const input = m.modalities?.input ?? []
  return {
    name: m.name,
    context: m.limit?.context,
    max_output: m.limit?.output,
    reasoning: caps.reasoning?.supported || undefined,
    efforts: efforts?.length ? efforts : undefined,
    temperature: caps.temperature === false ? false : undefined,
    images: input.some(x => x.startsWith("image")) || undefined,
    pdf: input.some(x => x === "application/pdf" || x === "pdf") || undefined,
    audio: input.some(x => x.startsWith("audio")) || undefined,
    cost: cost(m.cost),
    fast: tier ? { tier, factor: tierFactor(m.cost, tier) } : undefined,
    ...api,
  }
}

export async function downloadCatalog(url = SOURCE, { timeout = 30_000, maxBytes = 64 << 20 } = {}) {
  const res = await fetch(url, {
    headers: { "user-agent": "ada-catalog-build" },
    signal: AbortSignal.timeout(timeout),
  })
  if (!res.ok || !res.body) {
    await res.body?.cancel()
    throw new Error(`${url}: HTTP ${res.status}`)
  }
  // Count decoded bytes even for compressed or chunked responses without a length.
  let size = 0
  const chunks: Uint8Array[] = []
  for await (const chunk of res.body) {
    size += chunk.byteLength
    if (size > maxBytes) throw new Error(`${url}: catalog exceeds ${maxBytes} bytes`)
    chunks.push(chunk)
  }
  return JSON.parse(new TextDecoder().decode(Buffer.concat(chunks, size))) as unknown
}

function provider(p: typeof sourceCatalog.infer[string]) {
  const kept = []
  const counts = new Map<string, number>()
  let maxCount = 0
  for (const [id, m] of Object.entries(p.models)) {
    if (m.status === "deprecated" || (m.type && m.type !== "chat")) continue
    const endpoint = pickApi(m)
    if (!endpoint) continue
    const key = `${endpoint.api} ${endpoint.base_url}`
    const count = (counts.get(key) ?? 0) + 1
    counts.set(key, count)
    maxCount = Math.max(maxCount, count)
    kept.push({ id, m, endpoint, key })
  }
  // Resolve ties in source order, even when a later endpoint reached the count first.
  const common = kept.find(({ key }) => counts.get(key) === maxCount)
  if (!common) return
  const models: Record<string, ReturnType<typeof model>> = Object.create(null)
  for (const { id, m, endpoint, key } of kept) {
    models[id] = model(m, key === common.key ? undefined : endpoint)
  }
  return { name: p.name, ...common.endpoint, env: p.env?.length ? p.env : undefined, models }
}

export function buildCatalog(input: unknown) {
  const source = sourceCatalog.assert(input)
  const catalog: Record<string, NonNullable<ReturnType<typeof provider>>> = Object.create(null)
  let models = 0
  let fast = 0
  for (const [id, p] of Object.entries(source)) {
    const entry = provider(p)
    if (!entry) continue
    catalog[id] = entry
    for (const m of Object.values(entry.models)) {
      models++
      if (m.fast) fast++
    }
  }
  return { catalog, models, fast }
}

// Node 24.0 and 24.1 lack import.meta.main.
if (import.meta.main ?? (process.argv[1] === import.meta.filename)) {
  const out = resolve(process.argv[2] ?? "public/v1/models.json")
  const { catalog, models, fast } = buildCatalog(await downloadCatalog())
  const text = JSON.stringify(catalog)
  mkdirSync(dirname(out), { recursive: true })
  writeFileSync(out, text)
  console.log(`${out}: ${Object.keys(catalog).length} providers, ${models} models (${fast} with fast mode), ${(text.length / 1e6).toFixed(1)} MB`)
}

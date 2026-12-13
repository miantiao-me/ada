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

const SOURCE = "https://models.dev/experimental/v2.0/api.json"
const out = resolve(process.argv[2] ?? "public/v1/models.json")

type Json = Record<string, any>

/** models.dev API kinds → ada's wire protocols, most preferred first: a
 * model's native API over chat completions. */
const APIS: Record<string, string> = {
  messages: "anthropic-messages",
  responses: "openai-responses",
  "generate-content": "google-generative-ai",
  "chat-completions": "openai-completions",
}

const num = (x: unknown) => (typeof x === "number" && Number.isFinite(x) ? x : undefined)

/** The API ada uses for a model: models.dev's recommendation when ada speaks it
 * (Gemini's recommended Interactions API it doesn't: then the most native). */
function pickApi(m: Json): { api: string; base_url: string } | undefined {
  const usable = Object.keys(APIS).filter((k) => {
    const url = m.api?.[k]?.base_url
    return typeof url === "string" && url && !url.includes("${")
  })
  const k = usable.includes(m.recommended_api) ? m.recommended_api : usable[0]
  if (!k) return undefined
  return { api: APIS[k], base_url: m.api[k].base_url.replace(/\/+$/, "") }
}

/** The tier ada's fast mode means: "fast", or else "priority". */
function fastTier(tiers: unknown): string | undefined {
  if (!Array.isArray(tiers)) return undefined
  return tiers.includes("fast") ? "fast" : tiers.includes("priority") ? "priority" : undefined
}

/** The text price multiplier for a tier, when models.dev lists a plain one. */
function tierFactor(cost: Json | undefined, tier: string): number | undefined {
  for (const m of cost?.multipliers ?? []) {
    const when = m?.when ?? {}
    if (Object.keys(when).length !== 1 || when.service_tier?.equals !== tier) continue
    const f = num(m.factor) ?? num(m.factor?.text)
    if (f && f > 0) return f
  }
}

/** USD per million tokens, from the standard (short-context) text prices. */
function cost(c: Json | undefined): Json | undefined {
  const text = c?.text
  if (!text) return undefined
  const write = text.input?.cache?.write
  const r: Json = {
    input: num(text.input?.price),
    output: num(text.output?.price),
    cache_read: num(text.input?.cache?.read),
    // per cache lifetime ({"5m": 5, "1h": 8}): the shortest is listed first
    cache_write: num(write) ?? (write && typeof write === "object" ? num(Object.values(write)[0]) : undefined),
  }
  return prune(r)
}

function prune(o: Json): Json | undefined {
  for (const k of Object.keys(o)) if (o[k] === undefined) delete o[k]
  return Object.keys(o).length ? o : undefined
}

function model(m: Json, api: { api: string; base_url: string }): Json {
  const caps = m.capabilities ?? {}
  const efforts = Array.isArray(caps.reasoning?.effort) ? caps.reasoning.effort.filter((e: unknown) => typeof e === "string") : []
  const tier = fastTier(caps.service_tier)
  const factor = tier ? tierFactor(m.cost, tier) : undefined
  const input = Array.isArray(m.modalities?.input) ? m.modalities.input : []
  return prune({
    name: m.name,
    context: num(m.limit?.context),
    max_output: num(m.limit?.output),
    reasoning: caps.reasoning?.supported ? true : undefined,
    efforts: efforts.length ? efforts : undefined,
    temperature: caps.temperature === false ? false : undefined,
    images: input.some((x: unknown) => typeof x === "string" && x.startsWith("image")) || undefined,
    pdf: input.some((x: unknown) => x === "application/pdf" || x === "pdf") || undefined,
    audio: input.some((x: unknown) => typeof x === "string" && x.startsWith("audio")) || undefined,
    cost: cost(m.cost),
    fast: tier ? prune({ tier, factor }) : undefined,
    ...api,
  })!
}

const res = await fetch(SOURCE, { headers: { "user-agent": "ada-catalog-build" } })
if (!res.ok) throw new Error(`${SOURCE}: HTTP ${res.status}`)
const source = (await res.json()) as Json

const catalog: Json = {}
let models = 0
let fast = 0
for (const [pid, p] of Object.entries<Json>(source)) {
  const kept: Json = {}
  for (const [mid, m] of Object.entries<Json>(p.models ?? {})) {
    if (m.status === "deprecated" || (m.type && m.type !== "chat")) continue
    const api = pickApi(m)
    if (!api) continue
    kept[mid] = model(m, api)
  }
  const entries = Object.values<Json>(kept)
  if (!entries.length) continue
  // the provider's endpoint: the one most of its models use
  const counts = new Map<string, number>()
  for (const m of entries) {
    const key = `${m.api} ${m.base_url}`
    counts.set(key, (counts.get(key) ?? 0) + 1)
  }
  const [top] = [...counts].sort((x, y) => y[1] - x[1])[0]
  const [api, base_url] = top.split(" ")
  for (const m of entries) {
    if (m.api === api && m.base_url === base_url) {
      delete m.api
      delete m.base_url
    }
    models++
    if (m.fast) fast++
  }
  catalog[pid] = prune({ name: p.name, api, base_url, env: p.env?.length ? p.env : undefined, models: kept })
}

mkdirSync(dirname(out), { recursive: true })
const text = JSON.stringify(catalog)
writeFileSync(out, text)
console.log(`${out}: ${Object.keys(catalog).length} providers, ${models} models (${fast} with fast mode), ${(text.length / 1e6).toFixed(1)} MB`)

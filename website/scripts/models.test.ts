import assert from "node:assert/strict"
import { once } from "node:events"
import { createServer } from "node:http"
import { test } from "node:test"
import { gzipSync } from "node:zlib"
import { buildCatalog, downloadCatalog } from "./models.ts"

const api = {
  messages: { base_url: "https://messages.example/" },
  responses: { base_url: "https://responses.example///" },
  "chat-completions": { base_url: "https://completions.example" },
}
const model = { name: "Chat", api }

test("catalog preserves protocol ranking, endpoint counts, tiers and standard text prices", () => {
  const when = { service_tier: { equals: "fast" } }
  const result = buildCatalog({ provider: {
    name: "Provider", env: ["KEY"], future: true,
    models: {
      recommended: {
        ...model, recommended_api: "responses", future: {},
        modalities: { input: ["image/png", "application/pdf", "audio"] },
        capabilities: { temperature: false, service_tier: ["priority", "fast"], reasoning: { supported: true, effort: ["low"] } },
        cost: {
          text: { input: { price: 1, cache: { read: 0, write: { "5m": 2, "1h": 4 } } }, output: { price: 5 } },
          multipliers: [
            { when: { ...when, length: {} }, factor: 10 }, { when, factor: 0 },
            { when, factor: { text: { input: 3, output: 5 } } }, { when, factor: { text: 2 } },
          ],
        },
      },
      native: { ...model, recommended_api: "unsupported" },
      fallback: { ...model, api: { ...api, messages: { base_url: "https://${ACCOUNT}.example" } } },
      hidden: { ...model, status: "deprecated" },
      embedding: { ...model, type: "embedding" },
      unsupported: { ...model, api: { unsupported: api.messages } },
    },
  } })
  assert.equal(result.models, 3)
  assert.equal(result.fast, 1)
  assert.deepEqual(JSON.parse(JSON.stringify(result.catalog)), { provider: {
    name: "Provider", env: ["KEY"], api: "openai-responses", base_url: "https://responses.example",
    models: {
      recommended: {
        name: "Chat", reasoning: true, efforts: ["low"], temperature: false, images: true, pdf: true, audio: true,
        fast: { tier: "fast", factor: 2 }, cost: { input: 1, output: 5, cache_read: 0, cache_write: 2 },
      },
      native: { name: "Chat", api: "anthropic-messages", base_url: "https://messages.example" },
      fallback: { name: "Chat" },
    },
  } })
})

test("tied endpoints use the first model and preserve the entire base URL", () => {
  const base_url = "https://gateway.example/tenant one"
  const first = { name: "First", api: { responses: { base_url } } }
  const { catalog } = buildCatalog({ ["__proto__"]: {
    name: "Gateway", models: { a: first, b: model, c: model, ["__proto__"]: first },
  } })
  const provider = catalog["__proto__"]
  assert.equal(Object.getPrototypeOf(catalog), null)
  assert.equal(Object.getPrototypeOf(provider.models), null)
  assert.equal(provider.api, "openai-responses")
  assert.equal(provider.base_url, base_url)
  assert.equal("api" in provider.models.a, false)
  assert.equal("base_url" in provider.models["__proto__"], false)
  assert.equal(provider.models.b.base_url, "https://messages.example")
})

test("catalog checks provider, model and pricing data before filtering", () => {
  for (const value of [null, [], { p: {} }, { p: { name: "P", models: [] } }]) {
    assert.throws(() => buildCatalog(value), /must be/)
  }
  for (const value of [
    { name: 1 }, { api: [] }, { api: { messages: { base_url: false } } },
    { limit: { context: "100" } }, { capabilities: { service_tier: "fast" } },
    { cost: { text: { input: { price: "free" } } } },
    { cost: { multipliers: [{ when: {}, factor: { text: "2" } }] } },
  ]) {
    const bad = { ...model, status: "deprecated", ...value }
    assert.throws(() => buildCatalog({ p: { name: "P", models: { bad } } }), /p\.models\.bad/)
  }
})

test("catalog download bounds decoded bytes and the time to read the body", async t => {
  const json = JSON.stringify({ name: "示例".repeat(128) })
  const server = createServer((req, res) => {
    if (req.url === "/stall") return res.flushHeaders()
    if (req.url === "/error") return res.writeHead(503).end()
    if (req.url === "/bom") return res.end("\uFEFF" + json)
    res.writeHead(200, { "content-encoding": "gzip" }).end(gzipSync(json))
  })
  server.listen(0, "127.0.0.1")
  await once(server, "listening")
  t.after(() => { server.close(); server.closeAllConnections() })
  const address = server.address()
  assert.ok(address && typeof address === "object")
  const url = `http://127.0.0.1:${address.port}`
  const maxBytes = Buffer.byteLength(json)
  assert.deepEqual(await downloadCatalog(url, { maxBytes }), JSON.parse(json))
  assert.deepEqual(await downloadCatalog(url + "/bom"), JSON.parse(json))
  await assert.rejects(downloadCatalog(url, { maxBytes: maxBytes - 1 }), /catalog exceeds/)
  await assert.rejects(downloadCatalog(url + "/error"), /HTTP 503/)
  await assert.rejects(downloadCatalog(url + "/stall", { timeout: 100 }), { name: "TimeoutError" })
})

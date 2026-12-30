register(
  'web_fetch',
  'Read a URL as full Markdown. Set article for the main story or raw for source HTML. Keep the same options and pass start to continue.',
  { url: 'string', start: 'integer', max_chars: 'integer', raw: 'boolean', article: 'boolean' },
  ['url'],
  { policy: 'web', preview: 'url' },
  ({ url, start, max_chars, raw, article }) => ({
    op: 'http.document',
    url,
    start,
    raw,
    article,
    max_chars: range(max_chars, 40000, 1000, 200000)
  }),
  true
)
register(
  'web_search',
  'Search the web for titles, URLs and snippets.',
  { query: 'string', max_results: 'integer', allowed_domains: 'array', blocked_domains: 'array' },
  ['query'],
  { policy: 'web', preview: 'query' },
  ({ query, max_results, allowed_domains, blocked_domains }) => {
    const domains = (value) => (Array.isArray(value) ? value.filter((d) => typeof d === 'string') : [])
    const allow = domains(allowed_domains)
    const sites = allow.map((d) => 'site:' + d).join(' OR ')
    const term = typeof query === 'string' ? query.replace(/^[ \t\r\n]+|[ \t\r\n]+$/g, '') : ''
    return {
      op: 'http.search',
      query: term,
      search_query: sites ? term + ' ' + sites : term,
      max_results: range(max_results, 8, 1, 20),
      allow,
      block: domains(blocked_domains)
    }
  },
  true
)

operations.set('http.results', ({ query, backend, hits, input }) => {
  const results = []
  for (const hit of hits) {
    const matches = (domain) => {
      const base = domain.toLowerCase().replace(/^\*\./, '').replace(/\.+$/, '')
      return base && (hit.host === base || hit.host.endsWith('.' + base))
    }
    if ((input.allow.length && !input.allow.some(matches)) || input.block.some(matches)) continue
    const snippet = hit.snippet ? '   ' + hit.snippet + '\n' : ''
    results.push('\n' + (results.length + 1) + '. ' + hit.title + '\n   ' + hit.link + '\n' + snippet)
    if (results.length === input.max_results) break
  }
  const label = 'for "' + query + '" (via ' + backend + ')'
  return results.length ? 'Results ' + label + ':\n' + results.join('') : 'No results ' + label
})

// The host binds the endpoint and credentials after this operation returns.
operations.set('http.query', ({ backend, query, escaped, limit }) => {
  switch (backend) {
    case 'searxng': return { path: '/search?q=' + escaped + '&format=json' }
    case 'brave': return { path: '?q=' + escaped + '&count=' + limit }
    case 'tavily': return { body: { query, max_results: limit } }
    case 'exa': return { body: { query, numResults: limit, contents: { text: { maxCharacters: 400 } } } }
    case 'duckduckgo': return { form: 'q=' + escaped + '&kl=wt-wt' }
    default: throw new Error('unknown search provider')
  }
})

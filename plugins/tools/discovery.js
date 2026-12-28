register(
  'tool_search',
  'Find and activate deferred tools, including web, history, plugin and MCP tools.',
  { query: 'string', limit: 'integer' },
  ['query'],
  { policy: 'read', summary: true, kind: 'search', preview: 'query' },
  ({ query, limit, describe }) => ({ op: 'tools.search', query, limit: range(limit, 8, 1, 25), describe })
)

function rank({ query, limit, candidates }) {
  const terms = query.split(/[ \t\r\n]+/).filter(Boolean)
  const hits = []
  for (const [index, { name, description }] of candidates.entries()) {
    let score = 0
    for (const term of terms) {
      if (name.includes(term)) score += 3
      if (description.includes(term)) score++
    }
    if (score || !terms.length) hits.push({ score, index })
  }
  return hits
    .sort((a, b) => b.score - a.score || a.index - b.index)
    .slice(0, limit)
    .map((hit) => hit.index)
}

operations.set('tools.rank', rank)

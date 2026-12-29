register(
  'tool_search',
  'Find and activate tools by keyword.',
  { query: 'string', limit: 'integer' },
  ['query'],
  { policy: 'read', summary: true, kind: 'search', context: 'discovery', preview: 'query' },
  ({ query, limit, describe }) => ({ op: 'tools.search', query, limit: range(limit, 8, 1, 25), describe })
)

function describe(tool, { hints }) {
  tool.description += discoveryHints(hints) + ' Use matches on the next model request.'
}

const aliases = new Map([
  ['history_search', ['历史', '历史记录', '会话历史', '对话记录']],
  ['wait_for', ['等待', '暂停']],
  ['web_search', ['网页', '搜索网页', '联网搜索', '网页搜索']],
  ['web_fetch', ['网页', '读取网页', '抓取网页']],
  ['bash_output', ['后台输出']],
  ['bash_kill', ['停止后台']],
  ['agent_message', ['联系父代理']]
])

function rank({ query, limit, candidates }) {
  const terms = query.split(/[ \t\r\n]+/).filter(Boolean)
  const hits = []
  for (const [index, { name, description }] of candidates.entries()) {
    const keywords = aliases.get(name)
    let score = 0
    for (const term of terms) {
      if (name.includes(term) || keywords?.includes(term)) score += 3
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

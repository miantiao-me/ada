const mcp = { key: 'mcp', field: 'server' }

register(
  'list_mcp_resources',
  'List resources available from one or all MCP servers.',
  { server: 'string' },
  [],
  mcp,
  ({ server }) => ({ op: 'mcp.list', server }),
  true
)
register(
  'read_mcp_resource',
  'Read an MCP resource by URI.',
  { server: 'string', uri: 'string' },
  ['server', 'uri'],
  mcp,
  ({ server, uri }) => ({ op: 'mcp.read', server, uri }),
  true
)

register(
  'codemode',
  'Run an async JavaScript function in isolation. Chain and filter calls with await tools.call(name, input).',
  { code: { type: 'string', description: 'body of an async function' } },
  ['code'],
  { files: 'workspace', kind: 'execute', context: 'isolate', preview: 'code' },
  ({ code }) => ({ op: 'js.evaluate', code })
)

function describe(tool, { memory, duration, discovery }) {
  if (discovery)
    tool.description +=
      ' Use await codemode.search(query, limit) for names and descriptions, then await codemode.describe(name) for input_schema. Search includes MCP and plugin tools. Both count as calls.'

  tool.description +=
    ' No fs/net access. Limit ' +
    memory +
    ' MB, ' +
    duration +
    ' including calls. Calls return text or MCP structured data. Filter in code. Errors throw. Returns console.log output and the return value.'
}

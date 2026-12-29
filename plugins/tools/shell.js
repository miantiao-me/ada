const shell = { preview: 'id', key: 'shell', field: 'id' }

register(
  'bash',
  'Run a shell command in the workspace. Returns combined stdout/stderr and exit code. Use write_paths for additional directories and run_in_background for servers. Inspect with bash_output and stop with bash_kill.',
  { command: 'string', write_paths: 'array', run_in_background: 'boolean', timeout_ms: 'integer' },
  ['command'],
  { files: 'workspace', policy: 'process', kind: 'execute', context: 'timeout', preview: 'command' },
  ({ command, write_paths, timeout_ms, run_in_background }, config) => ({
    op: 'process.start',
    command,
    write_paths,
    timeout_ms: run_in_background === true && timeout_ms == null ? 0 : range(timeout_ms, config.timeout, 1000, 1800000),
    run_in_background: run_in_background === true
  })
)
register(
  'bash_kill',
  'Stop a background shell and its child processes.',
  { id: 'string' },
  ['id'],
  { ...shell, summary: true },
  ({ id }) => ({ op: 'process.stop', id }),
  true
)
register(
  'bash_output',
  'Read new background output, optionally filtering lines by regular expression.',
  { id: 'string', filter: 'string' },
  ['id'],
  shell,
  ({ id, filter }) => ({ op: 'process.poll', id, filter }),
  true
)

function describe(tool, { timeout }) {
  tool.input_schema.properties.timeout_ms = {
    type: 'integer',
    description: 'ms (default ' + timeout + ', max 1800000). Background runs have no default deadline.'
  }
}

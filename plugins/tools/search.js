const search = { replay: 'safe', files: 'workspace', policy: 'read' }

register(
  'grep',
  'Search file contents by regex. Respects .gitignore and skips binary files.',
  {
    pattern: 'string',
    path: 'string',
    glob: 'string',
    type: 'string',
    output_mode: { type: 'string', enum: ['files_with_matches', 'content', 'count'] },
    case_insensitive: 'boolean',
    context: 'integer',
    multiline: 'boolean',
    head_limit: 'integer',
    offset: 'integer'
  },
  ['pattern'],
  { ...search, preview: 'custom' },
  (input) => ({ ...input, op: 'fs.search' })
)
register(
  'glob',
  'Find files by glob, newest first. ** spans directories. Respects .gitignore.',
  { pattern: 'string', path: 'string' },
  ['pattern'],
  { ...search, preview: 'pattern' },
  ({ path, pattern }) => ({ op: 'fs.list', path, pattern })
)

operations.set('preview', ({ pattern, path }) => {
  return (typeof pattern === 'string' ? pattern : '') + (typeof path === 'string' && path ? ' in ' + path : '')
})

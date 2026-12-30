const file = { replay: 'safe', kind: 'read', preview: 'path', files: 'read', policy: 'read', context: 'skills' }
const write = { writes: true, kind: 'edit', preview: 'path', files: 'write', summary: true }

register(
  'read',
  'Read numbered text lines, an image, PDF, audio file or directory. Use 1-based offset and limit for large files.',
  { path: 'string', offset: 'integer', limit: 'integer' },
  ['path'],
  file,
  ({ path, offset, limit, skill }) => ({ op: 'fs.read', path, offset, limit, skill })
)
register(
  'write',
  'Create or overwrite a file, creating parent directories.',
  { path: 'string', content: 'string' },
  ['path', 'content'],
  write,
  ({ path, content }) => ({ op: 'fs.write', path, content })
)
register(
  'edit',
  'Replace an exact string in a file. Read it first. Require a unique match unless replace_all is true.',
  { path: 'string', old_string: 'string', new_string: 'string', replace_all: 'boolean' },
  ['path', 'old_string', 'new_string'],
  write,
  ({ path, old_string, new_string, replace_all }) => ({
    op: 'fs.transform',
    path,
    old_string,
    new_string,
    replace_all
  })
)

function describe(tool) {
  tool.input_schema.properties.skill = { type: 'string', description: 'Load a listed skill by name at its SKILL.md path.' }
}

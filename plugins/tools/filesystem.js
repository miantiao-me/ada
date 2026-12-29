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

function edit({ before, path, old_string: old, new_string: replacement, replace_all }) {
  if (!old) return { error: 'old_string must not be empty (use write to create files)' }
  if (old === replacement) return { error: 'old_string and new_string are identical' }
  const first = before.indexOf(old)
  if (first < 0)
    return {
      error:
        'old_string not found in ' + path + '. Read the file and copy the exact text, including whitespace'
    }
  const parts = before.split(old)
  const count = parts.length - 1
  if (count > 1 && !replace_all)
    return {
      error:
        'old_string matches ' +
        count +
        ' places in ' +
        path +
        '; add surrounding context to make it unique or set replace_all'
    }
  const line = parts[0].split('\n').length
  return {
    content: parts.join(replacement),
    message:
      'Edited ' +
      path +
      ': ' +
      count +
      ' replacement' +
      (count > 1 ? 's' : '') +
      ' (first at line ' +
      line +
      ')'
  }
}

operations.set('fs.transform', edit)

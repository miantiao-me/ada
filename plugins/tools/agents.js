register(
  'agent',
  'Prefer fresh tasks with relevant files and goals. Fork only when parent history is needed. Use {to, task} or {to, stop: true} for follow-ups. Isolate parallel writers or use disjoint files.',
  {
    profile: 'string',
    task: 'string',
    description: 'string',
    background: 'boolean',
    to: 'string',
    stop: 'boolean',
    context: { type: 'string', enum: ['fresh', 'fork'] },
    isolation: { type: 'string', enum: ['none', 'worktree'] },
    effort: 'string',
    output_schema: 'object'
  },
  [],
  { files: 'workspace', kind: 'think', context: 'profiles', preview: 'custom', key: 'agent', field: 'to' },
  ({ profile = 'general', ...input }) => ({ ...input, op: 'agent.run', profile })
)

function describe(tool, { profiles, explicit, followup }) {
  if (followup) {
    const { to, task, stop } = tool.input_schema.properties
    tool.description = 'Send a follow-up task to an existing child or stop it.'
    tool.input_schema = { type: 'object', required: ['to'], properties: { to, task, stop } }
    return
  }
  if (explicit)
    tool.description += ' Only use this tool when the user explicitly asks for sub-agents or delegation.'
  tool.description += '\nProfiles:'
  for (const p of profiles)
    tool.description += profiles.length > 8 ? ' ' + p.name : '\n- ' + p.name + ': ' + p.description
  tool.input_schema.properties.profile = { type: 'string', enum: profiles.map((p) => p.name) }
}

operations.set('preview', ({ to, stop, profile, background, description, task }) => {
  if (typeof to === 'string' && to) return '→ ' + to + (stop === true ? ' (stop)' : '')
  const role = typeof profile === 'string' ? profile : 'general'
  const label = typeof description === 'string' && description ? description : typeof task === 'string' ? task : ''
  return role + (background === true ? ' (background)' : '') + ' · ' + label
})

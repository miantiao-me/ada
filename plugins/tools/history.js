register(
  'history_search',
  'Search the session branch, including messages before compaction. Pass query or event id and byte offset.',
  { query: 'string', id: 'string', offset: 'integer' },
  [],
  {replay: 'safe'},
  ({ query, id, offset }) => ({ op: 'history.query', query, id, offset }),
  true
)

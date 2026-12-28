register(
  'ask_user', 'Ask for missing information. Use options for choices or questions for a batch. Never request credentials or tool permissions.',
  {question:'string', options:{type:'array',items:{type:'string'}}, multiple:'boolean', recommended:'string',
   questions:{type:'array',items:{type:'object',properties:{question:{type:'string'},options:{type:'array',items:{type:'string'}},multiple:{type:'boolean'},recommended:{type:'string'}},required:['question']}}},
  [], {}, input => ({...input,op:'user.ask'})
)
register(
  'wait_for', 'Pause this saved task for a reply or an RFC3339 time. Call alone, without other tools.',
  {reason:'string',until:'string'}, ['reason'], {}, input => ({...input,op:'task.wait'}), true
)
register(
  'agent_message', 'Send progress or a question to the parent agent. Replies arrive as follow-up tasks.',
  {message:'string',question:'boolean'}, ['message'], {}, input => ({...input,op:'agent.message'}), true
)

const adapter = protocols[protocolName]
function encode(request) {
  if (request.Compaction && adapter.compact) {
    const plan = adapter.compact(request)
    if (plan) return plan
  }
  return adapter.encode(request)
}
function accept(event) {
  if (!event) return
  if (event.text) append(0,'text',event.text)
  if (event.thinking) append(-1,'thinking',event.thinking)
  if (event.call) {
    const c=event.call
    startCall()
    tool(blocks.size + 1,c.id,c.name,null,c.input)
  }
  if (event.error) fail(String(event.error),event.retry===true)
  if (event.done) done = true
  if (event.stop) result.stop_reason = event.stop
  if (event.usage) {
    result.tokens_in = number(event.usage.input)
    result.tokens_out = number(event.usage.output)
  }
}
function receive(data,stream,event) { accept(adapter.decode(data,{stream,event})) }
function closeStream(stream) { if (adapter.finish) accept(adapter.finish({stream})) }

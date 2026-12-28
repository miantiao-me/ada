export type Mode = "ask" | "auto" | "yolo" | "read-only"
export interface PermissionRequest {
  sessionId: string
  title: string
  description: string
  subject: { type: "command"; command: string; cwd: string } | { type: "tool_call"; toolCall: Tool }
}
export interface Tool {
  toolCallId: string
  status?: string
  title?: string
  name?: string
  rawInput?: unknown
  content?: unknown[]
}
export interface Usage {
  type: "usage"
  used: number
  size: number
  cost: { amount: number; currency: string }
}
export type AdaEvent =
  | { type: "text"; text: string }
  | { type: "tool"; tool: Tool }
  | Usage
  | { type: "done"; stopReason: string }
export interface TaskOptions {
  profile?: string
  schema?: Record<string, unknown>
  max_steps?: number
  max_tokens?: number
  max_tools?: number
  timeout_ms?: number
  budget_usd?: number
}
export type SubscriptionEvent =
  | { type: "task"; sessionId: string; state: "running" | "waiting_permission" | "waiting_input" | "waiting" | "completed" | "budget" | "cancelled" | "failed" }
  | { type: "update"; sessionId: string; update: { sessionUpdate: string; [key: string]: unknown } }
export interface HostTool {
  description: string
  inputSchema?: Record<string, unknown>
  execute(input: Record<string, unknown>, context: { sessionId: string; executionId: string; signal: AbortSignal }): unknown
}
export interface AdaOptions {
  tools?: Record<string, HostTool>
  workspaces?: string[]
  cwd?: string
  binary?: string
  env?: Record<string, string | undefined>
  save?: boolean
  model?: string
  mode?: Mode
  onQuestion?: (request: { sessionId: string; questions: { question: string; options?: string[]; recommended?: string; multiple?: boolean }[]; server?: string; elicitation?: unknown }, signal: AbortSignal) => Record<string, unknown> | Promise<Record<string, unknown>>
  onPermission?: (request: PermissionRequest) => boolean | Promise<boolean>
}
export interface SessionOptions { cwd?: string; model?: string }
export interface PromptOptions { signal?: AbortSignal; task?: TaskOptions }
export interface Session {
  readonly id: string
  readonly interrupted: boolean
  prompt(text: string, options?: PromptOptions): AsyncIterableIterator<AdaEvent>
  steer(text: string): Promise<string>
  interrupt(text: string): Promise<string>
  followUp(text: string): Promise<string>
  withdraw(messageId: string): Promise<void>
  inputStatus(messageId: string): Promise<string>
  fork(eventId?: string, summary?: boolean): Promise<Session>
  clone(): Promise<Session>
  recover(options?: PromptOptions): AsyncIterableIterator<AdaEvent>
  export(format?: "markdown" | "json" | "html"): Promise<string>
  cancel(): void
  close(): Promise<void>
}
export interface Ada {
  subscribe(listener: (event: SubscriptionEvent) => void): () => void
  createSession(options?: SessionOptions): Promise<Session>
  resumeSession(id: string, options?: Pick<SessionOptions, "model">): Promise<Session>
  listSessions(cwd?: string): Promise<{ sessionId: string; cwd: string; title: string; updatedAt: string }[]>
  run(prompt: string, options?: SessionOptions & PromptOptions): Promise<{
    sessionId: string; text: string; stopReason: string; usage?: Usage
  }>
  close(): Promise<void>
}
export function createAda(options?: AdaOptions): Ada

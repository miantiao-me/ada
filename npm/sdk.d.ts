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
export interface AdaOptions {
  cwd?: string
  binary?: string
  env?: Record<string, string | undefined>
  save?: boolean
  model?: string
  mode?: Mode
  onPermission?: (request: PermissionRequest) => boolean | Promise<boolean>
}
export interface SessionOptions { cwd?: string; model?: string }
export interface PromptOptions { signal?: AbortSignal }
export interface Session {
  readonly id: string
  readonly interrupted: boolean
  prompt(text: string, options?: PromptOptions): AsyncIterableIterator<AdaEvent>
  cancel(): void
  close(): Promise<void>
}
export interface Ada {
  createSession(options?: SessionOptions): Promise<Session>
  resumeSession(id: string, options?: Pick<SessionOptions, "model">): Promise<Session>
  listSessions(cwd?: string): Promise<{ sessionId: string; cwd: string; title: string; updatedAt: string }[]>
  run(prompt: string, options?: SessionOptions & PromptOptions): Promise<{
    sessionId: string; text: string; stopReason: string; usage?: Usage
  }>
  close(): Promise<void>
}
export function createAda(options?: AdaOptions): Ada

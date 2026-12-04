/**
 * Client for webhook triggers and chat widget keys (docs/integrations.md). Listing needs the viewer
 * role, creating, enabling, disabling and deleting the builder role. Every call
 * answers 503 when the platform has no PostgreSQL store.
 */
import { failure } from './builder'
import { apiFetch } from './sse'

export type TriggerAuthMode = 'hmac' | 'bearer' | 'standard_webhooks'
export type TriggerProtocol = 'raw' | 'cloudevents'

export interface Trigger {
  id: string
  namespace: string
  /** The agent a run is started for. Empty on a workflow trigger. */
  agent: string
  name: string
  /** "agent" (default) or "workflow". */
  targetKind?: 'agent' | 'workflow'
  /** For a workflow trigger: the template it starts and the parameter that receives the alert. */
  workflowTemplate?: string
  targetParam?: string
  authMode?: TriggerAuthMode
  protocol?: TriggerProtocol
  /** The vendor guide the setup screen showed: elastic, alertmanager, splunk, cloudevents, standard_webhooks, generic. */
  preset?: string
  /** The address to send to, when the installation knows its public URL. */
  hookPath?: string
  hookUrl?: string
  /** Requests refused for failing authentication, and why the latest was. */
  refusedCount?: number
  lastAuthError?: string
  lastAuthErrorAt?: string
  /** Dotted path of a JSON field used as the input; empty means the whole body. */
  inputPath: string
  rateLimitPerMin: number
  enabled: boolean
  createdBy: string
  createdAt: string
  lastFiredAt?: string
  fireCount: number
}

/** The answer to creating a trigger. The secret is in it and nowhere else, ever. */
export interface CreatedTrigger {
  trigger: Trigger
  secret: string
  hookPath: string
  hookUrl?: string
}

export interface TriggerInput {
  namespace: string
  /** An agent trigger names the agent; a workflow trigger names workflowTemplate instead. */
  agent?: string
  workflowTemplate?: string
  targetParam?: string
  name: string
  inputPath?: string
  rateLimitPerMin?: number
  authMode?: TriggerAuthMode
  protocol?: TriggerProtocol
  preset?: string
}

/** What "Send test event" started. */
export interface TestEventResult {
  namespace: string
  triggerId: string
  workflowName?: string
  runName?: string
}

const enc = encodeURIComponent
const JSON_HEADERS = { 'Content-Type': 'application/json' }

async function send<T>(url: string, method: string, body?: unknown): Promise<T> {
  const init: RequestInit = { method }
  if (body !== undefined) { init.headers = JSON_HEADERS; init.body = JSON.stringify(body) }
  const res = await apiFetch(url, init)
  if (!res.ok) throw await failure(res)
  if (res.status === 204) return undefined as T
  return res.json()
}

export async function listTriggers(namespace: string, agent: string): Promise<Trigger[]> {
  return (await send<Trigger[] | null>(`/api/triggers?namespace=${enc(namespace)}&agent=${enc(agent)}`, 'GET')) ?? []
}
export const createTrigger = (input: TriggerInput) => send<CreatedTrigger>('/api/triggers', 'POST', input)
export const setTriggerEnabled = (id: string, enabled: boolean) => send<Trigger>(`/api/triggers/${enc(id)}`, 'PATCH', { enabled })
export const deleteTrigger = (id: string) => send<void>(`/api/triggers/${enc(id)}`, 'DELETE')

/** Event sources: the triggers that start a workflow template. Without a template, all of them. */
export async function listEventSources(workflowTemplate = ''): Promise<Trigger[]> {
  const q = new URLSearchParams({ targetKind: 'workflow' })
  if (workflowTemplate) q.set('workflowTemplate', workflowTemplate)
  return (await send<Trigger[] | null>(`/api/triggers?${q.toString()}`, 'GET')) ?? []
}
/** Sends a sample alert, shaped like the source's vendor, through the whole path. */
export const testTrigger = (id: string) => send<TestEventResult>(`/api/triggers/${enc(id)}/test`, 'POST')

/** The full URL a sender posts to, on the host the UI is served from. */
export function hookUrl(hookPath: string, origin: string = window.location.origin): string {
  return `${origin}${hookPath}`
}

/** Where a source receives alerts: the configured public address, or the one being browsed. */
export function receiveUrl(t: { hookUrl?: string; hookPath?: string; id: string }): { url: string; isPublic: boolean } {
  if (t.hookUrl) return { url: t.hookUrl, isPublic: true }
  return { url: hookUrl(t.hookPath ?? `/hooks/${t.id}`), isPublic: false }
}

/** A readable sentence for a failed call, by status. */
export function describeTriggerError(e: unknown): string {
  if (!(e instanceof Error)) return String(e)
  const status = (e as { status?: number }).status
  switch (status) {
    case 403: return `You are not allowed to do this. Managing triggers and widget keys needs the builder role. ${e.message}`.trim()
    case 404: return 'That item or agent was not found. It may have been deleted, or it is in a workspace you cannot use.'
    case 409: return e.message || 'That conflicts with what is already saved.'
    case 422: return e.message || 'The sample alert does not fit this workflow.'
    case 503: return 'This needs the platform PostgreSQL store, which is not set up.'
    default: return e.message
  }
}

// ── Chat widget keys ────────────────────────────────────────────────────────

export interface WidgetKey {
  /** The public key in the embed snippet. It is not a secret. */
  id: string
  namespace: string
  agent: string
  name: string
  allowedOrigins: string[]
  rateLimitPerMin: number
  budgetUsdPerDay: number
  enabled: boolean
  createdBy: string
  createdAt: string
}

export interface WidgetKeyInput {
  namespace: string
  agent: string
  name: string
  allowedOrigins: string[]
  rateLimitPerMin?: number
  budgetUsdPerDay?: number
}

export interface WidgetKeyPatch {
  enabled?: boolean
  allowedOrigins?: string[]
  rateLimitPerMin?: number
  budgetUsdPerDay?: number
}

export async function listWidgetKeys(namespace: string, agent: string): Promise<WidgetKey[]> {
  return (await send<WidgetKey[] | null>(`/api/widget-keys?namespace=${enc(namespace)}&agent=${enc(agent)}`, 'GET')) ?? []
}
export const createWidgetKey = (input: WidgetKeyInput) => send<WidgetKey>('/api/widget-keys', 'POST', input)
export const updateWidgetKey = (id: string, patch: WidgetKeyPatch) => send<WidgetKey>(`/api/widget-keys/${enc(id)}`, 'PATCH', patch)
export const deleteWidgetKey = (id: string) => send<void>(`/api/widget-keys/${enc(id)}`, 'DELETE')

/** The snippet a page embeds: the script from this host, with the key. */
export function embedSnippet(keyId: string, origin: string = window.location.origin): string {
  return `<script src="${origin}/widget/v1.js" data-key="${keyId}" async></script>`
}

/** Splits a list typed one per line or comma separated into trimmed, non-empty origins. */
export function parseOrigins(text: string): string[] {
  return text.split(/[\s,]+/).map((o) => o.trim()).filter(Boolean)
}

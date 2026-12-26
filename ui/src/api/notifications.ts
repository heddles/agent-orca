/**
 * Client for per-tenant operational notification targets (Settings → Notifications).
 * Precedence: DB override (UI) → TenantConfig (Git) → legacy webhook fallback.
 * All endpoints require the admin role; mutations and test sends are audited.
 */
import { ApiError, failure } from './builder'
import type { NotificationChannel } from './schedules'
import { apiFetch } from './sse'

export type NoticeEvent = 'approvals' | 'workflows'
export type NoticeMode = 'off' | 'chat' | 'channel'
export type NoticeSource = 'override' | 'git' | 'legacy_webhook' | 'none'

export interface ChatTargetSpec {
  kind: string
  app: string
  channelID?: string
  channelName?: string
  userID?: string
  userName?: string
}

export interface NotificationTargetSpec {
  mode: NoticeMode
  chat?: ChatTargetSpec
  channel?: string
}

export interface NotificationTargetOverride extends NotificationTargetSpec {
  setBy: string
  setAt: string
}

export interface NotificationEventView {
  event: NoticeEvent
  activeSource: NoticeSource
  effective?: NotificationTargetSpec
  override?: NotificationTargetOverride
  git?: NotificationTargetSpec
  problem?: string
}

export interface NotificationTargetsView {
  approvals: NotificationEventView
  workflows: NotificationEventView
  channels: NotificationChannel[]
  legacyWebhookConfigured: boolean
  legacyWebhookActive: boolean
  databaseAvailable: boolean
}

export interface TestNotificationRequest {
  event: NoticeEvent
  mode?: NoticeMode
  chat?: ChatTargetSpec
  channel?: string
}

export interface TestNotificationResult {
  ok: boolean
  message?: string
  error?: string
}

async function send<T>(url: string, method = 'GET', body?: unknown): Promise<T> {
  const init: RequestInit = { method }
  if (body !== undefined) {
    init.headers = { 'Content-Type': 'application/json' }
    init.body = JSON.stringify(body)
  }
  const res = await apiFetch(url, init)
  if (!res.ok) throw await failure(res)
  return res.json()
}

export const getNotificationTargets = () =>
  send<NotificationTargetsView>('/api/notifications/targets')

export const saveNotificationTarget = (event: NoticeEvent, target: NotificationTargetSpec) =>
  send<NotificationTargetsView>(`/api/notifications/targets/${encodeURIComponent(event)}`, 'PUT', {
    event,
    mode: target.mode,
    ...(target.chat ? { chat: target.chat } : {}),
    ...(target.channel ? { channel: target.channel } : {}),
  })

export const resetNotificationTarget = (event: NoticeEvent) =>
  send<NotificationTargetsView>(`/api/notifications/targets/${encodeURIComponent(event)}`, 'DELETE')

export const testNotificationTarget = (req: TestNotificationRequest) =>
  send<TestNotificationResult>('/api/notifications/targets/test', 'POST', req)

export function describeNotificationError(e: unknown): string {
  if (e instanceof ApiError) {
    if (e.status === 403) return 'Only an administrator can view or change notification settings.'
    if (e.status === 503) return e.message || 'Notification overrides require PostgreSQL on the operator.'
    return e.message
  }
  return e instanceof Error ? e.message : String(e)
}

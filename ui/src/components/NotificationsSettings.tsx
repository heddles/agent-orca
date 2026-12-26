/**
 * NotificationsSettings — Settings → Notifications (administrators).
 *
 * Configures where per-tenant operational notices (Approvals and Workflow
 * completions) are delivered. Shows active source precedence:
 *   UI override (DB) → TenantConfig (Git) → Legacy webhook fallback
 *
 * Administrators can pick Off, a connected chat app (channel or direct message),
 * or an existing TenantConfig notification channel, send a live test notice,
 * or reset an override back to Git.
 */
import { useCallback, useEffect, useId, useState, type CSSProperties } from 'react'
import { listChatApps, type ChatApp } from '../api/chatApps'
import {
  describeNotificationError,
  getNotificationTargets,
  resetNotificationTarget,
  saveNotificationTarget,
  testNotificationTarget,
  type NoticeEvent,
  type NoticeMode,
  type NoticeSource,
  type NotificationEventView,
  type NotificationTargetSpec,
  type NotificationTargetsView,
  type TestNotificationResult,
} from '../api/notifications'
import type { NotificationChannel } from '../api/schedules'
import { canSee, useRoles } from '../lib/access'
import { DESIGN, ds } from '../lib/designSystem'
import { DSButton, DSChip } from '../lib/primitives'
import { useViewport } from '../lib/viewport'
import { Field, field } from './BuilderParts'
import {
  ChatTargetPicker,
  chatTargetProblem,
  describeChatTarget,
  type ChatTargetChoice,
} from './ChatTargetPicker'

interface EventDraft {
  mode: NoticeMode
  chat: ChatTargetChoice
  channel: string
}

const EMPTY_CHAT: ChatTargetChoice = {
  kind: 'slack',
  app: '',
  targetType: 'channel',
  channelID: '',
  channelName: '',
  userID: '',
  userName: '',
}

function draftFromView(ev: NotificationEventView): EventDraft {
  const src = ev.override ?? ev.effective ?? ev.git
  if (!src) {
    return { mode: 'off', chat: { ...EMPTY_CHAT }, channel: '' }
  }
  if (src.mode === 'chat' && src.chat) {
    const isDirect = Boolean(src.chat.userID)
    return {
      mode: 'chat',
      chat: {
        kind: src.chat.kind || 'slack',
        app: src.chat.app || '',
        targetType: isDirect ? 'direct' : 'channel',
        channelID: src.chat.channelID || '',
        channelName: src.chat.channelName || '',
        userID: src.chat.userID || '',
        userName: src.chat.userName || '',
      },
      channel: '',
    }
  }
  if (src.mode === 'channel') {
    return { mode: 'channel', chat: { ...EMPTY_CHAT }, channel: src.channel || '' }
  }
  return { mode: 'off', chat: { ...EMPTY_CHAT }, channel: '' }
}

function specFromDraft(d: EventDraft): NotificationTargetSpec {
  if (d.mode === 'off') return { mode: 'off' }
  if (d.mode === 'channel') return { mode: 'channel', channel: d.channel }
  return {
    mode: 'chat',
    chat: {
      kind: d.chat.kind || 'slack',
      app: d.chat.app.trim(),
      ...(d.chat.targetType === 'direct'
        ? {
            userID: d.chat.userID.trim(),
            ...(d.chat.userName ? { userName: d.chat.userName } : {}),
          }
        : {
            channelID: d.chat.channelID.trim(),
            ...(d.chat.channelName ? { channelName: d.chat.channelName } : {}),
          }),
    },
  }
}

function describeSpec(spec: NotificationTargetSpec | undefined): string {
  if (!spec || spec.mode === 'off') return 'Off'
  if (spec.mode === 'channel') return `notification channel "${spec.channel ?? ''}"`
  if (spec.mode === 'chat' && spec.chat) return describeChatTarget(spec.chat)
  return 'Not configured'
}

const SOURCE_META: Record<NoticeSource, { label: string; variant: 'info' | 'success' | 'warning' | 'neutral' }> = {
  override: { label: 'UI override', variant: 'info' },
  git: { label: 'TenantConfig (Git)', variant: 'success' },
  legacy_webhook: { label: 'Legacy webhook fallback', variant: 'warning' },
  none: { label: 'Not configured', variant: 'neutral' },
}

export function NotificationsSettings() {
  const { isPhone } = useViewport()
  const roles = useRoles()
  const [data, setData] = useState<NotificationTargetsView | null>(null)
  const [apps, setApps] = useState<ChatApp[] | null>(null)
  const [error, setError] = useState('')

  const load = useCallback(() => {
    getNotificationTargets()
      .then((view) => {
        setData(view)
        setError('')
      })
      .catch((e: unknown) => {
        setError(describeNotificationError(e))
      })
  }, [])

  useEffect(() => {
    load()
    let live = true
    listChatApps()
      .then((list) => { if (live) setApps(list) })
      .catch(() => { if (live) setApps([]) })
    return () => { live = false }
  }, [load])

  if (!canSee(roles, 'settings')) {
    return (
      <section aria-label="Notifications" style={isPhone ? { ...s.wrap, ...s.wrapPhone } : s.wrap}>
        <p role="alert" style={field.error}>
          Only an administrator can view or change notification settings.
        </p>
      </section>
    )
  }

  return (
    <section aria-label="Notifications" style={isPhone ? { ...s.wrap, ...s.wrapPhone } : s.wrap}>
      <p style={s.lead}>
        Choose where pending approval requests and workflow completion notices are sent for this tenant.
        Settings saved here override <code>TenantConfig</code> in Git without editing Git; use{' '}
        <strong>Reset to Git</strong> to go back to what Git says.
      </p>

      {data && !data.databaseAvailable && (
        <p role="note" style={s.warn}>
          PostgreSQL is not configured on the operator, so UI overrides cannot be saved. Values from{' '}
          <code>TenantConfig</code> and the legacy webhook fallback are still shown below.
        </p>
      )}

      {data && data.legacyWebhookActive && (
        <div role="note" style={s.infoBox}>
          <strong>Legacy webhook fallback is active</strong> (<code>APPROVALS_NOTIFY_WEBHOOK_URL</code>).
          Any event without a UI override or <code>TenantConfig</code> destination currently falls back to it.
        </div>
      )}

      {data && data.legacyWebhookConfigured && !data.legacyWebhookActive && (
        <div role="note" style={s.infoBox}>
          <code>APPROVALS_NOTIFY_WEBHOOK_URL</code> is set on the operator, but disabled for multi-tenant isolation.
          Configure a per-tenant destination below or in <code>TenantConfig</code>.
        </div>
      )}

      {error && <p role="alert" style={field.error}>{error}</p>}
      {data === null && !error && <p role="status" style={s.quiet}>Loading notification settings…</p>}

      {data && (
        <div style={s.sections}>
          <EventSection
            title="Approvals"
            description="Pending approval requests for egress, tools, budgets, workflows, and routing recommendations."
            securityNote="Approvals restricted to approverGroups must always be decided in the Agent Orca console; receiving a Slack notice does not grant approval authority."
            eventView={data.approvals}
            channels={data.channels}
            apps={apps}
            databaseAvailable={data.databaseAvailable}
            legacyWebhookActive={data.legacyWebhookActive}
            onUpdated={setData}
          />
          <EventSection
            title="Workflow completions"
            description="Completion summaries for AgentWorkflows annotated with agentorca.io/notify-on-completion: true."
            eventView={data.workflows}
            channels={data.channels}
            apps={apps}
            databaseAvailable={data.databaseAvailable}
            legacyWebhookActive={data.legacyWebhookActive}
            onUpdated={setData}
          />
        </div>
      )}
    </section>
  )
}

function EventSection({
  title,
  description,
  securityNote,
  eventView,
  channels,
  apps,
  databaseAvailable,
  legacyWebhookActive,
  onUpdated,
}: {
  title: string
  description: string
  securityNote?: string
  eventView: NotificationEventView
  channels: NotificationChannel[]
  apps: ChatApp[] | null
  databaseAvailable: boolean
  legacyWebhookActive: boolean
  onUpdated: (next: NotificationTargetsView) => void
}) {
  const { isPhone } = useViewport()
  const modeName = useId()
  const [draft, setDraft] = useState<EventDraft>(() => draftFromView(eventView))
  const [validationError, setValidationError] = useState('')
  const [saveStatus, setSaveStatus] = useState<{ kind: 'ok' | 'err'; text: string } | null>(null)
  const [testResult, setTestResult] = useState<TestNotificationResult | 'sending' | null>(null)
  const [busy, setBusy] = useState<'save' | 'reset' | null>(null)

  const syncKey = JSON.stringify({
    active: eventView.activeSource,
    override: eventView.override,
    git: eventView.git,
  })
  useEffect(() => {
    setDraft(draftFromView(eventView))
    setValidationError('')
  }, [syncKey]) // eslint-disable-line react-hooks/exhaustive-deps

  const sourceMeta = SOURCE_META[eventView.activeSource]
  const selectedApp = apps?.find((a) => a.name === draft.chat.app)

  const updateChat = useCallback((delta: Partial<ChatTargetChoice>) => {
    setValidationError('')
    setSaveStatus(null)
    setTestResult(null)
    setDraft((prev) => ({ ...prev, chat: { ...prev.chat, ...delta } }))
  }, [])

  const validateDraft = (requireDestination: boolean): string => {
    if (draft.mode === 'off') {
      return requireDestination ? 'Choose a destination before sending a test notice.' : ''
    }
    if (draft.mode === 'channel') {
      return draft.channel ? '' : 'Choose a TenantConfig notification channel.'
    }
    return chatTargetProblem(draft.chat, {
      allowDirect: true,
      allowDirectChannelID: true,
      appCanDirect: selectedApp ? selectedApp.canDirect : true,
    })
  }

  const handleSave = async (e: React.FormEvent) => {
    e.preventDefault()
    const problem = validateDraft(false)
    if (problem) {
      setValidationError(problem)
      return
    }
    setValidationError('')
    setSaveStatus(null)
    setBusy('save')
    try {
      const updated = await saveNotificationTarget(eventView.event, specFromDraft(draft))
      onUpdated(updated)
      setSaveStatus({ kind: 'ok', text: `${title} notification target saved.` })
    } catch (err) {
      setSaveStatus({ kind: 'err', text: describeNotificationError(err) })
    } finally {
      setBusy(null)
    }
  }

  const handleReset = async () => {
    setValidationError('')
    setSaveStatus(null)
    setTestResult(null)
    setBusy('reset')
    try {
      const updated = await resetNotificationTarget(eventView.event)
      onUpdated(updated)
      setSaveStatus({ kind: 'ok', text: `${title} reset to Git / default.` })
    } catch (err) {
      setSaveStatus({ kind: 'err', text: describeNotificationError(err) })
    } finally {
      setBusy(null)
    }
  }

  const handleTest = async () => {
    setSaveStatus(null)
    // If draft is off but legacy webhook is currently active (and no override set), test active effective fallback.
    const testingLegacyFallback =
      draft.mode === 'off' && eventView.activeSource === 'legacy_webhook' && legacyWebhookActive
    if (!testingLegacyFallback) {
      const problem = validateDraft(true)
      if (problem) {
        setValidationError(problem)
        return
      }
    }
    setValidationError('')
    setTestResult('sending')
    try {
      const payload = testingLegacyFallback
        ? { event: eventView.event }
        : { event: eventView.event, ...specFromDraft(draft) }
      const res = await testNotificationTarget(payload)
      setTestResult(res)
    } catch (err) {
      setTestResult({ ok: false, error: describeNotificationError(err) })
    }
  }

  const controlStyle: CSSProperties = isPhone
    ? { ...field.control, fontSize: 16, minHeight: 44 }
    : field.control

  const canTest = draft.mode !== 'off' || eventView.activeSource === 'legacy_webhook'

  return (
    <form
      aria-label={`${title} notifications`}
      onSubmit={handleSave}
      noValidate
      style={s.card}
    >
      <div style={s.cardHeader}>
        <div style={{ minWidth: 0 }}>
          <h3 style={s.cardTitle}>{title}</h3>
          <p style={s.quiet}>{description}</p>
        </div>
        <DSChip size="sm" dot variant={sourceMeta.variant} style={{ flexShrink: 0 }}>
          {sourceMeta.label}
        </DSChip>
      </div>

      <div style={s.statusBox}>
        <div>
          <strong>Active now:</strong>{' '}
          {eventView.activeSource === 'legacy_webhook'
            ? 'Legacy webhook fallback (APPROVALS_NOTIFY_WEBHOOK_URL)'
            : eventView.activeSource === 'none'
              ? 'Off (no destination configured)'
              : describeSpec(eventView.effective)}
        </div>
        {eventView.override && (
          <div style={s.quiet}>
            Overridden in UI by {eventView.override.setBy || 'an administrator'}
            {eventView.override.setAt ? ` on ${new Date(eventView.override.setAt).toLocaleString()}` : ''}.{' '}
            {eventView.git
              ? `TenantConfig (Git) says ${describeSpec(eventView.git)}.`
              : legacyWebhookActive
                ? 'Without this override, the legacy webhook fallback would be used.'
                : 'No destination is set in TenantConfig (Git).'}
          </div>
        )}
      </div>

      {eventView.problem && (
        <p role="alert" style={field.error}>{eventView.problem}</p>
      )}

      <fieldset style={s.fieldset}>
        <legend style={s.legend}>Delivery method</legend>
        <div style={isPhone ? s.modeStack : s.modeRow}>
          {([
            ['off', 'Off'],
            ['chat', 'Chat app (channel or DM)'],
            ['channel', 'TenantConfig channel'],
          ] as [NoticeMode, string][]).map(([value, label]) => (
            <label
              key={value}
              style={{
                ...s.modeOption,
                ...(isPhone ? s.modeOptionPhone : {}),
                ...(draft.mode === value ? s.modeActive : {}),
              }}
            >
              <input
                type="radio"
                name={modeName}
                value={value}
                checked={draft.mode === value}
                onChange={() => {
                  setValidationError('')
                  setSaveStatus(null)
                  setTestResult(null)
                  setDraft((prev) => ({
                    ...prev,
                    mode: value,
                    channel: value === 'channel' && !prev.channel && channels.length === 1 ? channels[0].name : prev.channel,
                  }))
                }}
                style={s.radioInput}
              />
              <span>{label}</span>
            </label>
          ))}
        </div>
      </fieldset>

      {draft.mode === 'chat' && (
        <ChatTargetPicker
          choice={draft.chat}
          editable={databaseAvailable}
          allowDirect
          allowDirectChannelID
          apps={apps}
          showPrivacyNote
          error={validationError || undefined}
          onChange={updateChat}
        />
      )}

      {draft.mode === 'channel' && (
        channels.length > 0 ? (
          <Field
            label="Notification channel"
            error={validationError || undefined}
            help="Defined in TenantConfig spec.notifications.channels (webhook, Slack incoming webhook, or SMTP)."
          >
            {(p) => (
              <select
                {...p}
                style={controlStyle}
                value={draft.channel}
                disabled={!databaseAvailable}
                onChange={(e) => {
                  setValidationError('')
                  setSaveStatus(null)
                  setTestResult(null)
                  setDraft((prev) => ({ ...prev, channel: e.target.value }))
                }}
              >
                <option value="">Choose a channel…</option>
                {draft.channel && !channels.some((c) => c.name === draft.channel) && (
                  <option value={draft.channel}>{draft.channel}</option>
                )}
                {channels.map((c) => (
                  <option key={c.name} value={c.name}>
                    {c.name} ({c.type})
                  </option>
                ))}
              </select>
            )}
          </Field>
        ) : (
          <p style={s.quiet}>
            No notification channels are defined in <code>TenantConfig spec.notifications.channels</code> yet.
            Add one in Git, or pick a connected chat app instead.
          </p>
        )
      )}

      {draft.mode === 'off' && validationError && (
        <p role="alert" style={field.error}>{validationError}</p>
      )}

      {securityNote && (
        <p role="note" style={s.securityNote}>{securityNote}</p>
      )}

      <div style={isPhone ? s.actionsPhone : s.actions}>
        <DSButton
          type="submit"
          variant="primary"
          disabled={!databaseAvailable || busy !== null}
          style={isPhone ? s.fullBtnPhone : undefined}
        >
          {busy === 'save' ? 'Saving…' : 'Save'}
        </DSButton>
        <DSButton
          type="button"
          variant="secondary"
          disabled={!canTest || testResult === 'sending' || busy !== null}
          onClick={() => void handleTest()}
          style={isPhone ? s.fullBtnPhone : undefined}
        >
          {testResult === 'sending' ? 'Sending test…' : 'Send test notice'}
        </DSButton>
        {eventView.override && (
          <DSButton
            type="button"
            variant="ghost"
            disabled={!databaseAvailable || busy !== null}
            onClick={() => void handleReset()}
            style={isPhone ? s.fullBtnPhone : undefined}
          >
            {busy === 'reset' ? 'Resetting…' : 'Reset to Git'}
          </DSButton>
        )}
      </div>

      {saveStatus && (
        <p
          role={saveStatus.kind === 'ok' ? 'status' : 'alert'}
          style={saveStatus.kind === 'ok' ? s.ok : field.error}
        >
          {saveStatus.text}
        </p>
      )}

      {testResult === 'sending' && (
        <p role="status" style={s.quiet}>Sending test notice…</p>
      )}
      {testResult && testResult !== 'sending' && (
        <p
          role={testResult.ok ? 'status' : 'alert'}
          style={testResult.ok ? s.ok : field.error}
        >
          {testResult.ok
            ? (testResult.message || 'Test notice sent.')
            : `Test notice failed: ${testResult.error ?? 'unknown error'}`}
        </p>
      )}
    </form>
  )
}

const s: Record<string, CSSProperties> = {
  wrap: {
    flex: 1,
    overflowY: 'auto',
    padding: '16px 24px 32px',
    display: 'flex',
    flexDirection: 'column',
    gap: 14,
    maxWidth: 820,
    boxSizing: 'border-box',
  },
  wrapPhone: {
    padding: '14px 16px 28px',
    width: '100%',
    maxWidth: '100%',
  },
  lead: { margin: 0, fontSize: 13, color: ds.textSecondary, lineHeight: 1.5 },
  quiet: { margin: 0, fontSize: 12, color: ds.textMuted, lineHeight: 1.45 },
  warn: {
    margin: 0,
    fontSize: 12,
    color: ds.warning,
    padding: '10px 12px',
    borderRadius: DESIGN.radii.md,
    border: '1px solid var(--ds-border)',
    background: ds.surface,
  },
  infoBox: {
    fontSize: 12,
    color: ds.textSecondary,
    padding: '10px 12px',
    borderRadius: DESIGN.radii.md,
    border: '1px solid var(--ds-border)',
    background: ds.surface,
    lineHeight: 1.45,
  },
  sections: {
    display: 'flex',
    flexDirection: 'column',
    gap: 16,
  },
  card: {
    border: '1px solid var(--ds-border)',
    borderRadius: DESIGN.radii.xl,
    background: ds.surface,
    padding: 16,
    display: 'flex',
    flexDirection: 'column',
    gap: 12,
    minWidth: 0,
    boxSizing: 'border-box',
  },
  cardHeader: {
    display: 'flex',
    justifyContent: 'space-between',
    alignItems: 'flex-start',
    gap: 10,
    flexWrap: 'wrap',
  },
  cardTitle: {
    margin: '0 0 2px',
    fontSize: 15,
    fontWeight: 600,
    color: ds.textPrimary,
  },
  statusBox: {
    fontSize: 12,
    color: ds.textSecondary,
    padding: '8px 10px',
    borderRadius: DESIGN.radii.md,
    background: ds.bg,
    border: '1px solid var(--ds-border)',
    display: 'flex',
    flexDirection: 'column',
    gap: 4,
    overflowWrap: 'anywhere',
  },
  fieldset: {
    border: 'none',
    margin: 0,
    padding: 0,
    display: 'flex',
    flexDirection: 'column',
    gap: 6,
  },
  legend: {
    fontSize: 12,
    fontWeight: 600,
    color: ds.textPrimary,
    padding: 0,
    marginBottom: 2,
  },
  modeRow: {
    display: 'flex',
    gap: 8,
    flexWrap: 'wrap',
  },
  modeStack: {
    display: 'flex',
    flexDirection: 'column',
    gap: 8,
  },
  modeOption: {
    display: 'inline-flex',
    alignItems: 'center',
    gap: 8,
    padding: '8px 12px',
    borderRadius: DESIGN.radii.md,
    borderWidth: 1,
    borderStyle: 'solid',
    borderColor: 'var(--ds-border)',
    background: ds.bg,
    color: ds.textPrimary,
    fontSize: 13,
    cursor: 'pointer',
    boxSizing: 'border-box',
  },
  modeOptionPhone: {
    width: '100%',
    minHeight: 44,
    fontSize: 15,
    padding: '10px 12px',
  },
  modeActive: {
    borderColor: ds.accent,
    boxShadow: `0 0 0 1px ${ds.accent}`,
    fontWeight: 600,
  },
  radioInput: {
    margin: 0,
    accentColor: ds.accent,
  },
  securityNote: {
    margin: 0,
    fontSize: 12,
    color: ds.textMuted,
    lineHeight: 1.45,
  },
  actions: {
    display: 'flex',
    gap: 8,
    alignItems: 'center',
    flexWrap: 'wrap',
  },
  actionsPhone: {
    display: 'flex',
    flexDirection: 'column',
    gap: 8,
  },
  fullBtnPhone: {
    width: '100%',
    minHeight: 44,
    justifyContent: 'center',
  },
  ok: {
    margin: 0,
    fontSize: 12,
    color: ds.success,
  },
}

/**
 * Where a schedule's reports go. Only an admin may change it. A schedule managed
 * in Git is changed in Git, except that an admin can choose another chat channel
 * or direct message here; the list and the editor say which of the two is in force.
 */
import { useCallback, useState } from 'react'
import {
  chooseDestination, describeScheduleError, resetDestination,
  type NotificationChannel, type ScheduleChatTarget, type ScheduleNotifyView, type ScheduleSummary, type SlackTarget,
} from '../api/schedules'
import { ds } from '../lib/designSystem'
import { Dialog } from '../lib/dialog'
import { DSButton } from '../lib/primitives'
import { useViewport } from '../lib/viewport'
import { Field, field } from './BuilderParts'
import {
  ChatTargetPicker, SLACK_CHANNEL_ID, chatTargetProblem, describeChatTarget,
  type ChatTargetChoice, type ChatTargetType,
} from './ChatTargetPicker'

export { ChatTargetPicker, SLACK_CHANNEL_ID }

/** The value of the destination choice that stands for "a chat channel or direct message through a connected app". */
export const VIA_CHAT = '__chat__'
/** Backward-compatible alias for VIA_CHAT. */
export const VIA_SLACK = VIA_CHAT

/** Normalizes a schedule notify object's chat or backward-compatible slack field. */
export function chatTargetOf(n: { chat?: ScheduleChatTarget; slack?: SlackTarget } | undefined): ScheduleChatTarget | undefined {
  if (n?.chat) return n.chat
  if (n?.slack) return { kind: 'slack', ...n.slack }
  return undefined
}

/** A destination in words. */
export function destinationText(n: { channel?: string; chat?: ScheduleChatTarget; slack?: SlackTarget } | undefined): string {
  const chat = chatTargetOf(n)
  if (chat) return describeChatTarget(chat)
  if (n?.channel) return `the notification channel ${n.channel}`
  return ''
}

/** What Run now does about reports, said on the button. */
export function runNowHint(targetKind: string, notify: ScheduleNotifyView | undefined): string | undefined {
  if (targetKind !== 'agent' || !notify) return undefined
  return `Starts a run now. Like a timed run, it can send a report to ${destinationText(notify)}.`
}

/** What to say once Run now has started a run. */
export function runNowMessage(name: string, notify: ScheduleNotifyView | undefined, reportOn: string[] | undefined): string {
  const started = `Started a run of ${name}.`
  if (!reportOn?.length || !notify) return started
  if (notify.problem) return `${started} Its report cannot be sent: ${notify.problem}`
  const when = reportOn.length > 1 ? 'When it succeeds or fails' : reportOn[0] === 'Failed' ? 'Only if it fails' : 'Only if it succeeds'
  return `${started} ${when}, a report goes to ${destinationText(notify)}.`
}

/** What was chosen here, and what Git says instead. */
const overrideText = (o: NonNullable<ScheduleNotifyView['override']>) =>
  `changed here by ${o.setBy}. Git says ${destinationText(o.git)}.`

/** On a schedule's card: where its reports go, where that was decided, and any problem with it. */
export function DestinationLine({ notify, git }: { notify?: ScheduleNotifyView; git: boolean }) {
  return (
    <>
      <span>
        {notify ? <>Sends messages to <strong>{destinationText(notify)}</strong></> : 'Sends no messages: results are kept on the run'}
        {notify?.override ? <>, {overrideText(notify.override)}</> : git && (notify ? ' · set in Git' : ' · add messages in Git')}
      </span>
      {notify?.problem && <span style={{ color: ds.warning }}>Messages cannot be sent: {notify.problem}</span>}
    </>
  )
}

function toScheduleChatTarget(c: ChatTargetChoice): ScheduleChatTarget {
  const kind = c.kind || 'slack'
  if (c.targetType === 'direct') {
    const userID = c.userID.trim()
    return { kind, app: c.app, userID, ...(c.userName ? { userName: c.userName } : {}) }
  }
  const channelID = c.channelID.trim()
  return { kind, app: c.app, channelID, ...(c.channelName ? { channelName: c.channelName } : {}) }
}

/**
 * Chooses another chat channel or direct message for a schedule managed in Git,
 * or goes back to the one in Git. The schedule itself is not changed.
 */
export function ChangeChannelDialog({ schedule, onClose, onSaved }: {
  schedule: ScheduleSummary
  onClose: () => void
  onSaved: (message: string) => void
}) {
  const current = chatTargetOf(schedule.notify)
  const override = schedule.notify?.override
  const [choice, setChoice] = useState<ChatTargetChoice>({
    kind: current?.kind || 'slack',
    app: current?.app ?? '',
    targetType: current?.userID ? 'direct' : 'channel',
    channelID: current?.channelID ?? '',
    channelName: current?.channelName ?? '',
    userID: current?.userID ?? '',
    userName: current?.userName ?? '',
  })
  const [error, setError] = useState('')
  const [failure, setFailure] = useState('')
  const [busy, setBusy] = useState(false)
  const change = useCallback((c: Partial<ChatTargetChoice>) => { setError(''); setChoice((old) => ({ ...old, ...c })) }, [])

  const run = async (what: () => Promise<unknown>, done: string) => {
    setBusy(true)
    setFailure('')
    try { await what(); onSaved(done) } catch (e) { setFailure(describeScheduleError(e)); setBusy(false) }
  }
  const save = (e: React.FormEvent) => {
    e.preventDefault()
    const problem = chatTargetProblem(choice, { allowDirect: true, allowDirectChannelID: true })
    if (problem) { setError(problem); return }
    const target = toScheduleChatTarget(choice)
    const label = choice.targetType === 'direct'
      ? (choice.userName || choice.userID.trim())
      : (choice.channelName || choice.channelID.trim())
    void run(
      () => chooseDestination(schedule.namespace, schedule.name, target),
      `${schedule.name} now sends its messages to ${label}.`,
    )
  }

  return (
    <Dialog title={`Change destination for ${schedule.name}`} onClose={onClose} width={560}>
      <form onSubmit={save} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
        <p style={{ margin: 0, fontSize: 13, color: ds.textSecondary }}>
          This schedule is managed in Git. Choosing a chat channel or direct message here changes only where its
          messages go. Git still decides everything else, including when messages are sent and whether they include the
          run's output. The file in Git is not changed, and your choice stays when Git syncs again, until you reset it.
        </p>
        {override && (
          <p role="note" style={{ margin: 0, fontSize: 13, color: ds.warning }}>
            Now sending to {destinationText(schedule.notify)}, {overrideText(override)}
          </p>
        )}
        <ChatTargetPicker
          choice={choice}
          editable
          allowDirect
          allowDirectChannelID
          showPrivacyNote
          error={error}
          onChange={change}
        />
        {failure && <p role="alert" style={field.error}>{failure}</p>}
        <div style={{ display: 'flex', gap: 8, justifyContent: 'flex-end', flexWrap: 'wrap' }}>
          {override && (
            <DSButton type="button" variant="secondary" disabled={busy}
              onClick={() => run(() => resetDestination(schedule.namespace, schedule.name), `${schedule.name} sends its messages where Git says again.`)}>
              Reset to Git
            </DSButton>
          )}
          <DSButton type="button" variant="ghost" onClick={onClose}>Cancel</DSButton>
          <DSButton type="submit" variant="primary" disabled={busy}>{busy ? 'Saving…' : 'Save destination'}</DSButton>
        </div>
      </form>
    </Dialog>
  )
}

export interface DestinationForm {
  /** '' for nowhere, VIA_CHAT, or the name of a TenantConfig channel. */
  notifyChannel: string
  chatKind: string
  chatApp: string
  chatTargetType: ChatTargetType
  chatChannelID: string
  chatChannelName: string
  chatUserID: string
  chatUserName: string
}

export function chatChoiceOf(f: DestinationForm): ChatTargetChoice {
  return {
    kind: f.chatKind || 'slack',
    app: f.chatApp,
    targetType: f.chatTargetType,
    channelID: f.chatChannelID,
    channelName: f.chatChannelName,
    userID: f.chatUserID,
    userName: f.chatUserName,
  }
}

export function chatDestinationProblem(f: DestinationForm): string {
  return chatTargetProblem(chatChoiceOf(f), { allowDirect: true, allowDirectChannelID: true })
}

export function chatSpecOf(f: DestinationForm): ScheduleChatTarget {
  return toScheduleChatTarget(chatChoiceOf(f))
}

/** The choice of destination, and of the chat app and channel/DM when that is it. Admins only change it. */
export function DestinationFields({ form, channels, editable, error, onChange }: {
  form: DestinationForm
  channels: NotificationChannel[]
  editable: boolean
  error?: string
  onChange: (change: Partial<DestinationForm>) => void
}) {
  const { isPhone } = useViewport()
  const selectStyle = isPhone ? { ...field.control, fontSize: 16, minHeight: 44 } : field.control
  const viaChat = form.notifyChannel === VIA_CHAT
  const stored = form.notifyChannel && !viaChat && !channels.some((c) => c.name === form.notifyChannel)
  const handleChatChange = useCallback((delta: Partial<ChatTargetChoice>) => {
    const out: Partial<DestinationForm> = {}
    if (delta.kind !== undefined) out.chatKind = delta.kind
    if (delta.app !== undefined) out.chatApp = delta.app
    if (delta.targetType !== undefined) out.chatTargetType = delta.targetType
    if (delta.channelID !== undefined) out.chatChannelID = delta.channelID
    if (delta.channelName !== undefined) out.chatChannelName = delta.channelName
    if (delta.userID !== undefined) out.chatUserID = delta.userID
    if (delta.userName !== undefined) out.chatUserName = delta.userName
    onChange(out)
  }, [onChange])

  return (
    <>
      <Field label="Also send a message to">
        {(p) => (
          <select {...p} style={selectStyle} value={form.notifyChannel} onChange={(e) => onChange({ notifyChannel: e.target.value })}>
            <option value="">No one: only keep it on the run</option>
            {(editable || viaChat) && <option value={VIA_CHAT}>A chat channel or direct message, through a connected app</option>}
            {stored && <option value={form.notifyChannel}>{form.notifyChannel}</option>}
            {channels.map((c) => <option key={c.name} value={c.name}>{c.name} ({c.type})</option>)}
          </select>
        )}
      </Field>
      {viaChat && (
        <ChatTargetPicker
          choice={chatChoiceOf(form)}
          editable={editable}
          allowDirect
          allowDirectChannelID
          showPrivacyNote
          error={error}
          onChange={handleChatChange}
        />
      )}
    </>
  )
}

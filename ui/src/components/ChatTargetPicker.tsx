/**
 * ChatTargetPicker — shared chat destination picker for operational notices
 * (channel or direct message) and scheduled reports (channel).
 *
 * Lists connected apps with `canPost` (platform-agnostic), lets the user switch
 * between Channel and Direct message (person) when `allowDirect` is enabled,
 * disables DMs when `!app.canDirect`, warns when the app is not a member of a
 * chosen channel, and provides manual ID fallbacks for both channels and users.
 */
import { useEffect, useId, useState, type CSSProperties } from 'react'
import { Link } from 'react-router'
import { listChatApps, listPlatformPlaces, personLabel, type ChatApp, type PlatformPlace } from '../api/chatApps'
import { DESIGN, ds } from '../lib/designSystem'
import { ROUTES } from '../lib/routes'
import { useViewport } from '../lib/viewport'
import { Field, field } from './BuilderParts'

/** Slack channel ID accepted for schedules (public/private channel). */
export const SLACK_CHANNEL_ID = /^[CG][A-Z0-9]{2,30}$/

/** Slack channel or conversation ID accepted for notices (C..., G..., or D...). */
export const SLACK_NOTICE_CHANNEL_ID = /^[CGD][A-Z0-9]{2,30}$/

/** Slack member ID accepted for direct messages (U... or W...). */
export const SLACK_USER_ID = /^[UW][A-Z0-9]{2,30}$/

export type ChatTargetType = 'channel' | 'direct'

export interface ChatTargetChoice {
  kind: string
  app: string
  targetType: ChatTargetType
  channelID: string
  channelName: string
  userID: string
  userName: string
}

export interface ChatTargetValidationOptions {
  allowDirect?: boolean
  allowDirectChannelID?: boolean
  appCanDirect?: boolean
}

/** Returns a human-readable validation problem, or '' when the choice can be saved. */
export function chatTargetProblem(c: ChatTargetChoice, opts: ChatTargetValidationOptions = {}): string {
  const { allowDirect = true, allowDirectChannelID = true, appCanDirect = true } = opts
  const kind = c.kind || 'slack'
  if (!c.app.trim()) return 'Choose a connected chat app.'
  if (c.targetType === 'direct') {
    if (!allowDirect) return 'Direct messages are not supported here.'
    if (!appCanDirect) return 'This chat app does not support direct messages.'
    const uid = c.userID.trim()
    if (!uid) return 'Choose a person or enter a Slack member ID (like U0123ABCD).'
    if (kind === 'slack' && !SLACK_USER_ID.test(uid)) {
      return 'Member ID must look like U0123ABCD or W0123ABCD.'
    }
    return ''
  }
  const cid = c.channelID.trim()
  if (!cid) {
    return allowDirectChannelID
      ? 'Choose a channel (its ID looks like C0123456789, G..., or D...).'
      : 'Choose a channel (its ID looks like C0123456789).'
  }
  if (kind === 'slack') {
    const re = allowDirectChannelID ? SLACK_NOTICE_CHANNEL_ID : SLACK_CHANNEL_ID
    if (!re.test(cid)) {
      return allowDirectChannelID
        ? 'Channel ID must look like C0123456789, G0123456789, or D0123456789.'
        : 'Choose a channel (its ID looks like C0123456789).'
    }
  }
  return ''
}

export function describeChatTarget(c: {
  kind?: string
  app: string
  channelID?: string
  channelName?: string
  userID?: string
  userName?: string
}): string {
  const platform = c.kind === 'slack' || !c.kind ? 'Slack' : c.kind
  if (c.userID) {
    const who = c.userName ? `${c.userName} (${c.userID})` : c.userID
    return `${platform} direct message to ${who}, through the app ${c.app}`
  }
  const where = c.channelName ? `${c.channelName} (${c.channelID})` : (c.channelID ?? '')
  return `${platform} channel ${where}, through the app ${c.app}`
}

export interface ChatTargetPickerProps {
  choice: ChatTargetChoice
  editable: boolean
  /** Allow choosing Direct message (person) in addition to Channel. Default true. */
  allowDirect?: boolean
  /** Accept Slack D... conversation IDs in manual channel input. Default true. */
  allowDirectChannelID?: boolean
  /** Optional pre-loaded list of chat apps to avoid duplicate fetches. */
  apps?: ChatApp[] | null
  /** Optional label override for the app selector (e.g. "Slack app" for schedules). */
  appLabel?: string
  /** Optional label override for the channel selector. */
  channelLabel?: string
  /** Show channel vs DM privacy note below the picker. Default false. */
  showPrivacyNote?: boolean
  error?: string
  onChange: (change: Partial<ChatTargetChoice>) => void
}

export function ChatTargetPicker({
  choice,
  editable,
  allowDirect = true,
  allowDirectChannelID = true,
  apps: providedApps,
  appLabel = 'Chat app',
  channelLabel = 'Channel',
  showPrivacyNote = false,
  error,
  onChange,
}: ChatTargetPickerProps) {
  const { isPhone } = useViewport()
  const radioName = useId()
  const [fetchedApps, setFetchedApps] = useState<ChatApp[] | null>(null)
  const [places, setPlaces] = useState<PlatformPlace[] | null>(null)
  const [placesError, setPlacesError] = useState('')
  const [manualChannel, setManualChannel] = useState(false)
  const [manualPerson, setManualPerson] = useState(false)

  const usesExternalApps = providedApps !== undefined
  useEffect(() => {
    if (!editable || usesExternalApps) return
    let live = true
    listChatApps()
      .then((list) => { if (live) setFetchedApps(list) })
      .catch(() => { if (live) setFetchedApps([]) })
    return () => { live = false }
  }, [editable, usesExternalApps])

  const allApps = usesExternalApps ? providedApps : fetchedApps
  const postableApps = allApps ? allApps.filter((a) => a.canPost) : null
  const app = postableApps?.find((a) => a.name === choice.app)
  const appID = app?.id
  const canList = app?.canListPlaces ?? false
  const canDirect = app ? app.canDirect : true

  useEffect(() => {
    setPlaces(null)
    setPlacesError('')
    setManualChannel(false)
    if (!editable || !appID || !canList) return
    let live = true
    listPlatformPlaces(appID)
      .then((p) => { if (live) setPlaces(p ?? []) })
      .catch((e: unknown) => { if (live) setPlacesError(e instanceof Error ? e.message : String(e)) })
    return () => { live = false }
  }, [editable, appID, canList])

  // Auto-select when only one postable app is connected.
  useEffect(() => {
    if (editable && !choice.app && postableApps?.length === 1) {
      const only = postableApps[0]
      onChange({
        kind: only.kind,
        app: only.name,
        ...(choice.targetType === 'direct' && !only.canDirect ? { targetType: 'channel', userID: '', userName: '' } : {}),
      })
    }
  }, [editable, choice.app, choice.targetType, postableApps, onChange])

  if (!editable) {
    return (
      <p style={{ margin: 0, fontSize: 13, color: ds.textSecondary }}>
        {describeChatTarget(choice)}
      </p>
    )
  }

  const controlStyle: CSSProperties = isPhone
    ? { ...field.control, fontSize: 16, minHeight: 44 }
    : field.control

  const linkBtnStyle: CSSProperties = {
    background: 'none',
    border: 'none',
    padding: isPhone ? '8px 0' : '2px 0',
    minHeight: isPhone ? 44 : undefined,
    color: ds.accent,
    fontSize: isPhone ? 14 : 12,
    cursor: 'pointer',
    textAlign: 'left',
    alignSelf: 'flex-start',
    textDecoration: 'underline',
  }

  const people = app?.people ?? []
  const knownPlace = places?.find((p) => p.id === choice.channelID)
  const knownPerson = people.find((p) => p.id.toLowerCase() === choice.userID.toLowerCase())
  const showPlaceSelect = !manualChannel && places !== null && places.length > 0
  const showPersonSelect = !manualPerson && people.length > 0
  const channelError = choice.targetType === 'channel' ? error : undefined
  const personError = choice.targetType === 'direct' ? error : undefined

  const handleAppChange = (name: string) => {
    const picked = postableApps?.find((a) => a.name === name)
    const nextType: ChatTargetType =
      choice.targetType === 'direct' && picked && !picked.canDirect ? 'channel' : choice.targetType
    onChange({
      kind: picked?.kind ?? (choice.kind || 'slack'),
      app: name,
      targetType: nextType,
      channelID: '',
      channelName: '',
      userID: '',
      userName: '',
    })
  }

  const handleTypeChange = (next: ChatTargetType) => {
    if (next === 'direct' && !canDirect) return
    onChange({ targetType: next })
  }

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
      {postableApps?.length === 0 && !choice.app && (
        <p style={{ margin: 0, fontSize: 12, color: ds.textMuted }}>
          No chat app that can send messages is connected yet. Connect one under{' '}
          <Link to={ROUTES.chatApps} style={{ color: ds.accent }}>Settings, Chat apps</Link>.
        </p>
      )}

      <Field label={appLabel}>
        {(p) => (
          <select {...p} style={controlStyle} value={choice.app} onChange={(e) => handleAppChange(e.target.value)}>
            <option value="">Choose an app…</option>
            {choice.app && !app && <option value={choice.app}>{choice.app}</option>}
            {(postableApps ?? []).map((a) => (
              <option key={a.id} value={a.name}>
                {a.name}{a.kind ? ` (${a.kind})` : ''}
              </option>
            ))}
          </select>
        )}
      </Field>

      {allowDirect && (
        <fieldset style={styles.fieldset}>
          <legend style={styles.legend}>Target type</legend>
          <div style={isPhone ? styles.segmentStack : styles.segmentRow}>
            <label
              style={{
                ...styles.segmentOption,
                ...(isPhone ? styles.segmentOptionPhone : {}),
                ...(choice.targetType === 'channel' ? styles.segmentActive : {}),
              }}
            >
              <input
                type="radio"
                name={radioName}
                value="channel"
                checked={choice.targetType === 'channel'}
                onChange={() => handleTypeChange('channel')}
                style={styles.radioInput}
              />
              <span>Channel</span>
            </label>
            <label
              style={{
                ...styles.segmentOption,
                ...(isPhone ? styles.segmentOptionPhone : {}),
                ...(choice.targetType === 'direct' ? styles.segmentActive : {}),
                ...(!canDirect ? styles.segmentDisabled : {}),
              }}
            >
              <input
                type="radio"
                name={radioName}
                value="direct"
                checked={choice.targetType === 'direct'}
                disabled={!canDirect}
                onChange={() => handleTypeChange('direct')}
                style={styles.radioInput}
              />
              <span>Direct message (person)</span>
            </label>
          </div>
          {!canDirect && (
            <p style={field.help}>
              Direct messages are unavailable for this app (the platform does not support DMs yet, or a Slack app needs the <code>im:write</code> scope and reinstall).
            </p>
          )}
        </fieldset>
      )}

      {choice.targetType === 'channel' || !allowDirect ? (
        <>
          {showPlaceSelect ? (
            <Field label={channelLabel} error={channelError} help="The app can post only in channels it has been invited to.">
              {(p) => (
                <select
                  {...p}
                  style={controlStyle}
                  value={choice.channelID}
                  onChange={(e) => {
                    const place = places!.find((x) => x.id === e.target.value)
                    onChange({ channelID: e.target.value, channelName: place?.name ?? '' })
                  }}
                >
                  <option value="">Choose a channel…</option>
                  {choice.channelID && !knownPlace && (
                    <option value={choice.channelID}>{choice.channelName || choice.channelID}</option>
                  )}
                  {places!.map((x) => (
                    <option key={x.id} value={x.id}>
                      {x.name}{x.member ? '' : ' (invite the app first)'}
                    </option>
                  ))}
                </select>
              )}
            </Field>
          ) : (
            <Field
              label={`${channelLabel} ID`}
              error={channelError}
              help={
                allowDirectChannelID
                  ? 'Enter a Slack channel or conversation ID (C..., G..., or D...). Invite the app to the channel.'
                  : 'In Slack, open the channel’s details: the ID is at the bottom and looks like C0123456789. Invite the app to the channel.'
              }
            >
              {(p) => (
                <input
                  {...p}
                  style={controlStyle}
                  placeholder={allowDirectChannelID ? 'C0123456789' : 'C0123456789'}
                  value={choice.channelID}
                  onChange={(e) => onChange({ channelID: e.target.value.trim(), channelName: '' })}
                />
              )}
            </Field>
          )}
          {places && places.length > 0 && (
            <button type="button" style={linkBtnStyle} onClick={() => setManualChannel((v) => !v)}>
              {manualChannel ? 'Pick from channel list' : 'Enter channel ID manually'}
            </button>
          )}
          {knownPlace && !knownPlace.member && (
            <p role="alert" style={field.error}>
              The app is not in {knownPlace.name}. Invite it there, or messages will not arrive.
            </p>
          )}
          {placesError && <p role="alert" style={field.error}>{placesError}</p>}
          {showPrivacyNote && (
            <p style={styles.privacy}>
              Channel delivery: anyone who can read this channel can see notices posted here.
            </p>
          )}
        </>
      ) : (
        <>
          {showPersonSelect ? (
            <Field label="Person" error={personError} help="People who have paired with this app. Sends via direct message.">
              {(p) => (
                <select
                  {...p}
                  style={controlStyle}
                  value={choice.userID}
                  onChange={(e) => {
                    const who = people.find((x) => x.id === e.target.value)
                    onChange({ userID: e.target.value, userName: who?.name ?? '' })
                  }}
                >
                  <option value="">Choose a person…</option>
                  {choice.userID && !knownPerson && (
                    <option value={choice.userID}>{choice.userName ? `${choice.userName} (${choice.userID})` : choice.userID}</option>
                  )}
                  {people.map((x) => (
                    <option key={x.id} value={x.id}>{personLabel(people, x.id)}</option>
                  ))}
                </select>
              )}
            </Field>
          ) : (
            <Field
              label="Member ID"
              error={personError}
              help="Slack member ID (looks like U0123ABCD or W0123ABCD). Requires the im:write scope on the Slack app."
            >
              {(p) => (
                <input
                  {...p}
                  style={controlStyle}
                  placeholder="U0123ABCD"
                  value={choice.userID}
                  onChange={(e) => onChange({ userID: e.target.value.trim(), userName: '' })}
                />
              )}
            </Field>
          )}
          {people.length > 0 ? (
            <button type="button" style={linkBtnStyle} onClick={() => setManualPerson((v) => !v)}>
              {manualPerson ? 'Pick from paired people' : 'Enter member ID manually'}
            </button>
          ) : app ? (
            <p style={{ margin: 0, fontSize: 12, color: ds.textMuted }}>
              No one has paired with {app.name} yet. Pair in{' '}
              <Link to={ROUTES.chatApps} style={{ color: ds.accent }}>Settings, Chat apps</Link>{' '}
              to pick people by name, or enter a Slack member ID above.
            </p>
          ) : null}
          {showPrivacyNote && (
            <p style={styles.privacy}>
              Direct message delivery: sent privately to this person only. Receiving a notice does not grant approval authority.
            </p>
          )}
        </>
      )}
    </div>
  )
}

const styles: Record<string, CSSProperties> = {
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
  segmentRow: {
    display: 'flex',
    gap: 8,
    flexWrap: 'wrap',
  },
  segmentStack: {
    display: 'flex',
    flexDirection: 'column',
    gap: 8,
  },
  segmentOption: {
    display: 'inline-flex',
    alignItems: 'center',
    gap: 8,
    padding: '8px 12px',
    borderRadius: DESIGN.radii.md,
    borderWidth: 1,
    borderStyle: 'solid',
    borderColor: 'var(--ds-border)',
    background: ds.surface,
    color: ds.textPrimary,
    fontSize: 13,
    cursor: 'pointer',
    boxSizing: 'border-box',
  },
  segmentOptionPhone: {
    width: '100%',
    minHeight: 44,
    fontSize: 15,
    padding: '10px 12px',
  },
  segmentActive: {
    borderColor: ds.accent,
    boxShadow: `0 0 0 1px ${ds.accent}`,
    fontWeight: 600,
  },
  segmentDisabled: {
    opacity: 0.5,
    cursor: 'not-allowed',
  },
  radioInput: {
    margin: 0,
    accentColor: ds.accent,
  },
  privacy: {
    margin: 0,
    fontSize: 12,
    color: ds.textMuted,
  },
}

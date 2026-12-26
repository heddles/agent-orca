/**
 * EventSources — Settings → Event sources (mirrors ChatApps.tsx):
 * Connect a SIEM, SOAR, or alerting system to an AgentWorkflow template using
 * industry-standard webhooks (Bearer, Standard Webhooks, CloudEvents 1.0),
 * verify with a one-click test event, and monitor live delivery health.
 */
import { useCallback, useEffect, useState, type CSSProperties } from 'react'
import { Link } from 'react-router'
import {
  createTrigger, deleteTrigger, describeTriggerError, listEventSources, setTriggerEnabled, testTrigger,
  type CreatedTrigger, type TestEventResult, type Trigger,
} from '../api/integrations'
import { listWorkflows, type AgentWorkflowSummary } from '../api/sse'
import { DESIGN, ds } from '../lib/designSystem'
import { Dialog } from '../lib/dialog'
import { PRESETS, presetById, sourceState, type EventSourcePreset } from '../lib/eventSources'
import { DSButton, DSChip } from '../lib/primitives'
import { workflowPath } from '../lib/routes'
import { useViewport } from '../lib/viewport'
import { Field, field } from './BuilderParts'
import { EventSourceSetup } from './EventSourceSetup'

interface Props {
  /** When embedded on a workflow template page, filter to and pre-select that template. */
  workflowTemplate?: { namespace: string; name: string }
}

export function EventSources({ workflowTemplate }: Props = {}) {
  const { isPhone } = useViewport()
  const [sources, setSources] = useState<Trigger[] | null>(null)
  const [templates, setTemplates] = useState<AgentWorkflowSummary[]>([])
  const [error, setError] = useState('')
  const [adding, setAdding] = useState<EventSourcePreset | null>(null)
  // Remember the one-time secret for a source just created in this browser session.
  const [fresh, setFresh] = useState<{ id: string; secret: string } | null>(null)

  const load = useCallback(() => {
    listEventSources(workflowTemplate?.name ?? '')
      .then((list) => {
        const filtered = workflowTemplate
          ? list.filter((t) => t.namespace === workflowTemplate.namespace)
          : list
        setSources(filtered)
        setError('')
      })
      .catch((e: unknown) => { setError(describeTriggerError(e)); setSources((old) => old ?? []) })
  }, [workflowTemplate])

  useEffect(() => { load() }, [load])
  useEffect(() => {
    listWorkflows(workflowTemplate?.namespace ?? '', { mode: 'template' })
      .then(setTemplates)
      .catch(() => setTemplates([]))
  }, [workflowTemplate?.namespace])

  const embedded = Boolean(workflowTemplate)

  return (
    <section
      aria-label="Event sources"
      style={embedded ? s.embeddedWrap : isPhone ? { ...s.wrap, padding: '14px 16px 24px' } : s.wrap}
    >
      {!embedded && (
        <p style={s.lead}>
          Connect an alerting tool, SIEM, or event bus to a workflow template. Pick your tool for pre-filled setup steps and a one-click test event.
        </p>
      )}
      {error && <p role="alert" style={field.error}>{error}</p>}
      {sources === null && <p role="status" style={s.quiet}>Loading event sources…</p>}
      {sources?.length === 0 && !error && (
        <p style={s.quiet}>
          {embedded ? 'No event sources are connected to this template yet.' : 'No event sources are connected yet.'}
        </p>
      )}

      <ul style={s.list}>
        {(sources ?? []).map((src) => (
          <SourceCard
            key={src.id}
            source={src}
            openSetup={fresh?.id === src.id}
            secret={fresh?.id === src.id ? fresh.secret : undefined}
            onChanged={load}
            showTemplateLink={!embedded}
          />
        ))}
      </ul>

      <div style={s.picker}>
        <div style={s.pickerTitle}>Connect an event source</div>
        <div style={s.presetGrid}>
          {PRESETS.map((p) => (
            <button
              key={p.id}
              type="button"
              style={s.presetBtn}
              onClick={() => setAdding(p)}
            >
              <span style={s.presetName}>{p.title}</span>
              <span style={s.presetBlurb}>{p.blurb}</span>
            </button>
          ))}
        </div>
      </div>

      {adding && (
        <AddEventSource
          preset={adding}
          templates={templates}
          lockedTemplate={workflowTemplate}
          onClose={() => setAdding(null)}
          onAdded={(created) => {
            setAdding(null)
            setFresh({ id: created.trigger.id, secret: created.secret })
            load()
          }}
        />
      )}
    </section>
  )
}

function AddEventSource({
  preset,
  templates,
  lockedTemplate,
  onClose,
  onAdded,
}: {
  preset: EventSourcePreset
  templates: AgentWorkflowSummary[]
  lockedTemplate?: { namespace: string; name: string }
  onClose: () => void
  onAdded: (created: CreatedTrigger) => void
}) {
  const initialTpl = lockedTemplate
    ? `${lockedTemplate.namespace}/${lockedTemplate.name}`
    : templates.length === 1
      ? `${templates[0].namespace}/${templates[0].name}`
      : ''
  const [name, setName] = useState('')
  const [tplKey, setTplKey] = useState(initialTpl)
  const selectedTpl = templates.find((t) => `${t.namespace}/${t.name}` === tplKey)
  const params = selectedTpl?.parameters ?? []
  const [targetParam, setTargetParam] = useState(() => (params.length === 1 ? params[0].name : ''))
  const [inputPath, setInputPath] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    if (params.length === 1) {
      setTargetParam(params[0].name)
    } else if (!params.some((p) => p.name === targetParam)) {
      setTargetParam(params[0]?.name ?? '')
    }
  }, [tplKey, params.length]) // eslint-disable-line react-hooks/exhaustive-deps

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!name.trim()) { setError('Give this event source a name.'); return }
    const ns = lockedTemplate?.namespace ?? selectedTpl?.namespace ?? ''
    const wfName = lockedTemplate?.name ?? selectedTpl?.name ?? ''
    if (!wfName) { setError('Pick a workflow template.'); return }
    const param = targetParam.trim() || (params.length === 1 ? params[0].name : '')
    if (!param && params.length !== 1) { setError('Pick the parameter that receives the alert.'); return }
    setBusy(true)
    setError('')
    try {
      const created = await createTrigger({
        namespace: ns,
        workflowTemplate: wfName,
        targetParam: param,
        name: name.trim(),
        inputPath: inputPath.trim() || undefined,
        authMode: preset.authMode,
        protocol: preset.protocol,
        preset: preset.id,
      })
      onAdded(created)
    } catch (err) {
      setError(describeTriggerError(err))
      setBusy(false)
    }
  }

  return (
    <Dialog title={`Connect ${preset.title}`} onClose={onClose} width={500}>
      <form onSubmit={submit} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
        <p style={s.quiet}>{preset.auth}</p>
        <Field label="Name" help={`What people here call this feed, for example “${preset.title} prod”.`}>
          {(p) => <input {...p} style={field.control} value={name} maxLength={80} onChange={(e) => setName(e.target.value)} />}
        </Field>
        {!lockedTemplate && (
          <Field label="Workflow template" help="Which workflow template starts when an alert arrives.">
            {(p) => (
              <select {...p} style={field.control} value={tplKey} onChange={(e) => setTplKey(e.target.value)}>
                <option value="">Choose a workflow template…</option>
                {templates.map((t) => (
                  <option key={`${t.namespace}/${t.name}`} value={`${t.namespace}/${t.name}`}>
                    {t.name} ({t.namespace})
                  </option>
                ))}
              </select>
            )}
          </Field>
        )}
        {params.length > 1 && (
          <Field label="Target parameter" help="The template parameter that receives the alert payload.">
            {(p) => (
              <select {...p} style={field.control} value={targetParam} onChange={(e) => setTargetParam(e.target.value)}>
                {params.map((param) => <option key={param.name} value={param.name}>{param.name}</option>)}
              </select>
            )}
          </Field>
        )}
        <Field label="JSON field path (optional)" help="Leave empty to pass the whole alert body, or enter a dotted path like alerts.0.">
          {(p) => <input {...p} style={field.control} value={inputPath} placeholder="e.g. alerts.0" onChange={(e) => setInputPath(e.target.value)} />}
        </Field>
        {error && <p role="alert" style={field.error}>{error}</p>}
        <div style={s.row}>
          <DSButton type="submit" variant="primary" disabled={busy}>{busy ? 'Creating…' : 'Start setup'}</DSButton>
          <DSButton type="button" variant="ghost" onClick={onClose}>Cancel</DSButton>
        </div>
      </form>
    </Dialog>
  )
}

function SourceCard({
  source,
  openSetup,
  secret,
  onChanged,
  showTemplateLink,
}: {
  source: Trigger
  openSetup: boolean
  secret?: string
  onChanged: () => void
  showTemplateLink: boolean
}) {
  const [setupOpen, setSetupOpen] = useState(openSetup)
  const [testing, setTesting] = useState(false)
  const [testResult, setTestResult] = useState<TestEventResult | null>(null)
  const [removing, setRemoving] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    if (openSetup) setSetupOpen(true)
  }, [openSetup])

  const preset = presetById(source.preset)
  const state = sourceState(source)
  const unfinished = state === 'Setup not finished'

  const act = async (what: () => Promise<unknown>) => {
    setError('')
    try { await what(); onChanged() } catch (e) { setError(describeTriggerError(e)) }
  }

  const runTest = async () => {
    setTesting(true)
    setError('')
    setTestResult(null)
    try {
      const res = await testTrigger(source.id)
      setTestResult(res)
      onChanged()
    } catch (e) {
      setError(describeTriggerError(e))
    } finally {
      setTesting(false)
    }
  }

  return (
    <li style={s.card} aria-label={`Event source ${source.name}`}>
      <div style={s.row}>
        <strong style={{ fontSize: 14 }}>{source.name}</strong>
        <DSChip size="sm">{preset.title}</DSChip>
        <DSChip size="sm" dot variant={state === 'On' ? 'success' : state === 'Off' ? 'neutral' : 'warning'}>{state}</DSChip>
      </div>
      <p style={s.quiet}>
        {showTemplateLink && source.workflowTemplate ? (
          <>
            Starts{' '}
            <Link to={workflowPath(source.namespace, source.workflowTemplate)} style={s.link}>
              {source.workflowTemplate}
            </Link>
            {source.targetParam ? ` (${source.targetParam})` : ''} ·{' '}
          </>
        ) : source.targetParam ? (
          <>Parameter <code>{source.targetParam}</code> · </>
        ) : null}
        {source.fireCount} received, {source.refusedCount ?? 0} refused.
      </p>
      {source.lastAuthError && (
        <p role="alert" style={s.warn}>Last request refused: {source.lastAuthError}</p>
      )}
      <div style={s.row}>
        {!setupOpen && (
          <DSButton size="sm" variant={unfinished ? 'primary' : 'secondary'} onClick={() => setSetupOpen(true)}>
            {unfinished ? 'Continue setup' : 'Setup guide'}
          </DSButton>
        )}
        <DSButton size="sm" variant="secondary" disabled={testing} onClick={runTest}>
          {testing ? 'Sending…' : 'Send test event'}
        </DSButton>
        <DSButton size="sm" variant="secondary" onClick={() => act(() => setTriggerEnabled(source.id, !source.enabled))}>
          {source.enabled ? 'Disable' : 'Enable'}
        </DSButton>
        <DSButton size="sm" variant="ghost" onClick={() => setRemoving(true)}>Disconnect</DSButton>
      </div>
      {testResult?.workflowName && (
        <p role="status" style={s.ok}>
          Test event started{' '}
          <Link to={workflowPath(testResult.namespace, testResult.workflowName)} style={s.link}>
            {testResult.workflowName}
          </Link>
        </p>
      )}
      {error && <p role="alert" style={field.error}>{error}</p>}
      {setupOpen && (
        <EventSourceSetup source={source} secret={secret} onChanged={onChanged} onClose={() => setSetupOpen(false)} />
      )}
      {removing && (
        <Dialog title={`Disconnect ${source.name}?`} onClose={() => setRemoving(false)}>
          <p style={s.lead}>
            Incoming alerts to this address will return 404 immediately. This cannot be undone.
          </p>
          <div style={s.row}>
            <DSButton variant="primary" onClick={() => { setRemoving(false); void act(() => deleteTrigger(source.id)) }}>Disconnect</DSButton>
            <DSButton variant="ghost" onClick={() => setRemoving(false)}>Cancel</DSButton>
          </div>
        </Dialog>
      )}
    </li>
  )
}

const s: Record<string, CSSProperties> = {
  wrap: { flex: 1, overflowY: 'auto', padding: '16px 24px', display: 'flex', flexDirection: 'column', gap: 14, maxWidth: 860 },
  embeddedWrap: { display: 'flex', flexDirection: 'column', gap: 12 },
  lead: { margin: 0, fontSize: 13, color: ds.textSecondary },
  quiet: { margin: 0, fontSize: 12, color: ds.textMuted },
  warn: { margin: 0, fontSize: 12, color: ds.warning },
  ok: { margin: 0, fontSize: 12, color: ds.success },
  link: { color: ds.accent, fontWeight: 600, textDecoration: 'underline' },
  list: { listStyle: 'none', margin: 0, padding: 0, display: 'flex', flexDirection: 'column', gap: 12 },
  card: { border: '1px solid var(--ds-border)', borderRadius: DESIGN.radii.xl, background: ds.surface, padding: 14, display: 'flex', flexDirection: 'column', gap: 10, minWidth: 0 },
  row: { display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' },
  picker: { display: 'flex', flexDirection: 'column', gap: 8, marginTop: 4 },
  pickerTitle: { fontSize: 12, fontWeight: 600, color: ds.textSecondary },
  presetGrid: { display: 'grid', gridTemplateColumns: 'repeat(auto-fill, minmax(min(100%, 220px), 1fr))', gap: 10 },
  presetBtn: {
    textAlign: 'left', padding: '10px 12px', minHeight: 44, borderRadius: DESIGN.radii.lg,
    border: '1px solid var(--ds-border)', background: ds.surface, color: ds.textPrimary,
    cursor: 'pointer', display: 'flex', flexDirection: 'column', gap: 3, minWidth: 0,
  },
  presetName: { fontSize: 13, fontWeight: 600 },
  presetBlurb: { fontSize: 11, color: ds.textMuted, lineHeight: 1.4 },
}

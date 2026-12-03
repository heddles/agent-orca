/**
 * EventSourceSetup — guided 3-step setup for an Event Source (mirrors ChannelSetup.tsx):
 *   1. Copy the receive URL (pre-filled from operator.inbound.publicURL when configured).
 *   2. Configure the alerting tool with vendor-specific steps, snippets, and the one-time secret.
 *   3. Send a test event and open the resulting workflow run.
 */
import { useState, type CSSProperties, type ReactNode } from 'react'
import { Link } from 'react-router'
import {
  describeTriggerError, receiveUrl, testTrigger,
  type TestEventResult, type Trigger,
} from '../api/integrations'
import { DESIGN, ds } from '../lib/designSystem'
import { presetById } from '../lib/eventSources'
import { DSButton } from '../lib/primitives'
import { liveRunPath, workflowPath } from '../lib/routes'
import { CopyButton } from './AgentTriggers'
import { field } from './BuilderParts'

interface Props {
  source: Trigger
  /** Shown once right after creation; absent when the guide is reopened later. */
  secret?: string
  onChanged: () => void
  onClose: () => void
}

export function EventSourceSetup({ source, secret, onChanged, onClose }: Props) {
  const preset = presetById(source.preset)
  const { url, isPublic } = receiveUrl(source)
  const [testing, setTesting] = useState(false)
  const [testResult, setTestResult] = useState<TestEventResult | null>(null)
  const [testError, setTestError] = useState('')
  const snippetSecret = secret ?? '<YOUR_EVENT_SOURCE_SECRET>'

  const sendTest = async () => {
    setTesting(true)
    setTestError('')
    setTestResult(null)
    try {
      const res = await testTrigger(source.id)
      setTestResult(res)
      onChanged()
    } catch (e) {
      setTestError(describeTriggerError(e))
    } finally {
      setTesting(false)
    }
  }

  return (
    <div style={s.wrap} role="group" aria-label={`Set up ${source.name}`}>
      <div style={s.between}>
        <strong style={{ fontSize: 13 }}>Set up {preset.title}</strong>
        <DSButton size="sm" variant="ghost" onClick={onClose}>Close</DSButton>
      </div>

      <ol style={s.steps}>
        <Step n={1} title="Copy the receive address" done={isPublic}>
          <p style={s.text}>{preset.title} sends alerts to this address.</p>
          <div style={s.row}>
            <code style={s.code}>{url}</code>
            <CopyButton text={url} label="Copy the receive address" />
          </div>
          {!isPublic && (
            <p style={s.warn}>
              No public address is configured, so this uses your browser address. If {preset.title} cannot reach it, ask an
              administrator to set <code>operator.inbound.publicURL</code>.
            </p>
          )}
        </Step>

        <Step n={2} title={`Configure ${preset.title}`} done={source.fireCount > 0}>
          {secret ? (
            <div style={s.secretBox} role="region" aria-label="Event source secret">
              <p style={s.secretTitle}>Save this secret now — it is shown only once.</p>
              <div style={s.row}>
                <code style={s.code}>{secret}</code>
                <CopyButton text={secret} label="Copy the secret" />
              </div>
            </div>
          ) : (
            <p style={s.text}>
              The secret was shown when this source was created and is not stored. If you lost it, disconnect this source and connect a new one.
            </p>
          )}
          <ol style={s.platformSteps} aria-label={`Steps on ${preset.title}`}>
            {preset.steps(url).map((step, i) => <li key={i}>{step}</li>)}
          </ol>
          {preset.snippets(url, snippetSecret).map((snip) => (
            <div key={snip.label} style={s.snipWrap}>
              <div style={s.between}>
                <span style={s.snipLabel}>{snip.label}</span>
                <CopyButton text={snip.code} label={`Copy ${snip.label}`} />
              </div>
              <pre style={s.pre}><code>{snip.code}</code></pre>
            </div>
          ))}
        </Step>

        <Step n={3} title="Send a test event" done={Boolean(testResult) || source.fireCount > 0}>
          <p style={s.text}>
            Fire a sample {preset.title} alert through this source to verify the workflow starts cleanly.
          </p>
          <div style={s.row}>
            <DSButton size="sm" variant="primary" disabled={testing} onClick={sendTest}>
              {testing ? 'Sending…' : 'Send test event'}
            </DSButton>
            {testResult?.workflowName && (
              <span role="status" style={s.ok}>
                Started{' '}
                <Link to={workflowPath(testResult.namespace, testResult.workflowName)} style={s.link}>
                  {testResult.workflowName}
                </Link>
              </span>
            )}
            {testResult?.runName && (
              <span role="status" style={s.ok}>
                Started{' '}
                <Link to={liveRunPath(testResult.namespace, testResult.runName)} style={s.link}>
                  {testResult.runName}
                </Link>
              </span>
            )}
          </div>
          {testError && <p role="alert" style={field.error}>{testError}</p>}
        </Step>
      </ol>
    </div>
  )
}

function Step({ n, title, done, children }: { n: number; title: string; done: boolean; children: ReactNode }) {
  return (
    <li style={s.step} aria-label={`Step ${n}: ${title}`}>
      <div style={s.row}>
        <span style={{ ...s.num, ...(done ? s.numDone : {}) }} aria-hidden="true">{done ? '✓' : n}</span>
        <span style={s.stepTitle}>{title}{done && <span style={s.srOnly}> (done)</span>}</span>
      </div>
      {children}
    </li>
  )
}

const s: Record<string, CSSProperties> = {
  wrap: { display: 'flex', flexDirection: 'column', gap: 10, borderTop: '1px solid var(--ds-border)', paddingTop: 10 },
  between: { display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 },
  steps: { listStyle: 'none', margin: 0, padding: 0, display: 'flex', flexDirection: 'column', gap: 10 },
  step: { border: '1px solid var(--ds-border)', borderRadius: DESIGN.radii.md, padding: 12, display: 'flex', flexDirection: 'column', gap: 8, minWidth: 0 },
  row: { display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' },
  num: { width: 22, height: 22, borderRadius: '50%', border: '1px solid var(--ds-border)', display: 'inline-flex', alignItems: 'center', justifyContent: 'center', fontSize: 12, fontWeight: 700, flexShrink: 0 },
  numDone: { color: ds.success, border: `1px solid ${ds.success}` },
  stepTitle: { fontSize: 13, fontWeight: 600, color: ds.textPrimary },
  text: { margin: 0, fontSize: 12, color: ds.textSecondary },
  warn: { margin: 0, fontSize: 12, color: ds.warning },
  ok: { margin: 0, fontSize: 12, color: ds.success },
  link: { color: ds.accent, fontWeight: 600, textDecoration: 'underline' },
  platformSteps: { margin: '4px 0 0', paddingLeft: 18, fontSize: 12, color: ds.textSecondary, display: 'flex', flexDirection: 'column', gap: 4 },
  code: { fontFamily: DESIGN.font.mono, fontSize: 12, background: 'var(--ds-muted-bg)', padding: '4px 8px', borderRadius: DESIGN.radii.md, wordBreak: 'break-all' },
  secretBox: { border: `1px solid ${ds.warning}`, borderRadius: DESIGN.radii.md, padding: 10, display: 'flex', flexDirection: 'column', gap: 6 },
  secretTitle: { margin: 0, fontSize: 12, fontWeight: 600, color: ds.warning },
  snipWrap: { display: 'flex', flexDirection: 'column', gap: 4 },
  snipLabel: { fontSize: 11, fontWeight: 600, color: ds.textMuted },
  pre: { margin: 0, fontFamily: DESIGN.font.mono, fontSize: 11, background: 'var(--ds-muted-bg)', padding: '8px 10px', borderRadius: DESIGN.radii.md, overflowX: 'auto', whiteSpace: 'pre-wrap', wordBreak: 'break-all' },
  srOnly: { position: 'absolute', width: 1, height: 1, overflow: 'hidden', clip: 'rect(0 0 0 0)', whiteSpace: 'nowrap' },
}

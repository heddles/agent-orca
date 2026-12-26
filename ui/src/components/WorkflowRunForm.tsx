/**
 * WorkflowRunForm — "Run workflow" for a `mode: template` workflow: one typed input per
 * declared parameter, then start a run and open it.
 */
import { useState, type CSSProperties } from 'react'
import { useNavigate } from 'react-router'
import { runWorkflowTemplate, type WorkflowParameter } from '../api/sse'
import { workflowPath } from '../lib/routes'
import { useViewport } from '../lib/viewport'

interface Props {
  namespace: string
  name: string
  parameters: WorkflowParameter[]
}

/** Parameters that may hold a document (an alert) get a multiline box. */
const isLong = (p: WorkflowParameter) => (p.maxLength ?? 8192) > 256 && !p.enum?.length && (p.type ?? 'string') === 'string'

export function WorkflowRunForm({ namespace, name, parameters }: Props) {
  const { isPhone } = useViewport()
  const navigate = useNavigate()
  const [values, setValues] = useState<Record<string, string>>(() =>
    Object.fromEntries(parameters.map((p) => [p.name, p.default ?? ''])),
  )
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const set = (k: string, v: string) => setValues((prev) => ({ ...prev, [k]: v }))
  const missing = parameters.some((p) => p.required && p.default === undefined && !values[p.name]?.trim())

  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError(null)
    const supplied = Object.fromEntries(Object.entries(values).filter(([, v]) => v !== ''))
    runWorkflowTemplate(namespace, name, supplied)
      .then((r) => navigate(workflowPath(r.namespace, r.name)))
      .catch((err: unknown) => setError(err instanceof Error ? err.message : String(err)))
      .finally(() => setBusy(false))
  }

  return (
    <form onSubmit={submit} style={isPhone ? { ...s.form, padding: '14px 12px', maxWidth: '100%' } : s.form} aria-label="Run workflow">
      <div style={s.title}>Run this workflow</div>
      {parameters.length === 0 && <div style={s.hint}>This template takes no parameters.</div>}
      {parameters.map((p) => {
        const id = `wfp-${p.name}`
        return (
          <label key={p.name} htmlFor={id} style={s.field}>
            <span style={s.label}>
              {p.name}{p.required && p.default === undefined ? ' *' : ''}
              <span style={s.type}> {p.type ?? 'string'}</span>
            </span>
            {p.description && <span style={s.hint}>{p.description}</span>}
            {p.type === 'boolean' ? (
              <select id={id} value={values[p.name]} onChange={(e) => set(p.name, e.target.value)} style={s.input}>
                <option value="">(default)</option>
                <option value="true">true</option>
                <option value="false">false</option>
              </select>
            ) : p.enum?.length ? (
              <select id={id} value={values[p.name]} onChange={(e) => set(p.name, e.target.value)} style={s.input}>
                <option value="">{p.required && p.default === undefined ? 'Choose…' : '(default)'}</option>
                {p.enum.map((o) => <option key={o} value={o}>{o}</option>)}
              </select>
            ) : isLong(p) ? (
              <textarea id={id} rows={6} value={values[p.name]} onChange={(e) => set(p.name, e.target.value)} style={{ ...s.input, fontFamily: 'ui-monospace, Menlo, monospace' }} />
            ) : (
              <input
                id={id}
                type={p.type === 'integer' ? 'number' : 'text'}
                value={values[p.name]}
                onChange={(e) => set(p.name, e.target.value)}
                style={s.input}
              />
            )}
          </label>
        )
      })}
      <div style={{ ...s.row, flexWrap: 'wrap' }}>
        <button
          type="submit"
          disabled={busy || missing}
          style={{ ...s.btn, ...(isPhone ? { minHeight: 44, padding: '10px 18px' } : {}), opacity: busy || missing ? 0.5 : 1 }}
        >
          {busy ? 'Starting…' : 'Run workflow'}
        </button>
        {error && <span role="alert" style={s.error}>{error}</span>}
      </div>
    </form>
  )
}

const s: Record<string, CSSProperties> = {
  form: {
    background: 'var(--ds-surface)', border: '1px solid var(--ds-border)', borderRadius: 12,
    padding: '16px 20px', display: 'flex', flexDirection: 'column', gap: 12, maxWidth: 640,
  },
  title: { fontSize: 13, fontWeight: 700, color: 'var(--ds-text-primary)' },
  field: { display: 'flex', flexDirection: 'column', gap: 4 },
  label: { fontSize: 12, fontWeight: 600, color: 'var(--ds-text-primary)' },
  type: { fontWeight: 400, color: 'var(--ds-text-muted)' },
  hint: { fontSize: 11, color: 'var(--ds-text-muted)' },
  input: {
    padding: '8px 10px', borderRadius: 8, border: '1px solid var(--ds-border)',
    background: 'var(--ds-bg)', color: 'var(--ds-text-primary)', fontSize: 13,
  },
  row: { display: 'flex', alignItems: 'center', gap: 12 },
  btn: {
    padding: '8px 16px', borderRadius: 8, border: 'none', background: 'var(--ds-accent)',
    color: '#fff', fontWeight: 600, fontSize: 13, cursor: 'pointer',
  },
  error: { color: 'var(--ds-error)', fontSize: 12 },
}

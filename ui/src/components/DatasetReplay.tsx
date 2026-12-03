/**
 * DatasetReplay — feed cases from an existing evaluation dataset into an AgentWorkflow
 * template, just like an Event Source does. Works in two places:
 *   1. On a Dataset page (DatasetReplayDialog): dataset is fixed, pick a workflow template.
 *   2. On a Workflow Template page (DatasetReplayForm): workflow template is fixed, pick a dataset.
 */
import { useEffect, useState, type CSSProperties } from 'react'
import { Link } from 'react-router'
import {
  describeEvalError, listDatasets, replayDatasetToWorkflow,
  type DatasetReplayResponse, type EvalDataset,
} from '../api/evals'
import { listWorkflows, type AgentWorkflowSummary, type WorkflowParameter } from '../api/sse'
import { DESIGN, ds } from '../lib/designSystem'
import { Dialog } from '../lib/dialog'
import { DSButton } from '../lib/primitives'
import { workflowPath } from '../lib/routes'
import { Field, field } from './BuilderParts'

interface FormProps {
  /** Fixed dataset (when opened from a Dataset page). */
  dataset?: EvalDataset
  /** Fixed workflow template (when embedded on a Workflow Template page). */
  workflowTemplate?: { namespace: string; name: string; parameters?: WorkflowParameter[] }
  onClose?: () => void
}

export function DatasetReplayForm({ dataset, workflowTemplate, onClose }: FormProps) {
  const [datasets, setDatasets] = useState<EvalDataset[]>([])
  const [templates, setTemplates] = useState<AgentWorkflowSummary[]>([])
  const [datasetId, setDatasetId] = useState(dataset ? String(dataset.id) : '')
  const [tplKey, setTplKey] = useState(workflowTemplate ? `${workflowTemplate.namespace}/${workflowTemplate.name}` : '')
  const [targetParam, setTargetParam] = useState(() =>
    workflowTemplate?.parameters?.length === 1 ? workflowTemplate.parameters[0].name : '',
  )
  const [limit, setLimit] = useState('5')
  const [tag, setTag] = useState('')
  const [inputPath, setInputPath] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [result, setResult] = useState<DatasetReplayResponse | null>(null)

  useEffect(() => {
    if (!dataset) {
      listDatasets({ namespace: workflowTemplate?.namespace })
        .then((list) => {
          setDatasets(list)
          if (list.length === 1) setDatasetId(String(list[0].id))
        })
        .catch(() => setDatasets([]))
    }
  }, [dataset, workflowTemplate?.namespace])

  useEffect(() => {
    if (!workflowTemplate) {
      listWorkflows(dataset?.namespace ?? '', { mode: 'template' })
        .then((list) => {
          setTemplates(list)
          if (list.length === 1) {
            setTplKey(`${list[0].namespace}/${list[0].name}`)
            if (list[0].parameters?.length === 1) setTargetParam(list[0].parameters[0].name)
          }
        })
        .catch(() => setTemplates([]))
    }
  }, [dataset?.namespace, workflowTemplate])

  const selectedTpl = workflowTemplate
    ? { namespace: workflowTemplate.namespace, name: workflowTemplate.name, parameters: workflowTemplate.parameters ?? [] }
    : templates.find((t) => `${t.namespace}/${t.name}` === tplKey)
  const params = selectedTpl?.parameters ?? []

  useEffect(() => {
    if (params.length === 1) {
      setTargetParam(params[0].name)
    } else if (params.length > 1 && !params.some((p) => p.name === targetParam)) {
      setTargetParam(params[0].name)
    }
  }, [tplKey, params.length]) // eslint-disable-line react-hooks/exhaustive-deps

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    const dsId = dataset ? dataset.id : Number(datasetId)
    if (!dsId) { setError('Pick a dataset.'); return }
    if (!selectedTpl) { setError('Pick a workflow template.'); return }
    const limitNum = Number(limit)
    if (!Number.isInteger(limitNum) || limitNum < 1 || limitNum > 50) {
      setError('Cases to replay must be a whole number between 1 and 50.')
      return
    }
    setBusy(true)
    setError('')
    setResult(null)
    try {
      const res = await replayDatasetToWorkflow(dsId, {
        namespace: selectedTpl.namespace,
        workflowTemplate: selectedTpl.name,
        targetParam: targetParam.trim() || undefined,
        inputPath: inputPath.trim() || undefined,
        limit: limitNum,
        tag: tag.trim() || undefined,
      })
      setResult(res)
    } catch (err) {
      setError(describeEvalError(err))
    } finally {
      setBusy(false)
    }
  }

  return (
    <form onSubmit={submit} noValidate style={s.form} aria-label="Replay dataset into workflow">
      <p style={s.lead}>
        Send cases from an existing dataset into a workflow template as live runs — just like an event source.
      </p>
      {!dataset && (
        <Field label="Dataset" help="Cases from this dataset will be sent into the workflow.">
          {(p) => (
            <select {...p} style={field.control} value={datasetId} onChange={(e) => setDatasetId(e.target.value)}>
              <option value="">Choose a dataset…</option>
              {datasets.map((d) => (
                <option key={d.id} value={d.id}>{d.name} ({d.caseCount} cases)</option>
              ))}
            </select>
          )}
        </Field>
      )}
      {!workflowTemplate && (
        <Field label="Workflow template" help="Each case starts a run of this template.">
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
        <Field label="Target parameter" help="Which template parameter receives each case's input.">
          {(p) => (
            <select {...p} style={field.control} value={targetParam} onChange={(e) => setTargetParam(e.target.value)}>
              {params.map((param) => <option key={param.name} value={param.name}>{param.name}</option>)}
            </select>
          )}
        </Field>
      )}
      <div style={s.grid}>
        <Field label="Cases to replay" help="1 to 50 cases per batch.">
          {(p) => <input {...p} type="number" min={1} max={50} style={field.control} value={limit} onChange={(e) => setLimit(e.target.value)} />}
        </Field>
        <Field label="Tag filter (optional)" help="Only cases with this tag.">
          {(p) => <input {...p} style={field.control} value={tag} placeholder="e.g. malicious" onChange={(e) => setTag(e.target.value)} />}
        </Field>
      </div>
      <Field label="JSON field path (optional)" help="Leave empty to pass the full case input, or enter a dotted path like alert.body.">
        {(p) => <input {...p} style={field.control} value={inputPath} placeholder="e.g. alerts.0" onChange={(e) => setInputPath(e.target.value)} />}
      </Field>

      {error && <p role="alert" style={field.error}>{error}</p>}

      {result && (
        <div role="status" style={s.resultBox}>
          <div style={s.ok}>
            Started {result.started} workflow {result.started === 1 ? 'run' : 'runs'} on <strong>{result.workflowTemplate}</strong>:
          </div>
          <ul style={s.runList}>
            {result.runs.map((r) => (
              <li key={r.workflowName}>
                Case #{r.caseId} →{' '}
                <Link to={workflowPath(r.namespace, r.workflowName)} style={s.link}>
                  {r.workflowName}
                </Link>
              </li>
            ))}
          </ul>
          {result.errors && result.errors.length > 0 && (
            <div style={s.warn}>
              {result.errors.length} {result.errors.length === 1 ? 'case failed' : 'cases failed'}:{' '}
              {result.errors.map((e) => `#${e.caseId} (${e.error})`).join(', ')}
            </div>
          )}
        </div>
      )}

      <div style={s.row}>
        <DSButton type="submit" variant="primary" disabled={busy}>
          {busy ? 'Replaying…' : 'Replay into workflow'}
        </DSButton>
        {onClose && <DSButton type="button" variant="ghost" onClick={onClose}>Close</DSButton>}
      </div>
    </form>
  )
}

export function DatasetReplayDialog({ dataset, onClose }: { dataset: EvalDataset; onClose: () => void }) {
  return (
    <Dialog title={`Replay ${dataset.name} into workflow`} onClose={onClose} width={540}>
      <DatasetReplayForm dataset={dataset} onClose={onClose} />
    </Dialog>
  )
}

const s: Record<string, CSSProperties> = {
  form: { display: 'flex', flexDirection: 'column', gap: 12, maxWidth: 640 },
  lead: { margin: 0, fontSize: 13, color: ds.textSecondary },
  grid: { display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 10 },
  row: { display: 'flex', gap: 8, alignItems: 'center' },
  resultBox: {
    border: '1px solid var(--ds-border)', borderRadius: DESIGN.radii.md,
    background: ds.surface, padding: 12, display: 'flex', flexDirection: 'column', gap: 6, fontSize: 12,
  },
  ok: { color: ds.success },
  warn: { color: ds.warning },
  runList: { margin: 0, paddingLeft: 18, display: 'flex', flexDirection: 'column', gap: 3, maxHeight: 180, overflowY: 'auto' },
  link: { color: ds.accent, fontWeight: 600, textDecoration: 'underline' },
}

/**
 * DatasetReplay — run an entire evaluation dataset through an AgentWorkflow template
 * in rolling batches (backed by a durable EvalExperiment so progress, cost, results,
 * and cancellation survive refreshes and restarts).
 *
 * Also provides DatasetRunsSection, a persistent, auto-polling table of runs attributed
 * to a dataset (shown on EvalDatasetDetail) or to a workflow template (shown on WorkflowView).
 */
import { useCallback, useEffect, useState, type CSSProperties } from 'react'
import { Link, useNavigate } from 'react-router'
import {
  describeEvalError, listDatasets, listExperiments, replayDatasetToWorkflow,
  type EvalDataset, type Experiment,
} from '../api/evals'
import { listWorkflows, type AgentWorkflowSummary, type WorkflowParameter } from '../api/sse'
import { ds } from '../lib/designSystem'
import { Dialog } from '../lib/dialog'
import { armWords, isActive, STATUS_VARIANT, STATUS_WORDS, usd, when } from '../lib/evalFormat'
import { Section } from '../lib/layout'
import { DSButton, DSChip } from '../lib/primitives'
import { experimentPath } from '../lib/routes'
import { Field, field } from './BuilderParts'
import { table, td, th } from './EvalDatasets'

const POLL_MS = 4000

interface FormProps {
  /** Fixed dataset (when opened from a Dataset page). */
  dataset?: EvalDataset
  /** Fixed workflow template (when embedded on a Workflow Template page). */
  workflowTemplate?: { namespace: string; name: string; parameters?: WorkflowParameter[] }
  onClose?: () => void
}

export function DatasetReplayForm({ dataset, workflowTemplate, onClose }: FormProps) {
  const navigate = useNavigate()
  const [datasets, setDatasets] = useState<EvalDataset[]>([])
  const [templates, setTemplates] = useState<AgentWorkflowSummary[]>([])
  const [datasetId, setDatasetId] = useState(dataset ? String(dataset.id) : '')
  const [tplKey, setTplKey] = useState(workflowTemplate ? `${workflowTemplate.namespace}/${workflowTemplate.name}` : '')
  const [targetParam, setTargetParam] = useState(() =>
    workflowTemplate?.parameters?.length === 1 ? workflowTemplate.parameters[0].name : '',
  )
  const [batchSize, setBatchSize] = useState('10')
  const [budgetUsd, setBudgetUsd] = useState('25')
  const [outputStep, setOutputStep] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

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

  const selectedDataset = dataset ?? datasets.find((d) => String(d.id) === datasetId)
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
    const batchNum = Number(batchSize)
    if (!Number.isInteger(batchNum) || batchNum < 1 || batchNum > 50) {
      setError('Batch size must be a whole number between 1 and 50.')
      return
    }
    const budgetNum = Number(budgetUsd)
    if (!(budgetNum > 0)) {
      setError('Budget must be more than zero.')
      return
    }
    setBusy(true)
    setError('')
    try {
      const res = await replayDatasetToWorkflow(dsId, {
        namespace: selectedTpl.namespace,
        workflowTemplate: selectedTpl.name,
        targetParam: targetParam.trim() || undefined,
        outputStep: outputStep.trim() || undefined,
        batchSize: batchNum,
        budgetUsd: budgetNum,
      })
      onClose?.()
      navigate(experimentPath(res.experimentId))
    } catch (err) {
      setError(describeEvalError(err))
      setBusy(false)
    }
  }

  return (
    <form onSubmit={submit} noValidate style={s.form} aria-label="Replay dataset into workflow">
      <p style={s.lead}>
        Runs every case{selectedDataset ? ` (${selectedDataset.caseCount} cases)` : ''} through the workflow template in rolling batches. Progress, cost, and per-case results are tracked persistently.
      </p>
      {!dataset && (
        <Field label="Dataset" help="Every case in this dataset will be run.">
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
        <Field label="Batch size (in flight)" help="Concurrent workflows kept running (1–50) until all cases finish.">
          {(p) => <input {...p} type="number" min={1} max={50} style={field.control} value={batchSize} onChange={(e) => setBatchSize(e.target.value)} />}
        </Field>
        <Field label="Budget cap (USD)" help="Hard spend cap across the whole dataset run.">
          {(p) => <input {...p} type="number" min={0.5} step={0.5} style={field.control} value={budgetUsd} onChange={(e) => setBudgetUsd(e.target.value)} />}
        </Field>
      </div>
      <Field label="Output step (optional)" help="Leave empty to capture the last step that succeeded.">
        {(p) => <input {...p} style={field.control} value={outputStep} placeholder="e.g. tier2" onChange={(e) => setOutputStep(e.target.value)} />}
      </Field>

      {error && <p role="alert" style={field.error}>{error}</p>}

      <div style={s.row}>
        <DSButton type="submit" variant="primary" disabled={busy}>
          {busy ? 'Starting…' : 'Start dataset run'}
        </DSButton>
        {onClose && <DSButton type="button" variant="ghost" onClick={onClose}>Cancel</DSButton>}
      </div>
    </form>
  )
}

export function DatasetReplayDialog({ dataset, onClose }: { dataset: EvalDataset; onClose: () => void }) {
  return (
    <Dialog title={`Run ${dataset.name} on workflow`} onClose={onClose} width={540}>
      <DatasetReplayForm dataset={dataset} onClose={onClose} />
    </Dialog>
  )
}

/**
 * Persistent, auto-polling table of dataset runs/experiments attributed either to one
 * dataset (`datasetId`) or to one workflow template (`workflowTemplate`).
 */
export function DatasetRunsSection({
  datasetId,
  workflowTemplate,
  namespace,
  title = 'Workflow & evaluation runs',
}: {
  datasetId?: number
  workflowTemplate?: string
  namespace?: string
  title?: string
}) {
  const [runs, setRuns] = useState<Experiment[] | null>(null)
  const [error, setError] = useState('')

  const load = useCallback(() => {
    let live = true
    listExperiments({ datasetId, namespace, limit: 50 })
      .then((res) => {
        if (!live) return
        const filtered = workflowTemplate
          ? res.experiments.filter((e) => e.arms.some((a) => a.kind === 'workflow' && a.workflowTemplate === workflowTemplate))
          : res.experiments
        setRuns(filtered)
        setError('')
      })
      .catch((e: unknown) => {
        if (live) { setError(describeEvalError(e)); setRuns((old) => old ?? []) }
      })
    return () => { live = false }
  }, [datasetId, workflowTemplate, namespace])

  useEffect(() => load(), [load])

  const anyActive = Boolean(runs?.some(isActive))
  useEffect(() => {
    if (!anyActive) return
    const id = setInterval(() => { load() }, POLL_MS)
    return () => clearInterval(id)
  }, [anyActive, load])

  return (
    <Section title={title}>
      {error && <p role="alert" style={field.error}>Could not load runs: {error}</p>}
      {!runs ? (
        <div role="status" style={{ color: ds.textMuted, fontSize: 13 }}>Loading runs…</div>
      ) : runs.length === 0 ? (
        !error && (
          <p style={{ margin: 0, fontSize: 13, color: ds.textSecondary }}>
            {workflowTemplate
              ? 'No dataset runs have been started on this template yet.'
              : 'No workflow or evaluation runs have been started on this dataset yet.'}
          </p>
        )
      ) : (
        <table style={table} aria-label={title}>
          <thead>
            <tr>
              <th style={th}>Run</th>
              <th style={th}>Status</th>
              <th style={th}>Target</th>
              <th style={th}>Progress</th>
              <th style={th}>Batch</th>
              <th style={th}>Spent</th>
              <th style={th}>Started</th>
            </tr>
          </thead>
          <tbody>
            {runs.map((e) => {
              const frac = e.resultsTotal > 0 ? Math.min(1, e.resultsDone / e.resultsTotal) : 0
              return (
                <tr key={e.id}>
                  <td style={td}>
                    <Link to={experimentPath(e.id)} style={s.link}>
                      {e.name || `Run #${e.id}`}
                    </Link>
                  </td>
                  <td style={td}>
                    <DSChip size="sm" variant={STATUS_VARIANT[e.status]}>{STATUS_WORDS[e.status] ?? e.status}</DSChip>
                  </td>
                  <td style={td}>{e.arms.map((a, i) => <div key={i}>{armWords(a)}</div>)}</td>
                  <td style={td}>
                    <div>{e.resultsDone} of {e.resultsTotal}</div>
                    <progress value={frac} max={1} style={{ width: 96, height: 6 }} />
                  </td>
                  <td style={td}>{e.concurrency ?? '-'}</td>
                  <td style={td}>{usd(e.spentUsd)} / {usd(e.budgetUsd)}</td>
                  <td style={td}>{when(e.startedAt ?? e.createdAt)}</td>
                </tr>
              )
            })}
          </tbody>
        </table>
      )}
    </Section>
  )
}

const s: Record<string, CSSProperties> = {
  form: { display: 'flex', flexDirection: 'column', gap: 12, maxWidth: 640 },
  lead: { margin: 0, fontSize: 13, color: ds.textSecondary },
  grid: { display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 10 },
  row: { display: 'flex', gap: 8, alignItems: 'center' },
  link: { color: ds.accent, fontWeight: 600, textDecoration: 'none' },
}

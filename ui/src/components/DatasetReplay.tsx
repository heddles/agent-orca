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
import { ScrollTable, Section } from '../lib/layout'
import { DSButton, DSChip } from '../lib/primitives'
import { experimentPath, experimentsListPath } from '../lib/routes'
import { useViewport } from '../lib/viewport'
import { Field, field } from './BuilderParts'
import { table as baseTable, td as baseTd, th } from './EvalDatasets'

// A run row has seven columns: on a phone the table scrolls sideways inside ScrollTable
// instead of squeezing every cell down to a few characters per line.
const table: CSSProperties = { ...baseTable, minWidth: 640 }
const td: CSSProperties = { ...baseTd, overflowWrap: 'break-word' }

const POLL_MS = 4000

interface FormProps {
  /** Fixed dataset (when opened from a Dataset page). */
  dataset?: EvalDataset
  /** Fixed workflow template (when embedded on a Workflow Template page). */
  workflowTemplate?: { namespace: string; name: string; parameters?: WorkflowParameter[] }
  onClose?: () => void
}

export function DatasetReplayForm({ dataset, workflowTemplate, onClose }: FormProps) {
  const { isPhone } = useViewport()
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
  const [outcomes, setOutcomes] = useState<OutcomeRow[]>([{ route: '', reference: '' }])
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
    const mapped = outcomesOf(outcomes)
    if (typeof mapped === 'string') {
      setError(mapped)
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
        decisionOutcomes: mapped,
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
      <div style={isPhone ? s.gridPhone : s.grid}>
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
      <DecisionOutcomesEditor rows={outcomes} onChange={setOutcomes} />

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

interface OutcomeRow { route: string; reference: string }

/**
 * Turns the editor rows into decisionOutcomes: undefined when none is filled in,
 * or a message when a row is half filled or a route repeats.
 */
export function outcomesOf(rows: OutcomeRow[]): Record<string, string> | undefined | string {
  const out: Record<string, string> = {}
  for (const r of rows) {
    const route = r.route.trim()
    const reference = r.reference.trim()
    if (!route && !reference) continue
    if (!route || !reference) return 'Each decision outcome needs both a route and the reference it counts as.'
    if (route in out) return `The route "${route}" is mapped twice.`
    out[route] = reference
  }
  return Object.keys(out).length > 0 ? out : undefined
}

/**
 * Decision outcomes: when a decision step ends a case (for example a classifier
 * routes it to "close"), the output is a route label, not an answer the dataset's
 * graders can check. Each row says which case reference that route stands for.
 */
function DecisionOutcomesEditor({ rows, onChange }: { rows: OutcomeRow[]; onChange: (rows: OutcomeRow[]) => void }) {
  const { isPhone } = useViewport()
  const set = (i: number, patch: Partial<OutcomeRow>) => onChange(rows.map((r, j) => (j === i ? { ...r, ...patch } : r)))
  return (
    <fieldset style={s.fieldset}>
      <legend style={s.legend}>Decision outcomes (optional)</legend>
      <p style={s.help}>
        When a decision step ends a case, its output is a route such as <code>close</code>, not an answer. Say which
        reference each route counts as: the case passes when it matches the case&apos;s reference, and the dataset&apos;s
        graders are not applied to the route. Unmapped routes fail.
      </p>
      {rows.map((r, i) => (
        <div key={i} style={isPhone ? s.outcomeRowPhone : s.outcomeRow}>
          <input
            aria-label={`Decision route ${i + 1}`}
            style={field.control}
            placeholder="route, e.g. close"
            value={r.route}
            onChange={(e) => set(i, { route: e.target.value })}
          />
          <span aria-hidden="true" style={s.arrow}>counts as</span>
          <input
            aria-label={`Reference for route ${i + 1}`}
            style={field.control}
            placeholder="reference, e.g. benign"
            value={r.reference}
            onChange={(e) => set(i, { reference: e.target.value })}
          />
          {rows.length > 1 && (
            <DSButton type="button" variant="ghost" aria-label={`Remove decision outcome ${i + 1}`} onClick={() => onChange(rows.filter((_, j) => j !== i))}>
              Remove
            </DSButton>
          )}
        </div>
      ))}
      <div>
        <DSButton type="button" variant="ghost" onClick={() => onChange([...rows, { route: '', reference: '' }])}>
          Add outcome
        </DSButton>
      </div>
    </fieldset>
  )
}

export function DatasetReplayDialog({ dataset, onClose }: { dataset: EvalDataset; onClose: () => void }) {
  return (
    <Dialog title={`Run ${dataset.name} on workflow`} onClose={onClose} width={540}>
      <DatasetReplayForm dataset={dataset} onClose={onClose} />
    </Dialog>
  )
}

/** How many runs the preview shows; the rest are in the experiments list it links to. */
export const RUNS_PREVIEW = 5

/**
 * The most recent dataset runs (experiments) of one dataset (`datasetId`) or one
 * workflow template (`workflowTemplate`), auto-polling while one is active. It is a
 * preview: the experiments list under Evaluate is the one place for all of them,
 * and the section links there, narrowed to this dataset or template.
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
  const [total, setTotal] = useState(0)
  const [error, setError] = useState('')
  const allPath = experimentsListPath(workflowTemplate ? { kind: 'workflow', template: workflowTemplate } : { datasetId })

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
        setTotal(filtered.length)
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
    <Section
      title={title}
      actions={<Link to={allPath} style={s.link}>{total > RUNS_PREVIEW ? `See all ${total} in Experiments` : 'See in Experiments'}</Link>}
    >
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
        <ScrollTable ariaLabel={title}>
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
              {runs.slice(0, RUNS_PREVIEW).map((e) => {
                const frac = e.resultsTotal > 0 ? Math.min(1, e.resultsDone / e.resultsTotal) : 0
                return (
                  <tr key={e.id}>
                    <td style={td}>
                      <Link to={experimentPath(e.id)} style={s.link}>
                        {e.name || `Run #${e.id}`}
                      </Link>
                    </td>
                    <td style={{ ...td, whiteSpace: 'nowrap' }}>
                      <DSChip size="sm" variant={STATUS_VARIANT[e.status]}>{STATUS_WORDS[e.status] ?? e.status}</DSChip>
                    </td>
                    <td style={td}>{e.arms.map((a, i) => <div key={i}>{armWords(a)}</div>)}</td>
                    <td style={{ ...td, whiteSpace: 'nowrap' }}>
                      <div>{e.resultsDone} of {e.resultsTotal}</div>
                      <progress value={frac} max={1} style={{ width: 96, height: 6 }} />
                    </td>
                    <td style={{ ...td, whiteSpace: 'nowrap' }}>{e.concurrency ?? '-'}</td>
                    <td style={{ ...td, whiteSpace: 'nowrap' }}>{usd(e.spentUsd)} / {usd(e.budgetUsd)}</td>
                    <td style={{ ...td, whiteSpace: 'nowrap' }}>{when(e.startedAt ?? e.createdAt)}</td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        </ScrollTable>
      )}
    </Section>
  )
}

const s: Record<string, CSSProperties> = {
  form: { display: 'flex', flexDirection: 'column', gap: 12, maxWidth: 640 },
  lead: { margin: 0, fontSize: 13, color: ds.textSecondary },
  grid: { display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 10 },
  gridPhone: { display: 'grid', gridTemplateColumns: '1fr', gap: 10 },
  row: { display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' },
  link: { color: ds.accent, fontWeight: 600, textDecoration: 'none' },
  fieldset: { border: `1px solid ${ds.border}`, borderRadius: 6, padding: '8px 10px', display: 'flex', flexDirection: 'column', gap: 6, margin: 0, minWidth: 0 },
  legend: { fontSize: 13, fontWeight: 600, padding: '0 4px' },
  help: { margin: 0, fontSize: 12, color: ds.textSecondary },
  outcomeRow: { display: 'grid', gridTemplateColumns: '1fr auto 1fr auto', gap: 6, alignItems: 'center' },
  outcomeRowPhone: { display: 'grid', gridTemplateColumns: '1fr', gap: 6, alignItems: 'stretch' },
  arrow: { fontSize: 12, color: ds.textMuted },
}

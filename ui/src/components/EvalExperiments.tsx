/** Evaluate, experiments: the list, and the wizard that queues a new one. */
import { useCallback, useEffect, useState, type CSSProperties } from 'react'
import { Link, useSearchParams } from 'react-router'
import { ApiError, type MissingRef } from '../api/builder'
import { getCatalog, type CatalogEntry } from '../api/catalog'
import {
  createExperiment, describeEvalError, listDatasets, listExperiments,
  type EvalDataset, type Experiment, type ExperimentArm,
} from '../api/evals'
import { listRevisions, type RevisionSummary } from '../api/revisions'
import { listModelProviders, listWorkflows, type AgentWorkflowSummary, type ModelProviderSummary } from '../api/sse'
import { canWriteEvals, useRoles } from '../lib/access'
import { Dialog } from '../lib/dialog'
import { DESIGN, ds } from '../lib/designSystem'
import { armWords, isActive, STATUS_VARIANT, STATUS_WORDS, usd, when } from '../lib/evalFormat'
import { ICON } from '../lib/icons'
import { EmptyState, Page, ScrollTable } from '../lib/layout'
import { useNamespace } from '../lib/namespace'
import { DSButton, DSChip } from '../lib/primitives'
import { experimentPath, experimentsListPath, type ExperimentFilter } from '../lib/routes'
import { useViewport } from '../lib/viewport'
import { Field, field } from './BuilderParts'
import { actionsRow, table, td, th } from './EvalDatasets'

const POLL_MS = 5000

const KIND_WORDS: { kind?: ExperimentFilter['kind']; label: string }[] = [
  { label: 'All' },
  { kind: 'agent', label: 'Agents' },
  { kind: 'workflow', label: 'Workflows' },
  { kind: 'decisionModel', label: 'Decision models' },
]

/** The filter in the URL (?kind=, ?template=, ?dataset=), so other pages can link to a narrowed list. */
export function filterFromParams(p: URLSearchParams): ExperimentFilter {
  const kind = p.get('kind')
  const dataset = Number(p.get('dataset'))
  return {
    kind: kind === 'agent' || kind === 'workflow' || kind === 'decisionModel' ? kind : undefined,
    template: p.get('template') || undefined,
    datasetId: Number.isInteger(dataset) && dataset > 0 ? dataset : undefined,
  }
}

/** Whether an experiment matches the filter. An arm with no kind is an agent arm. */
export function matchesFilter(e: Experiment, f: ExperimentFilter): boolean {
  if (f.kind && !e.arms.some((a) => (a.kind ?? 'agent') === f.kind)) return false
  if (f.template && !e.arms.some((a) => a.kind === 'workflow' && a.workflowTemplate === f.template)) return false
  if (f.datasetId && e.datasetId !== f.datasetId) return false
  return true
}

export function EvalExperiments() {
  const { namespace } = useNamespace()
  const { isPhone } = useViewport()
  const roles = useRoles()
  const writable = canWriteEvals(roles)
  const [params, setParams] = useSearchParams()
  const filter = filterFromParams(params)
  const [experiments, setExperiments] = useState<Experiment[] | null>(null)
  const [error, setError] = useState('')
  const [creating, setCreating] = useState(false)

  const load = useCallback(() => {
    let live = true
    listExperiments({ namespace: namespace || undefined, datasetId: filter.datasetId, limit: 100 })
      .then((r) => { if (live) { setExperiments(r.experiments); setError('') } })
      .catch((e: unknown) => { if (live) { setError(describeEvalError(e)); setExperiments((old) => old ?? []) } })
    return () => { live = false }
  }, [namespace, filter.datasetId])
  const shown = experiments?.filter((e) => matchesFilter(e, filter)) ?? null
  const narrowed = Boolean(filter.kind || filter.template || filter.datasetId)
  const setFilter = (next: ExperimentFilter) => setParams(new URL(experimentsListPath(next), 'http://x').searchParams, { replace: true })
  useEffect(() => load(), [load])

  const anyActive = !!experiments?.some(isActive)
  useEffect(() => {
    if (!anyActive) return
    const t = setInterval(() => { load() }, POLL_MS)
    return () => clearInterval(t)
  }, [anyActive, load])

  return (
    <Page>
      <div style={{ padding: isPhone ? '12px 16px 24px' : '0 24px 24px' }}>
        <div
          style={
            isPhone
              ? { display: 'flex', flexDirection: 'column', alignItems: 'stretch', gap: 10, marginBottom: 12 }
              : { display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 12, marginBottom: 12 }
          }
        >
          <p style={{ margin: 0, fontSize: 13, color: ds.textSecondary }}>
            An experiment runs one to four versions of an agent, workflow template, or decision model over a dataset and measures how often each gives a good answer.
          </p>
          {writable && (
            <div style={isPhone ? { display: 'flex' } : { flexShrink: 0 }}>
              <DSButton variant="primary" onClick={() => setCreating(true)}>New experiment</DSButton>
            </div>
          )}
        </div>
        <div style={filterRow}>
          <div role="group" aria-label="Experiment type" style={{ display: 'flex', gap: 4, flexWrap: 'wrap' }}>
            {KIND_WORDS.map((k) => (
              <DSButton key={k.label} size="sm" variant={filter.kind === k.kind ? 'secondary' : 'ghost'} aria-pressed={filter.kind === k.kind}
                onClick={() => setFilter({ ...filter, kind: k.kind })}>
                {k.label}
              </DSButton>
            ))}
          </div>
          {filter.template && (
            <DSButton size="sm" variant="ghost" aria-label={`Stop filtering by workflow ${filter.template}`} onClick={() => setFilter({ ...filter, template: undefined })}>
              Workflow: {filter.template} ×
            </DSButton>
          )}
          {filter.datasetId && (
            <DSButton size="sm" variant="ghost" aria-label={`Stop filtering by dataset ${filter.datasetId}`} onClick={() => setFilter({ ...filter, datasetId: undefined })}>
              Dataset #{filter.datasetId} ×
            </DSButton>
          )}
        </div>
        {error && <div role="alert" style={{ color: ds.error, fontSize: 13, marginBottom: 12 }}>Could not load experiments: {error}</div>}
        {!shown ? (
          <div role="status" style={{ color: ds.textMuted, fontSize: 13 }}>Loading experiments…</div>
        ) : shown.length === 0 && narrowed ? (
          !error && (
            <p style={{ fontSize: 13, color: ds.textSecondary }}>
              No experiments match. <Link to={experimentsListPath()} style={{ color: ds.accent }}>Show all experiments</Link>
            </p>
          )
        ) : shown.length === 0 ? (
          !error && (
            <EmptyState icon={ICON.chart} title="No experiments yet">
              {writable
                ? 'Start one to compare a new version of an agent, or a different model, with the current one on your dataset. To run a whole dataset through a workflow, use Replay into workflow on the dataset page.'
                : 'No experiments have been run in this workspace. A builder can start one.'}
            </EmptyState>
          )
        ) : isPhone ? (
          <ul aria-label="Experiments" style={expCardList}>
            {shown.map((e) => (
              <li key={e.id} style={expCard}>
                <div style={expCardTop}>
                  <Link to={experimentPath(e.id)} style={expCardLink}>{e.name || `Experiment ${e.id}`}</Link>
                  <DSChip size="sm" variant={STATUS_VARIANT[e.status]}>{STATUS_WORDS[e.status] ?? e.status}</DSChip>
                </div>
                <div style={expCardMeta}>
                  <span>#{e.id}</span>
                  <span>·</span>
                  <span>{e.namespace}</span>
                  <span>·</span>
                  <span>{e.resultsDone} of {e.resultsTotal}</span>
                  <span>·</span>
                  <span>{usd(e.spentUsd)} of {usd(e.budgetUsd)}</span>
                </div>
                {e.arms.length > 0 && (
                  <div style={{ fontSize: 12, color: ds.textSecondary, display: 'flex', flexDirection: 'column', gap: 2 }}>
                    {e.arms.map((a, i) => <div key={i} style={{ overflowWrap: 'anywhere' }}>{armWords(a)}</div>)}
                  </div>
                )}
                <div style={{ fontSize: 11, color: ds.textMuted }}>{when(e.startedAt ?? e.createdAt)}</div>
              </li>
            ))}
          </ul>
        ) : (
          <ScrollTable ariaLabel="Experiments">
            <table style={table}>
              <thead>
                <tr>
                  <th style={th}>Experiment</th><th style={th}>Status</th><th style={th}>Versions compared</th>
                  <th style={th}>Progress</th><th style={th}>Spent</th><th style={th}>Started</th>
                </tr>
              </thead>
              <tbody>
                {shown.map((e) => (
                  <tr key={e.id}>
                    <td style={td}>
                      <Link to={experimentPath(e.id)} style={{ color: ds.accent, fontWeight: 600, textDecoration: 'none' }}>{e.name || `Experiment ${e.id}`}</Link>
                      <div style={{ fontSize: 12, color: ds.textSecondary }}>#{e.id} · {e.namespace}</div>
                    </td>
                    <td style={{ ...td, whiteSpace: 'nowrap' }}><DSChip size="sm" variant={STATUS_VARIANT[e.status]}>{STATUS_WORDS[e.status] ?? e.status}</DSChip></td>
                    <td style={td}>{e.arms.map((a, i) => <div key={i}>{armWords(a)}</div>)}</td>
                    <td style={{ ...td, whiteSpace: 'nowrap' }}>{e.resultsDone} of {e.resultsTotal}</td>
                    <td style={{ ...td, whiteSpace: 'nowrap' }}>{usd(e.spentUsd)} of {usd(e.budgetUsd)}</td>
                    <td style={{ ...td, whiteSpace: 'nowrap' }}>{when(e.startedAt ?? e.createdAt)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </ScrollTable>
        )}
        {creating && <NewExperimentDialog defaultNamespace={namespace} onClose={() => setCreating(false)} onCreated={() => { setCreating(false); load() }} />}
      </div>
    </Page>
  )
}

const filterRow = { display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap', marginBottom: 12 } as const
const expCardList: CSSProperties = { listStyle: 'none', margin: 0, padding: 0, display: 'flex', flexDirection: 'column', gap: 10 }
const expCard: CSSProperties = {
  background: ds.surface, border: '1px solid var(--ds-border)', borderRadius: DESIGN.radii.xl,
  padding: 14, display: 'flex', flexDirection: 'column', gap: 6, minWidth: 0,
}
const expCardTop: CSSProperties = { display: 'flex', justifyContent: 'space-between', alignItems: 'flex-start', gap: 8, minWidth: 0 }
const expCardLink: CSSProperties = {
  color: ds.accent, fontWeight: 600, fontSize: 15, textDecoration: 'none', overflowWrap: 'anywhere',
  minHeight: 44, display: 'inline-flex', alignItems: 'center', flex: 1, minWidth: 0,
}
const expCardMeta: CSSProperties = { display: 'flex', flexWrap: 'wrap', gap: 6, fontSize: 12, color: ds.textMuted }

type ArmKind = 'live' | 'revision' | 'model' | 'workflow' | 'decisionModel'
interface ArmDraft {
  label: string
  kind: ArmKind
  agent: string
  revision: string
  modelProvider: string
  workflowTemplate?: string
  inputParam?: string
  outputStep?: string
  questionType?: 'noul' | 'choice' | 'score'
  instructions?: string
  criteriaJson?: string
  scaleCsv?: string
  noulThreshold?: string
  lowLabel?: string
  highLabel?: string
}
const newArm = (kind: ArmKind = 'live', agent = ''): ArmDraft => ({
  label: '',
  kind,
  agent,
  revision: '',
  modelProvider: '',
  workflowTemplate: '',
  inputParam: '',
  outputStep: '',
  questionType: 'noul',
  instructions: '',
  criteriaJson: '',
  scaleCsv: '',
  noulThreshold: '0.50',
  lowLabel: 'benign',
  highLabel: 'malicious',
})

export function armFromDraft(a: ArmDraft): ExperimentArm {
  const label = a.label.trim() || undefined
  if (a.kind === 'workflow') {
    const arm: ExperimentArm = { kind: 'workflow', workflowTemplate: a.workflowTemplate ?? '' }
    if (label) arm.label = label
    if (a.inputParam?.trim()) arm.inputParam = a.inputParam.trim()
    if (a.outputStep?.trim()) arm.outputStep = a.outputStep.trim()
    return arm
  }
  if (a.kind === 'decisionModel') {
    const qt = a.questionType ?? 'noul'
    const arm: ExperimentArm = {
      kind: 'decisionModel',
      modelProvider: a.modelProvider,
      question: {
        type: qt,
        instructions: a.instructions?.trim() || undefined,
      },
    }
    if (label) arm.label = label
    if (qt === 'choice' && a.criteriaJson?.trim()) {
      try { arm.question!.criteria = JSON.parse(a.criteriaJson) } catch { /* validated by armProblem */ }
    }
    if (qt === 'score' && a.scaleCsv?.trim()) {
      arm.question!.scale = a.scaleCsv.split(',').map((s) => s.trim()).filter(Boolean)
    }
    if (qt === 'noul' && a.lowLabel?.trim() && a.highLabel?.trim()) {
      arm.route = [
        { max: a.noulThreshold?.trim() || '0.50', output: a.lowLabel.trim() },
        { output: a.highLabel.trim() },
      ]
    }
    return arm
  }
  const arm: ExperimentArm = { agent: a.agent }
  if (label) arm.label = label
  if (a.kind === 'revision' && a.revision) arm.revision = Number(a.revision)
  if (a.kind === 'model' && a.modelProvider) arm.modelProvider = a.modelProvider
  return arm
}

const LABEL_RE = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/

function armProblem(a: ArmDraft): string {
  if (a.label && (a.label.length > 20 || !LABEL_RE.test(a.label))) return 'A label is lower case letters, digits and dashes, at most 20 characters.'
  if (a.kind === 'workflow') {
    if (!a.workflowTemplate) return 'Choose a workflow template.'
    return ''
  }
  if (a.kind === 'decisionModel') {
    const qt = a.questionType ?? 'noul'
    if (!a.modelProvider) return 'Choose a decision model provider.'
    if (qt === 'noul' && !a.instructions?.trim()) return 'Enter instructions for the yes/no decision.'
    if (qt === 'choice') {
      try {
        const c = JSON.parse(a.criteriaJson ?? '')
        if (!c || typeof c !== 'object' || Array.isArray(c) || Object.keys(c).length < 2) return 'Enter JSON criteria with at least two options.'
      } catch { return 'Criteria must be a JSON object mapping option keys to descriptions.' }
    }
    if (qt === 'score' && (a.scaleCsv ?? '').split(',').map((s) => s.trim()).filter(Boolean).length < 2) {
      return 'Enter at least two comma-separated scale levels.'
    }
    return ''
  }
  if (!a.agent) return 'Choose an agent.'
  if (a.kind === 'revision' && !a.revision) return 'Choose a saved version.'
  if (a.kind === 'model' && !a.modelProvider) return 'Choose a model.'
  return ''
}

const STEPS = ['What to run', 'Versions to compare', 'Limits'] as const

function NewExperimentDialog({ defaultNamespace, onClose, onCreated }: { defaultNamespace: string; onClose: () => void; onCreated: () => void }) {
  const [step, setStep] = useState(0)
  const [datasets, setDatasets] = useState<EvalDataset[] | null>(null)
  const [agents, setAgents] = useState<CatalogEntry[]>([])
  const [providers, setProviders] = useState<ModelProviderSummary[]>([])
  const [templates, setTemplates] = useState<AgentWorkflowSummary[]>([])
  const [loadError, setLoadError] = useState('')
  const [datasetId, setDatasetId] = useState('')
  const [name, setName] = useState('')
  const [arms, setArms] = useState<ArmDraft[]>([newArm('live'), newArm('revision')])
  const [repeats, setRepeats] = useState('1')
  const [budget, setBudget] = useState('5')
  const [runBudget, setRunBudget] = useState('')
  const [concurrency, setConcurrency] = useState('4')
  const [busy, setBusy] = useState(false)
  const [failure, setFailure] = useState('')
  const [missing, setMissing] = useState<(MissingRef & { arm?: string })[]>([])
  const [warnings, setWarnings] = useState<string[]>([])

  useEffect(() => {
    let live = true
    listDatasets({ namespace: defaultNamespace || undefined })
      .then((d) => { if (live) setDatasets(d) })
      .catch((e: unknown) => { if (live) { setLoadError(describeEvalError(e)); setDatasets([]) } })
    return () => { live = false }
  }, [defaultNamespace])

  const dataset = datasets?.find((d) => String(d.id) === datasetId)
  // The arms run in the dataset's workspace, so its agents and models are the choices.
  const armNamespace = dataset?.namespace ?? defaultNamespace
  useEffect(() => {
    let live = true
    getCatalog(armNamespace).then((c) => { if (live) setAgents(c.filter((a) => !a.template)) }).catch(() => {})
    listModelProviders(armNamespace).then((p) => { if (live) setProviders(p) }).catch(() => {})
    listWorkflows(armNamespace, { mode: 'template' }).then((w) => { if (live) setTemplates(w) }).catch(() => {})
    return () => { live = false }
  }, [armNamespace])
  const setArm = (i: number, patch: Partial<ArmDraft>) => setArms((old) => old.map((a, j) => (j === i ? { ...a, ...patch } : a)))

  // A dataset made for one agent suggests it for the arms that have none.
  const pickDataset = (id: string) => {
    setDatasetId(id)
    const d = datasets?.find((x) => String(x.id) === id)
    if (d?.agent) setArms((old) => old.map((a) => (a.agent ? a : { ...a, agent: d.agent! })))
  }

  const budgetNum = Number(budget)
  const limitsProblem =
    !(budgetNum > 0) ? 'The budget must be more than zero.'
      : runBudget && !(Number(runBudget) > 0) ? 'The cap for one run must be more than zero.'
      : !(Number.isInteger(Number(repeats)) && Number(repeats) >= 1 && Number(repeats) <= 5) ? 'Repeats is a whole number from 1 to 5.'
      : !(Number.isInteger(Number(concurrency)) && Number(concurrency) >= 1 && Number(concurrency) <= 50) ? 'Concurrency is a whole number from 1 to 50.'
      : ''
  const stepProblem = [
    datasetId ? '' : 'Choose a dataset.',
    arms.map(armProblem).find(Boolean) ?? '',
    limitsProblem,
  ]

  const submit = async () => {
    setBusy(true)
    setFailure('')
    setMissing([])
    try {
      const e = await createExperiment({
        datasetId: Number(datasetId),
        name: name.trim() || undefined,
        arms: arms.map(armFromDraft),
        repeats: Number(repeats),
        budgetUsd: budgetNum,
        runBudgetUsd: runBudget ? Number(runBudget) : undefined,
        concurrency: Number(concurrency),
      })
      if (e.warnings && e.warnings.length > 0) { setWarnings(e.warnings); setBusy(false); return }
      onCreated()
    } catch (err) {
      if (err instanceof ApiError && err.status === 422 && err.missing && err.missing.length > 0) {
        setMissing(err.missing)
        setFailure('Something the versions need is missing from the workspace.')
      } else if (err instanceof ApiError && err.status === 409) {
        setFailure(err.message || 'The dataset has no checks, or too many experiments are already queued or running. Wait for one to finish.')
      } else {
        setFailure(describeEvalError(err))
      }
      setBusy(false)
    }
  }

  if (warnings.length > 0) {
    return (
      <Dialog title="Experiment queued" onClose={onCreated}>
        <p style={{ margin: 0, fontSize: 13 }}>The experiment is queued. Please note:</p>
        <ul style={{ margin: 0, paddingLeft: 18, fontSize: 13, color: ds.warning }}>{warnings.map((w) => <li key={w}>{w}</li>)}</ul>
        <div style={actionsRow}><DSButton variant="primary" onClick={onCreated}>Done</DSButton></div>
      </Dialog>
    )
  }

  const last = step === STEPS.length - 1
  return (
    <Dialog title="New experiment" onClose={onClose} width={640}>
      <p style={{ margin: 0, fontSize: 12, color: ds.textSecondary }} aria-live="polite">Step {step + 1} of {STEPS.length}: {STEPS[step]}</p>
      {loadError && <p role="alert" style={field.error}>Could not load datasets: {loadError}</p>}
      <form onSubmit={(e) => { e.preventDefault(); if (last) { if (!stepProblem.some(Boolean)) void submit() } else if (!stepProblem[step]) setStep(step + 1) }} style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
        {step === 0 && (
          <>
            <Field label="Dataset" help="The cases to run. It is frozen at its current version when you start.">
              {(p) => datasets === null ? <span role="status" style={field.help}>Loading datasets…</span> : (
                <select {...p} style={field.control} value={datasetId} onChange={(e) => pickDataset(e.target.value)}>
                  <option value="">Choose a dataset…</option>
                  {datasets.map((d) => <option key={d.id} value={d.id}>{d.name} (version {d.version}, {d.caseCount} cases)</option>)}
                </select>
              )}
            </Field>
            {datasets !== null && datasets.length === 0 && !loadError && <p style={field.help}>There are no datasets yet. Create one under Datasets first.</p>}
            {dataset && dataset.caseCount === 0 && <p style={field.error}>This dataset has no cases yet.</p>}
            <Field label="Name (optional)">
              {(p) => <input {...p} style={field.control} value={name} onChange={(e) => setName(e.target.value)} />}
            </Field>
          </>
        )}
        {step === 1 && (
          <>
            <p style={field.help}>Use 1 to 4 versions: one to benchmark on its own, or two to four to compare against the first.</p>
            {arms.map((a, i) => (
              <ArmEditor key={i} index={i} arm={a} agents={agents} providers={providers} templates={templates}
                onChange={(patch) => setArm(i, patch)}
                onRemove={arms.length > 1 ? () => setArms((old) => old.filter((_, j) => j !== i)) : undefined} />
            ))}
            {arms.length < 4 && <DSButton type="button" size="sm" onClick={() => setArms((old) => [...old, newArm('model', old[0]?.agent ?? '')])}>Add a version</DSButton>}
          </>
        )}
        {step === 2 && (
          <>
            <Field label="Budget (USD)" help="A hard cap on what the runs and the judge may cost. The experiment stops when it is spent.">
              {(p) => <input {...p} type="number" min="0" step="0.5" style={field.control} value={budget} onChange={(e) => setBudget(e.target.value)} />}
            </Field>
            <Field label="Cap for one run (USD, optional)">
              {(p) => <input {...p} type="number" min="0" step="0.1" style={field.control} value={runBudget} onChange={(e) => setRunBudget(e.target.value)} />}
            </Field>
            <Field label="Repeats" help="Runs of each case on each version, 1 to 5. More repeats show how steady an answer is.">
              {(p) => <input {...p} type="number" min="1" max="5" style={field.control} value={repeats} onChange={(e) => setRepeats(e.target.value)} />}
            </Field>
            <Field label="Concurrency" help="Runs at the same time, 1 to 50.">
              {(p) => <input {...p} type="number" min="1" max="50" style={field.control} value={concurrency} onChange={(e) => setConcurrency(e.target.value)} />}
            </Field>
          </>
        )}
        {stepProblem[step] && <p style={field.help}>{stepProblem[step]}</p>}
        {failure && <p role="alert" style={field.error}>Could not start the experiment: {failure}</p>}
        {missing.length > 0 && <MissingRefs missing={missing} />}
        <div style={actionsRow}>
          <DSButton type="button" onClick={onClose}>Cancel</DSButton>
          {step > 0 && <DSButton type="button" onClick={() => setStep(step - 1)}>Back</DSButton>}
          {last
            ? <DSButton type="submit" variant="primary" disabled={busy || stepProblem.some(Boolean)}>Start experiment</DSButton>
            : <DSButton type="submit" variant="primary" disabled={!!stepProblem[step]}>Next</DSButton>}
        </div>
      </form>
    </Dialog>
  )
}

/** The 422 payload of a create call, readable: what each version needs that the workspace lacks. */
export function MissingRefs({ missing }: { missing: (MissingRef & { arm?: string })[] }) {
  return (
    <div role="group" aria-label="Missing from the workspace" style={{ border: '1px solid var(--ds-border)', borderRadius: 6, padding: 10 }}>
      <strong style={{ fontSize: 12 }}>Missing from the workspace</strong>
      <ul style={{ margin: '6px 0 0', paddingLeft: 18, fontSize: 12 }}>
        {missing.map((m, i) => (
          <li key={`${m.arm ?? ''}${m.kind}${m.name}${i}`}>
            {m.arm ? <>Version <strong>{m.arm}</strong> needs </> : 'Needs '}
            {m.kind} <strong>{m.name}</strong>
            {m.namespace ? ` in ${m.namespace}` : ''}.{' '}
            {m.alternatives.length > 0 ? `Available instead: ${m.alternatives.join(', ')}.` : 'Nothing similar is available; an administrator needs to add it.'}
          </li>
        ))}
      </ul>
    </div>
  )
}

function ArmEditor({ index, arm, agents, providers, templates, onChange, onRemove }: {
  index: number; arm: ArmDraft; agents: CatalogEntry[]; providers: ModelProviderSummary[]; templates: AgentWorkflowSummary[]
  onChange: (p: Partial<ArmDraft>) => void; onRemove?: () => void
}) {
  const { isPhone } = useViewport()
  const [revisions, setRevisions] = useState<RevisionSummary[]>([])
  const [revError, setRevError] = useState('')
  const entry = agents.find((a) => a.name === arm.agent)
  const ns = entry?.namespace
  useEffect(() => {
    if (arm.kind !== 'revision' || !arm.agent || !ns) return
    let live = true
    listRevisions('agents', ns, arm.agent, { limit: 50 })
      .then((p) => { if (live) { setRevisions(p.revisions); setRevError('') } })
      .catch((e: unknown) => { if (live) { setRevisions([]); setRevError(e instanceof Error ? e.message : String(e)) } })
    return () => { live = false }
  }, [arm.kind, arm.agent, ns])

  const chatProviders = providers.filter((p) => p.protocol !== 'decisions')
  const decisionProviders = providers.filter((p) => p.protocol === 'decisions')
  const selectedTpl = templates.find((t) => t.name === arm.workflowTemplate)
  const tplParams = selectedTpl?.parameters ?? []
  const problem = armProblem(arm)
  const n = index + 1
  const isAgent = arm.kind === 'live' || arm.kind === 'revision' || arm.kind === 'model'

  return (
    <fieldset style={{ border: '1px solid var(--ds-border)', borderRadius: 6, padding: 10, display: 'flex', flexDirection: 'column', gap: 8, margin: 0 }}>
      <legend style={{ fontSize: 12, fontWeight: 600 }}>{index === 0 ? 'Baseline (version 1)' : `Version ${n}`}</legend>
      <Field label={`Version ${n} runs`}>
        {(p) => (
          <select {...p} style={field.control} value={arm.kind} onChange={(e) => onChange({ kind: e.target.value as ArmKind, modelProvider: '' })}>
            <option value="live">The agent as it is now</option>
            <option value="revision">A saved version of the agent</option>
            <option value="model">The agent on a different model</option>
            <option value="workflow">A workflow template</option>
            <option value="decisionModel">A decision model</option>
          </select>
        )}
      </Field>
      {isAgent && (
        <Field label={`Version ${n} agent`}>
          {(p) => (
            <select {...p} style={field.control} value={arm.agent} onChange={(e) => onChange({ agent: e.target.value, revision: '' })}>
              <option value="">Choose an agent…</option>
              {agents.map((a) => <option key={`${a.namespace}/${a.name}`} value={a.name}>{a.name}</option>)}
            </select>
          )}
        </Field>
      )}
      {arm.kind === 'revision' && (
        <Field label={`Version ${n} saved version`} error={revError ? `Could not load saved versions: ${revError}` : ''}>
          {(p) => (
            <select {...p} style={field.control} value={arm.revision} onChange={(e) => onChange({ revision: e.target.value })}>
              <option value="">Choose a saved version…</option>
              {revisions.map((r) => <option key={r.revision} value={r.revision}>Revision {r.revision}{r.summary ? `: ${r.summary}` : ''}</option>)}
            </select>
          )}
        </Field>
      )}
      {arm.kind === 'model' && (
        <Field label={`Version ${n} model`}>
          {(p) => (
            <select {...p} style={field.control} value={arm.modelProvider} onChange={(e) => onChange({ modelProvider: e.target.value })}>
              <option value="">Choose a model…</option>
              {chatProviders.map((m) => <option key={`${m.namespace}/${m.name}`} value={m.name}>{m.name} ({m.litellmModel})</option>)}
            </select>
          )}
        </Field>
      )}
      {arm.kind === 'workflow' && (
        <>
          <Field label={`Version ${n} workflow template`}>
            {(p) => (
              <select
                {...p}
                style={field.control}
                value={arm.workflowTemplate}
                onChange={(e) => {
                  const tpl = templates.find((t) => t.name === e.target.value)
                  const single = tpl?.parameters?.length === 1 ? tpl.parameters[0].name : ''
                  onChange({ workflowTemplate: e.target.value, inputParam: single })
                }}
              >
                <option value="">Choose a workflow template…</option>
                {templates.map((t) => <option key={`${t.namespace}/${t.name}`} value={t.name}>{t.name}</option>)}
              </select>
            )}
          </Field>
          {tplParams.length > 1 && (
            <Field label={`Version ${n} input parameter`} help="Which template parameter receives each case's input.">
              {(p) => (
                <select {...p} style={field.control} value={arm.inputParam} onChange={(e) => onChange({ inputParam: e.target.value })}>
                  <option value="">Choose a parameter…</option>
                  {tplParams.map((param) => <option key={param.name} value={param.name}>{param.name}</option>)}
                </select>
              )}
            </Field>
          )}
          <Field label={`Version ${n} output step (optional)`} help="Leave empty to grade the last step that finished.">
            {(p) => <input {...p} style={field.control} value={arm.outputStep} onChange={(e) => onChange({ outputStep: e.target.value })} />}
          </Field>
        </>
      )}
      {arm.kind === 'decisionModel' && (
        <>
          <Field label={`Version ${n} decision model`}>
            {(p) => (
              <select {...p} style={field.control} value={arm.modelProvider} onChange={(e) => onChange({ modelProvider: e.target.value })}>
                <option value="">Choose a decision model…</option>
                {decisionProviders.map((m) => <option key={`${m.namespace}/${m.name}`} value={m.name}>{m.name} ({m.model || m.litellmModel})</option>)}
              </select>
            )}
          </Field>
          <Field label={`Version ${n} question type`}>
            {(p) => (
              <select {...p} style={field.control} value={arm.questionType} onChange={(e) => onChange({ questionType: e.target.value as 'noul' | 'choice' | 'score' })}>
                <option value="noul">Yes / no probability (noul)</option>
                <option value="choice">Closed-set category (choice)</option>
                <option value="score">Ordered score (score)</option>
              </select>
            )}
          </Field>
          <Field label={`Version ${n} instructions`}>
            {(p) => <input {...p} style={field.control} value={arm.instructions} placeholder="Is this security alert malicious?" onChange={(e) => onChange({ instructions: e.target.value })} />}
          </Field>
          {arm.questionType === 'noul' && (
            <div style={{ display: 'grid', gridTemplateColumns: isPhone ? '1fr' : '1fr 1fr 1fr', gap: 8 }}>
              <Field label="Threshold (max)">
                {(p) => <input {...p} style={field.control} value={arm.noulThreshold} onChange={(e) => onChange({ noulThreshold: e.target.value })} />}
              </Field>
              <Field label="Below threshold label">
                {(p) => <input {...p} style={field.control} value={arm.lowLabel} onChange={(e) => onChange({ lowLabel: e.target.value })} />}
              </Field>
              <Field label="Above threshold label">
                {(p) => <input {...p} style={field.control} value={arm.highLabel} onChange={(e) => onChange({ highLabel: e.target.value })} />}
              </Field>
            </div>
          )}
          {arm.questionType === 'choice' && (
            <Field label={`Version ${n} criteria (JSON)`} help='Map option keys to descriptions, e.g. {"benign":"Safe","malicious":"Threat"}.'>
              {(p) => <textarea {...p} rows={3} style={field.control} value={arm.criteriaJson} onChange={(e) => onChange({ criteriaJson: e.target.value })} />}
            </Field>
          )}
          {arm.questionType === 'score' && (
            <Field label={`Version ${n} scale levels`} help="Comma-separated ordered levels, e.g. low, medium, high.">
              {(p) => <input {...p} style={field.control} value={arm.scaleCsv} onChange={(e) => onChange({ scaleCsv: e.target.value })} />}
            </Field>
          )}
        </>
      )}
      <Field label={`Version ${n} label (optional)`} help="Shown in the results. Defaults to arm1, arm2.">
        {(p) => <input {...p} style={field.control} value={arm.label} onChange={(e) => onChange({ label: e.target.value })} />}
      </Field>
      {problem && <p style={field.help}>{problem}</p>}
      {onRemove && <div><DSButton type="button" size="sm" variant="ghost" onClick={onRemove}>Remove version {n}</DSButton></div>}
    </fieldset>
  )
}

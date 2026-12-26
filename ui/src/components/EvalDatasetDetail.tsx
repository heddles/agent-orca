/** One evaluation dataset: its details, cases and graders. */
import { useCallback, useEffect, useState } from 'react'
import { Link } from 'react-router'
import { describeEvalError, exportDataset, getDataset, type EvalDataset } from '../api/evals'
import { canGradeEvals, canWriteEvals, useRoles } from '../lib/access'
import { ds } from '../lib/designSystem'
import { ICON } from '../lib/icons'
import { EmptyState, Page, PageHeader } from '../lib/layout'
import { DSButton } from '../lib/primitives'
import { ROUTES } from '../lib/routes'
import { useViewport } from '../lib/viewport'
import { EvalCases } from './EvalCases'
import { EvalGraders } from './EvalGraders'
import { DatasetReplayDialog, DatasetRunsSection } from './DatasetReplay'

export function EvalDatasetDetail({ id }: { id: number }) {
  const { isPhone } = useViewport()
  const roles = useRoles()
  const [dataset, setDataset] = useState<EvalDataset | null>(null)
  const [error, setError] = useState<{ status?: number; message: string } | null>(null)
  const [exportError, setExportError] = useState('')
  const [replaying, setReplaying] = useState(false)

  const load = useCallback(() => {
    let live = true
    getDataset(id)
      .then((d) => { if (live) { setDataset(d); setError(null) } })
      .catch((e: unknown) => { if (live) setError({ status: (e as { status?: number }).status, message: describeEvalError(e) }) })
    return () => { live = false }
  }, [id])
  useEffect(() => load(), [load])

  const back = (
    <nav
      aria-label="Breadcrumb"
      style={isPhone ? { padding: '2px 16px 0', fontSize: 13, display: 'flex', alignItems: 'center', gap: 4, flexWrap: 'wrap' } : { padding: '10px 24px 0', fontSize: 12 }}
    >
      <Link
        to={ROUTES.evaluate}
        style={isPhone ? { color: ds.accent, textDecoration: 'none', minHeight: 44, display: 'inline-flex', alignItems: 'center', padding: '0 4px', fontWeight: 500 } : { color: ds.accent, textDecoration: 'none' }}
      >
        Evaluate
      </Link>
      <span style={{ color: ds.textMuted }}> / </span>
      <span style={{ color: ds.textSecondary, overflowWrap: 'anywhere' }}>{dataset?.name ?? 'Dataset'}</span>
    </nav>
  )

  if (error && !dataset) {
    return (
      <Page>
        {back}
        <EmptyState icon={ICON.warning} title={error.status === 404 ? 'Dataset not found' : 'Could not load the dataset'}>{error.message}</EmptyState>
      </Page>
    )
  }
  if (!dataset) {
    return <Page>{back}<div role="status" style={{ padding: isPhone ? '0 16px' : '0 24px', color: ds.textMuted, fontSize: 13 }}>Loading the dataset…</div></Page>
  }
  const writable = canWriteEvals(roles)
  const runnable = canGradeEvals(roles)
  const download = async () => {
    setExportError('')
    try {
      const { blob, filename } = await exportDataset(dataset.id)
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = filename
      a.click()
      URL.revokeObjectURL(url)
    } catch (e) { setExportError(describeEvalError(e)) }
  }
  return (
    <Page>
      {back}
      <PageHeader
        actions={
          <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
            {runnable && dataset.caseCount > 0 && (
              <DSButton size="sm" variant="primary" onClick={() => setReplaying(true)}>Replay into workflow</DSButton>
            )}
            {writable && <DSButton size="sm" onClick={() => void download()}>Export JSONL</DSButton>}
          </div>
        }
        title={dataset.name}
        description={[dataset.description, `Workspace ${dataset.namespace}`, dataset.agent ? `for agent ${dataset.agent}` : '', `version ${dataset.version}`].filter(Boolean).join(' · ')}
      />
      <div style={{ padding: isPhone ? '0 16px 24px' : '0 24px 24px', display: 'flex', flexDirection: 'column', gap: isPhone ? 16 : 24 }}>
        {exportError && <p role="alert" style={{ margin: 0, fontSize: 12, color: ds.error }}>Could not export the dataset: {exportError}</p>}
        {!writable && <p role="status" style={{ margin: 0, fontSize: 12, color: ds.textSecondary }}>You can read this dataset. Changing it needs the builder role.</p>}
        <DatasetRunsSection datasetId={dataset.id} namespace={dataset.namespace} />
        <EvalCases datasetId={dataset.id} caseCount={dataset.caseCount} writable={writable} onChanged={load} />
        <EvalGraders datasetId={dataset.id} writable={writable} canGrade={runnable} />
      </div>
      {replaying && <DatasetReplayDialog dataset={dataset} onClose={() => setReplaying(false)} />}
    </Page>
  )
}

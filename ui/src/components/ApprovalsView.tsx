/**
 * ApprovalsView — the approvals inbox. Lists requests waiting for a decision
 * (e.g. egress a sandboxed agent's policy does not allow) and lets a signed-in
 * approver approve or reject each with a reason. Decisions are recorded with the
 * approver's identity and applied to the run within one operator poll.
 */
import { useCallback, useEffect, useState } from 'react'
import { Link, useInRouterContext } from 'react-router'
import { decideApproval, listApprovals, type Approval } from '../api/sse'
import { canSee, useRoles } from '../lib/access'
import { DSButton, DSCard, DSChip, DSInput, DSTabBar } from '../lib/primitives'
import { ds } from '../lib/designSystem'
import { Icon, ICON } from '../lib/icons'
import { DefinitionList, type DefinitionItem } from '../lib/layout'
import { ROUTES } from '../lib/routes'
import { useViewport } from '../lib/viewport'

type View = 'pending' | 'recent'

interface Props {
  /** Open the run an approval belongs to. */
  onNavigateToRun?: (runName: string, namespace: string) => void
  /** Show only the pending requests, with no heading or empty state, for use
   *  inside another page (Home). */
  embedded?: boolean
  /** Called with how many requests are pending after each refresh. */
  onPendingChange?: (count: number) => void
}

const STATUS_VARIANT: Record<Approval['status'], 'warning' | 'success' | 'error' | 'neutral'> = {
  pending: 'warning',
  approved: 'success',
  rejected: 'error',
  expired: 'neutral',
  withdrawn: 'neutral',
}

export function ApprovalsView({ onNavigateToRun, embedded = false, onPendingChange }: Props) {
  const { isPhone } = useViewport()
  const roles = useRoles()
  const inRouter = useInRouterContext()
  const showNotifyLink = !embedded && canSee(roles, 'settings')
  const [view, setView] = useState<View>('pending')
  const [items, setItems] = useState<Approval[]>([])
  const [error, setError] = useState<string | null>(null)
  const [notConfigured, setNotConfigured] = useState(false)
  const [loaded, setLoaded] = useState(false)

  const load = useCallback(async () => {
    try {
      const list = await listApprovals(view === 'pending' ? 'pending' : '')
      setItems(list)
      if (view === 'pending') onPendingChange?.(list.length)
      setError(null)
      setNotConfigured(false)
    } catch (e: unknown) {
      const msg = e instanceof Error ? e.message : String(e)
      if (msg.includes('not configured')) setNotConfigured(true)
      else setError(msg)
    } finally {
      setLoaded(true)
    }
  }, [view, onPendingChange])

  useEffect(() => {
    void load()
    const id = setInterval(() => void load(), 10000)
    return () => clearInterval(id)
  }, [load])

  if (notConfigured && embedded) return null
  if (notConfigured) {
    return (
      <div style={s.empty}>
        <Icon icon={ICON.database} size={36} ariaHidden style={{ opacity: 0.25 }} />
        <div style={s.emptyTitle}>Approvals are not available</div>
        <div style={s.emptyBody}>
          Approvals are stored in PostgreSQL, which is not configured on the operator.
        </div>
      </div>
    )
  }

  return (
    <div
      style={
        embedded
          ? { ...s.root, padding: 0, maxWidth: 'none' }
          : isPhone
            ? { ...s.root, ...s.rootPhone }
            : s.root
      }
    >
      {!embedded && <div style={isPhone ? { ...s.header, ...s.headerPhone } : s.header}>
        <div>
          <h2 style={isPhone ? { ...s.title, fontSize: 18 } : s.title}>Approvals</h2>
          <p style={s.subtitle}>
            Requests from agents for access their policy does not allow. Approving applies to the
            running agent within seconds; requests not decided before they expire are rejected.
          </p>
          {showNotifyLink && (
            inRouter ? (
              <Link
                to={ROUTES.notifications}
                style={isPhone ? { ...s.settingsLink, minHeight: 44 } : s.settingsLink}
              >
                Notification settings
              </Link>
            ) : (
              <a
                href={ROUTES.notifications}
                style={isPhone ? { ...s.settingsLink, minHeight: 44 } : s.settingsLink}
              >
                Notification settings
              </a>
            )
          )}
        </div>
        <DSTabBar
          tabs={[{ key: 'pending', label: 'Pending' }, { key: 'recent', label: 'Recent' }]}
          active={view}
          onChange={(k) => setView(k as View)}
        />
      </div>}

      {error && (
        <div role="alert" style={s.error}>
          <Icon icon={ICON.warning} size={14} ariaHidden /> {error}
        </div>
      )}

      {loaded && items.length === 0 && !error && !embedded && (
        <div style={s.empty}>
          <Icon icon={ICON.approval} size={36} ariaHidden style={{ opacity: 0.25 }} />
          <div style={s.emptyTitle}>{view === 'pending' ? 'Nothing waiting for a decision' : 'No approvals yet'}</div>
        </div>
      )}

      <div style={s.list}>
        {items.map((a) =>
          a.status === 'pending' ? (
            <PendingCard key={a.id} approval={a} onDecided={() => void load()} onNavigateToRun={onNavigateToRun} />
          ) : (
            <DecidedRow key={a.id} approval={a} onNavigateToRun={onNavigateToRun} />
          ),
        )}
      </div>
    </div>
  )
}

function buildFactItems(a: Approval): DefinitionItem[] {
  const d = a.details ?? {}
  const items: DefinitionItem[] = []
  const add = (label: string, value: string, opts?: { mono?: boolean; wrap?: boolean }) => {
    items.push({
      term: label,
      detail: (
        <span style={{
          ...(opts?.mono ? s.mono : {}),
          ...(opts?.wrap ? { whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' } : { overflowWrap: 'anywhere' }),
        }}>
          {value}
        </span>
      ),
    })
  }

  if (a.kind === 'workflow' && d.workflow) add('Workflow', `${d.workflow} / ${d.step ?? ''}`, { mono: true })
  if (a.kind === 'workflow' && d.message) add('Asks', d.message, { wrap: true })
  if (a.kind === 'workflow') add('If rejected', 'the step fails and the workflow stops, unless it is set to continue')
  if (a.kind === 'tool' && d.tool) add('Tool', `${d.tool}${d.sideEffect ? ` (${d.sideEffect})` : ''}`, { mono: true })
  if (a.kind === 'tool' && d.arguments) add('Arguments', d.arguments, { mono: true, wrap: true })
  if (a.kind === 'tool') add('If rejected', 'the tool does not run; the agent is told and the run goes on')
  if (a.kind === 'budget' && d.spentUSD) add('Spent', `$${d.spentUSD}`, { mono: true })
  if (a.kind === 'budget' && d.capUSD) add('Current cap', `$${d.capUSD}`, { mono: true })
  if (a.kind === 'budget' && d.newCapUSD) {
    add('If approved', `cap rises by $${d.raiseByUSD} to $${d.newCapUSD}; the run resumes`)
  }
  if (a.kind === 'budget') add('If rejected', 'the run fails')
  if (isRouting(a) && d.selector) add('Selector', `${a.namespace}/${d.selector}`, { mono: true })
  if (isRouting(a) && d.category) add('Kind of work', d.category, { mono: true })
  if (isRouting(a) && d.summary) add('What the evidence shows', d.summary, { wrap: true })
  if (isRouting(a) && typeof d.evidence?.projectedMonthlySavingsUsd === 'number') {
    add('Projected saving', `$${d.evidence.projectedMonthlySavingsUsd.toFixed(2)} a month`)
  }
  if (isRouting(a) && d.patch !== undefined) {
    add(a.kind === 'routing' ? 'Change' : 'Undo with', JSON.stringify(d.patch, null, 2), { mono: true, wrap: true })
  }
  if (a.kind === 'routing') {
    add('If approved', 'the selector is changed now, and the settings it replaces are kept so the change can be undone')
  }
  if (a.kind === 'routing-rollback') add('If approved', 'the selector goes back to how it was before the change')
  if (isRouting(a)) add('If rejected', 'the selector is left as it is')
  if (d.hosts && d.hosts.length > 0) add('Destination', d.hosts.join(', '), { mono: true })
  if (d.binaries && d.binaries.length > 0) add('Process', d.binaries.join(', '), { mono: true })
  if (d.rationale) add('Why', d.rationale)
  if (d.validation) add('Policy check', d.validation)
  if (typeof d.hits === 'number') add('Attempts', String(d.hits))
  add('Requested', new Date(a.requestedAt).toLocaleString())
  add('Approvers', a.approverGroups.length > 0 ? a.approverGroups.join(', ') : 'anyone with access to the namespace')

  return items
}

function PendingCard({ approval: a, onDecided, onNavigateToRun }: {
  approval: Approval
  onDecided: () => void
  onNavigateToRun?: (runName: string, namespace: string) => void
}) {
  const { isPhone } = useViewport()
  const [reason, setReason] = useState('')
  const [busy, setBusy] = useState<'approve' | 'reject' | null>(null)
  const [error, setError] = useState<string | null>(null)
  const d = a.details ?? {}
  const factItems = buildFactItems(a)

  const decide = async (action: 'approve' | 'reject') => {
    setBusy(action)
    setError(null)
    try {
      await decideApproval(a.id, action, reason)
      onDecided()
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : String(e))
    } finally {
      setBusy(null)
    }
  }

  return (
    <DSCard>
      {isPhone ? (
        <div style={s.cardTopPhone}>
          <div style={s.summary}>{a.summary}</div>
          <div style={s.cardMetaRowPhone}>
            <RunLink approval={a} onNavigateToRun={onNavigateToRun} />
            <DSChip variant="warning" dot style={{ flexShrink: 0 }}>expires {formatRelative(a.expiresAt)}</DSChip>
          </div>
        </div>
      ) : (
        <div style={s.cardTop}>
          <div style={{ minWidth: 0 }}>
            <div style={s.summary}>{a.summary}</div>
            <RunLink approval={a} onNavigateToRun={onNavigateToRun} />
          </div>
          <DSChip variant="warning" dot style={{ flexShrink: 0 }}>expires {formatRelative(a.expiresAt)}</DSChip>
        </div>
      )}

      <DefinitionList items={factItems} style={{ marginTop: 12 }} />

      {isRouting(a) && d.caveat && (
        <div style={s.securityNote} role="note">
          <Icon icon={ICON.warning} size={14} ariaHidden /> {d.caveat}
        </div>
      )}
      {d.securityNotes && (
        <div style={s.securityNote} role="note">
          <Icon icon={ICON.warning} size={14} ariaHidden /> {d.securityNotes}
        </div>
      )}

      {isPhone ? (
        <div style={s.actionsPhone}>
          <div style={{ width: '100%', minWidth: 0 }}>
            <DSInput
              aria-label="Reason for the decision"
              placeholder="Reason (recorded with your decision)"
              value={reason}
              onChange={(e) => setReason(e.target.value)}
            />
          </div>
          <div style={s.decisionRowPhone}>
            <DSButton variant="danger" style={s.decisionBtnPhone} disabled={busy !== null} onClick={() => void decide('reject')}>
              {busy === 'reject' ? 'Rejecting…' : 'Reject'}
            </DSButton>
            <DSButton variant="primary" style={s.decisionBtnPhone} disabled={busy !== null} onClick={() => void decide('approve')}>
              {busy === 'approve' ? 'Approving…' : 'Approve'}
            </DSButton>
          </div>
        </div>
      ) : (
        <div style={s.actions}>
          <div style={{ flex: 1, minWidth: 200 }}>
            <DSInput
              aria-label="Reason for the decision"
              placeholder="Reason (recorded with your decision)"
              value={reason}
              onChange={(e) => setReason(e.target.value)}
            />
          </div>
          <DSButton variant="danger" disabled={busy !== null} onClick={() => void decide('reject')}>
            {busy === 'reject' ? 'Rejecting…' : 'Reject'}
          </DSButton>
          <DSButton variant="primary" disabled={busy !== null} onClick={() => void decide('approve')}>
            {busy === 'approve' ? 'Approving…' : 'Approve'}
          </DSButton>
        </div>
      )}
      {error && <div role="alert" style={s.cardError}>{error}</div>}
    </DSCard>
  )
}

/** A routing change, or the undoing of one: they belong to no run. */
function isRouting(a: Approval): boolean {
  return a.kind === 'routing' || a.kind === 'routing-rollback'
}

function DecidedRow({ approval: a, onNavigateToRun }: {
  approval: Approval
  onNavigateToRun?: (runName: string, namespace: string) => void
}) {
  const { isPhone } = useViewport()
  return (
    <DSCard>
      {isPhone ? (
        <div style={s.cardTopPhone}>
          <div style={s.summary}>{a.summary}</div>
          <div style={s.cardMetaRowPhone}>
            <RunLink approval={a} onNavigateToRun={onNavigateToRun} />
            <DSChip variant={STATUS_VARIANT[a.status]} style={{ flexShrink: 0 }}>{a.status}</DSChip>
          </div>
        </div>
      ) : (
        <div style={s.cardTop}>
          <div style={{ minWidth: 0 }}>
            <div style={s.summary}>{a.summary}</div>
            <RunLink approval={a} onNavigateToRun={onNavigateToRun} />
          </div>
          <DSChip variant={STATUS_VARIANT[a.status]} style={{ flexShrink: 0 }}>{a.status}</DSChip>
        </div>
      )}
      <div style={s.decided}>
        {a.decidedBy ? `by ${a.decidedBy}` : ''}
        {a.decidedAt ? ` · ${new Date(a.decidedAt).toLocaleString()}` : ''}
        {a.reason ? ` · “${a.reason}”` : ''}
      </div>
    </DSCard>
  )
}

function RunLink({ approval: a, onNavigateToRun }: {
  approval: Approval
  onNavigateToRun?: (runName: string, namespace: string) => void
}) {
  const { isPhone } = useViewport()
  // A workflow's approval step belongs to no run: show where it is, without a link.
  if (!a.runName) return <div style={s.run}>{a.namespace}</div>
  const label = `${a.namespace}/${a.runName}`
  if (!onNavigateToRun) return <div style={s.run}>{label}</div>
  return (
    <button
      type="button"
      style={isPhone ? { ...s.runLink, ...s.runLinkPhone } : s.runLink}
      onClick={() => onNavigateToRun(a.runName, a.namespace)}
    >
      {label}
    </button>
  )
}

/** "in 12m", "3m ago". */
export function formatRelative(iso: string, now = Date.now()): string {
  const diff = new Date(iso).getTime() - now
  const mins = Math.round(Math.abs(diff) / 60000)
  const text = mins < 1 ? 'under a minute' : mins < 60 ? `${mins}m` : `${Math.round(mins / 60)}h`
  return diff >= 0 ? `in ${text}` : `${text} ago`
}

const s: Record<string, React.CSSProperties> = {
  root: { display: 'flex', flexDirection: 'column', gap: 16, padding: 24, maxWidth: 960 },
  rootPhone: { padding: '14px 12px 24px', gap: 12 },
  header: { display: 'flex', justifyContent: 'space-between', alignItems: 'flex-end', gap: 16, flexWrap: 'wrap' },
  headerPhone: { flexDirection: 'column', alignItems: 'stretch', gap: 10 },
  title: { margin: 0, fontSize: 20, color: ds.textPrimary },
  subtitle: { margin: '4px 0 0', fontSize: 13, color: ds.textSecondary, maxWidth: 600 },
  settingsLink: {
    display: 'inline-flex',
    alignItems: 'center',
    marginTop: 6,
    fontSize: 12,
    fontWeight: 500,
    color: ds.accent,
    textDecoration: 'none',
  },
  list: { display: 'flex', flexDirection: 'column', gap: 12 },
  cardTop: { display: 'flex', justifyContent: 'space-between', alignItems: 'flex-start', gap: 12 },
  cardTopPhone: { display: 'flex', flexDirection: 'column', alignItems: 'stretch', gap: 6 },
  cardMetaRowPhone: { display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' },
  summary: { fontSize: 14, fontWeight: 600, color: ds.textPrimary, overflowWrap: 'anywhere' },
  run: { fontSize: 12, color: ds.textMuted, marginTop: 2, overflowWrap: 'anywhere' },
  runLink: {
    fontSize: 12, color: ds.accent, marginTop: 2, padding: 0, background: 'none', border: 'none',
    cursor: 'pointer', textAlign: 'left', overflowWrap: 'anywhere',
  },
  runLinkPhone: {
    marginTop: 0, minHeight: 44, display: 'inline-flex', alignItems: 'center', fontSize: 13,
  },
  mono: { fontFamily: 'var(--ds-font-mono, ui-monospace, monospace)' },
  securityNote: {
    display: 'flex', gap: 6, alignItems: 'flex-start', marginTop: 12, padding: '8px 10px', borderRadius: 6,
    background: 'rgba(245,158,11,.12)', color: ds.warning, fontSize: 12, overflowWrap: 'anywhere',
  },
  actions: { display: 'flex', gap: 8, alignItems: 'flex-end', marginTop: 14, flexWrap: 'wrap' },
  actionsPhone: { display: 'flex', flexDirection: 'column', alignItems: 'stretch', gap: 10, marginTop: 14 },
  decisionRowPhone: { display: 'grid', gridTemplateColumns: '1fr 1fr', gap: 8 },
  decisionBtnPhone: { width: '100%', minHeight: 44, fontSize: 14 },
  cardError: { marginTop: 8, fontSize: 12, color: ds.error },
  decided: { marginTop: 6, fontSize: 12, color: ds.textMuted, overflowWrap: 'anywhere' },
  error: { display: 'flex', gap: 6, alignItems: 'center', fontSize: 13, color: ds.error },
  empty: { display: 'flex', flexDirection: 'column', alignItems: 'center', gap: 8, padding: 48, textAlign: 'center' },
  emptyTitle: { fontSize: 14, fontWeight: 600, color: ds.textPrimary },
  emptyBody: { fontSize: 13, color: ds.textSecondary, maxWidth: 420 },
}

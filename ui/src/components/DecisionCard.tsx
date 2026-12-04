/**
 * DecisionCard — what a `type: decision` workflow step recorded: which model answered,
 * the routed label, a probability meter, and what the call cost. No AgentRun backs it.
 */
import type React from 'react'
import type { WorkflowDecision } from '../api/sse'

interface Props {
  decision: WorkflowDecision
  /** The routed output label (the step's output), e.g. close / escalate / enrich. */
  route?: string
  providerRef?: string
}

const pct = (n: number) => `${Math.round(Math.max(0, Math.min(1, n)) * 100)}%`

function Bar({ label, value }: { label: string; value: number }) {
  return (
    <div style={s.barRow}>
      <span style={s.barLabel}>{label}</span>
      <div style={s.track} role="meter" aria-label={label} aria-valuemin={0} aria-valuemax={1} aria-valuenow={value}>
        <div style={{ ...s.fill, width: pct(value) }} />
      </div>
      <span style={s.barValue}>{pct(value)}</span>
    </div>
  )
}

export function DecisionCard({ decision, route, providerRef }: Props) {
  const qt = decision.questionType ?? ''
  const score = decision.score !== undefined ? parseFloat(decision.score) : NaN
  const probs = Object.entries(decision.probabilities ?? {})
    .map(([k, v]) => [k, parseFloat(v)] as const)
    .filter(([, v]) => !Number.isNaN(v))
    .sort((a, b) => b[1] - a[1])
  const tokens = (decision.inputTokens ?? 0) + (decision.outputTokens ?? 0)

  return (
    <section style={s.card} aria-label="Decision">
      <div style={s.head}>
        <span style={s.badge}>Decision</span>
        <span style={s.model}>{decision.model || providerRef || decision.provider}</span>
        {route && <span style={s.route} data-testid="decision-route">{route}</span>}
      </div>

      {qt === 'noul' && !Number.isNaN(score) && <Bar label="P(yes)" value={score} />}
      {qt === 'choice' && decision.choice && (
        <div style={s.line}>Chose <strong>{decision.choice}</strong>{decision.confidence ? ` (${pct(parseFloat(decision.confidence))} confident)` : ''}</div>
      )}
      {qt === 'score' && !Number.isNaN(score) && <div style={s.line}>Expected score <strong>{score.toFixed(2)}</strong></div>}
      {qt !== 'noul' && probs.map(([k, v]) => <Bar key={k} label={k} value={v} />)}

      <div style={s.foot}>
        {qt && <span>{qt}</span>}
        {tokens > 0 && <span>{tokens} tokens</span>}
        {decision.costUSD && <span>${decision.costUSD}</span>}
        <span>no AgentRun</span>
      </div>
    </section>
  )
}

const s: Record<string, React.CSSProperties> = {
  card: {
    background: 'var(--ds-surface)', border: '1px solid var(--ds-border)', borderRadius: 12,
    padding: '14px 18px', display: 'flex', flexDirection: 'column', gap: 10,
  },
  head: { display: 'flex', alignItems: 'center', gap: 10, flexWrap: 'wrap' },
  badge: {
    fontSize: 10, fontWeight: 700, letterSpacing: 0.4, textTransform: 'uppercase',
    padding: '2px 8px', borderRadius: 999, background: 'rgba(59,130,246,.12)', color: 'var(--ds-accent)',
  },
  model: { fontSize: 12, color: 'var(--ds-text-secondary)' },
  route: {
    marginLeft: 'auto', fontSize: 12, fontWeight: 600, padding: '2px 10px', borderRadius: 999,
    border: '1px solid var(--ds-border)', color: 'var(--ds-text-primary)',
  },
  line: { fontSize: 13, color: 'var(--ds-text-primary)' },
  barRow: { display: 'flex', alignItems: 'center', gap: 10, fontSize: 12 },
  barLabel: { width: 90, color: 'var(--ds-text-secondary)', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' },
  track: { flex: 1, height: 8, background: 'rgba(255,255,255,.06)', borderRadius: 4, overflow: 'hidden' },
  fill: { height: '100%', background: 'linear-gradient(90deg, var(--ds-success), var(--ds-accent))', borderRadius: 4 },
  barValue: { width: 40, textAlign: 'right', fontVariantNumeric: 'tabular-nums', color: 'var(--ds-text-primary)' },
  foot: { display: 'flex', gap: 12, fontSize: 11, color: 'var(--ds-text-muted)', flexWrap: 'wrap' },
}

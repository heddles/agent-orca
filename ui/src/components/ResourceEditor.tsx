/**
 * ResourceEditor — in-place editing, ownership indicators, and GitOps handoff
 * controls for all 9 UI-managed Agent Orca CRDs:
 *   ModelProvider, ModelSelector, Agent, AgentDeployment, MCPServer, Tool,
 *   KnowledgeBase, AgentSchedule, AgentWorkflow.
 *
 * Uses the existing /api/resources/{kind}/{ns}/{name} PUT, dryRun, export, and
 * handoff endpoints so optimistic concurrency (metadata.resourceVersion),
 * admission validation, and agentorca.io/last-modified-* annotations are
 * preserved end-to-end.
 */
import { useCallback, useEffect, useId, useMemo, useRef, useState, type CSSProperties, type ReactNode } from 'react'
import {
  ApiError,
  cancelHandoff,
  dryRunResource,
  getResource,
  updateResource,
  type KubeObject,
  type Ownership,
} from '../api/builder'
import { Dialog } from '../lib/dialog'
import { DESIGN, ds } from '../lib/designSystem'
import { ICON, Icon } from '../lib/icons'
import { DSButton, DSChip } from '../lib/primitives'
import { useViewport } from '../lib/viewport'
import { parseYAML, stringifyYAML } from '../lib/yaml'
import { ExportDialog, Field, field } from './BuilderParts'

export type ResourceApiKind =
  | 'modelproviders'
  | 'modelselectors'
  | 'agents'
  | 'agentdeployments'
  | 'mcpservers'
  | 'tools'
  | 'knowledgebases'
  | 'agentschedules'
  | 'agentworkflows'

export interface ResourceKindMeta {
  apiKind: ResourceApiKind
  gvk: string
  label: string
  lowerLabel: string
  pluralLower: string
  adminOnly: boolean
  hasForm: boolean
}

export const RESOURCE_KIND_META: Record<ResourceApiKind, ResourceKindMeta> = {
  modelproviders: {
    apiKind: 'modelproviders',
    gvk: 'ModelProvider',
    label: 'Model Provider',
    lowerLabel: 'model provider',
    pluralLower: 'model providers',
    adminOnly: true,
    hasForm: true,
  },
  modelselectors: {
    apiKind: 'modelselectors',
    gvk: 'ModelSelector',
    label: 'Model Selector',
    lowerLabel: 'model selector',
    pluralLower: 'model selectors',
    adminOnly: true,
    hasForm: true,
  },
  agents: {
    apiKind: 'agents',
    gvk: 'Agent',
    label: 'Agent',
    lowerLabel: 'agent',
    pluralLower: 'agents',
    adminOnly: false,
    hasForm: false,
  },
  agentdeployments: {
    apiKind: 'agentdeployments',
    gvk: 'AgentDeployment',
    label: 'Agent Deployment',
    lowerLabel: 'agent deployment',
    pluralLower: 'agent deployments',
    adminOnly: false,
    hasForm: false,
  },
  mcpservers: {
    apiKind: 'mcpservers',
    gvk: 'MCPServer',
    label: 'MCP Server',
    lowerLabel: 'MCP server',
    pluralLower: 'MCP servers',
    adminOnly: true,
    hasForm: false,
  },
  tools: {
    apiKind: 'tools',
    gvk: 'Tool',
    label: 'Tool',
    lowerLabel: 'tool',
    pluralLower: 'tools',
    adminOnly: true,
    hasForm: false,
  },
  knowledgebases: {
    apiKind: 'knowledgebases',
    gvk: 'KnowledgeBase',
    label: 'Knowledge Base',
    lowerLabel: 'knowledge base',
    pluralLower: 'knowledge bases',
    adminOnly: false,
    hasForm: false,
  },
  agentschedules: {
    apiKind: 'agentschedules',
    gvk: 'AgentSchedule',
    label: 'Agent Schedule',
    lowerLabel: 'schedule',
    pluralLower: 'schedules',
    adminOnly: false,
    hasForm: false,
  },
  agentworkflows: {
    apiKind: 'agentworkflows',
    gvk: 'AgentWorkflow',
    label: 'Agent Workflow',
    lowerLabel: 'workflow',
    pluralLower: 'workflows',
    adminOnly: false,
    hasForm: false,
  },
}

const SERVER_META_KEYS = [
  'managedFields',
  'uid',
  'creationTimestamp',
  'deletionTimestamp',
  'deletionGracePeriodSeconds',
  'generation',
  'selfLink',
  'ownerReferences',
  'finalizers',
  'generateName',
  'resourceVersion',
] as const

const LAST_MODIFIED_BY = 'agentorca.io/last-modified-by'
const LAST_MODIFIED_AT = 'agentorca.io/last-modified-at'

function cloneObj<T>(val: T): T {
  return JSON.parse(JSON.stringify(val)) as T
}

/**
 * Strips server-owned metadata, status, and ownership fields so YAML displayed
 * to the user stays clean and focused on editable intent. `resourceVersion` is
 * held separately in state and always re-attached on PUT.
 */
export function editableSnapshot(obj: KubeObject): KubeObject {
  const copy = cloneObj(obj)
  delete copy.ownership
  delete copy.status
  if (copy.metadata) {
    const meta = copy.metadata as Record<string, unknown>
    for (const key of SERVER_META_KEYS) {
      delete meta[key]
    }
  }
  return copy
}

/**
 * Re-attaches immutable identity and optimistic-concurrency metadata before PUT.
 */
function preparePutPayload(edited: KubeObject, saved: KubeObject, gvk: string): KubeObject {
  const next = cloneObj(edited)
  delete next.ownership
  delete next.status
  next.apiVersion = next.apiVersion || saved.apiVersion || 'agentorca.agentorca.io/v1alpha1'
  next.kind = saved.kind || gvk
  const meta: Record<string, unknown> = { ...(next.metadata ?? {}) }
  meta.name = saved.metadata.name
  meta.namespace = saved.metadata.namespace
  // Preserve resourceVersion from the loaded object unless explicitly overridden.
  meta.resourceVersion = saved.metadata.resourceVersion
  next.metadata = meta as KubeObject['metadata']
  return next
}

function messageOf(e: unknown): string {
  return e instanceof Error ? e.message : String(e)
}

function formatTimestamp(iso?: string): string {
  if (!iso) return ''
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString()
}

export function readOnlyExplanation(own: Ownership, meta: ResourceKindMeta): { heading: string; body: string } | null {
  if (own.owner === 'git') {
    const by = own.tool ? ` by ${own.tool}${own.app ? ` (${own.app})` : ''}` : own.app ? ` (${own.app})` : ''
    return {
      heading: `Managed in Git${by}`,
      body: `Changes are made in Git, so this ${meta.lowerLabel} is read-only here.`,
    }
  }
  if (own.owner === 'unknown') {
    return {
      heading: 'Read-only resource',
      body: `This ${meta.lowerLabel} was not created in this UI and has no GitOps owner annotation, so it is read-only here.`,
    }
  }
  if (!own.editable) {
    const roleHint = meta.adminOnly
      ? `Editing ${meta.pluralLower} requires the tenant admin role.`
      : `Editing ${meta.pluralLower} requires the tenant builder or admin role.`
    return {
      heading: 'Read-only for your role',
      body: `This ${meta.lowerLabel} is UI-managed, but your role can only view it. ${roleHint}`,
    }
  }
  return null
}

// ── ModelProvider structured form helpers ────────────────────────────────────

interface ProviderFormState {
  protocol: 'chat' | 'decisions'
  litellmModel: string
  model: string
  baseURL: string
  latencyProfile: 'fast' | 'medium' | 'slow'
  capabilities: string
  contextWindow: string
  maxOutputTokens: string
  costIn: string
  costOut: string
  secretName: string
  secretKey: string
}

function providerFromObject(obj: KubeObject): ProviderFormState {
  const spec = (obj.spec ?? {}) as Record<string, unknown>
  const constraints = (spec.constraints ?? {}) as Record<string, unknown>
  const creds = (spec.credentialsRef ?? {}) as Record<string, unknown>
  const caps = Array.isArray(spec.capabilities) ? spec.capabilities.map(String) : []
  return {
    protocol: spec.protocol === 'decisions' ? 'decisions' : 'chat',
    litellmModel: typeof spec.litellmModel === 'string' ? spec.litellmModel : '',
    model: typeof spec.model === 'string' ? spec.model : '',
    baseURL: typeof spec.baseURL === 'string' ? spec.baseURL : '',
    latencyProfile:
      spec.latencyProfile === 'fast' || spec.latencyProfile === 'slow' ? spec.latencyProfile : 'medium',
    capabilities: caps.join(', '),
    contextWindow: typeof constraints.contextWindow === 'number' && constraints.contextWindow > 0 ? String(constraints.contextWindow) : '',
    maxOutputTokens: typeof constraints.maxOutputTokens === 'number' && constraints.maxOutputTokens > 0 ? String(constraints.maxOutputTokens) : '',
    costIn: typeof constraints.costPerMillionInputTokens === 'string' ? constraints.costPerMillionInputTokens : '',
    costOut: typeof constraints.costPerMillionOutputTokens === 'string' ? constraints.costPerMillionOutputTokens : '',
    secretName: typeof creds.name === 'string' ? creds.name : '',
    secretKey: typeof creds.key === 'string' ? creds.key : '',
  }
}

function applyProviderForm(base: KubeObject, f: ProviderFormState): KubeObject {
  const next = cloneObj(base)
  const spec = { ...((next.spec ?? {}) as Record<string, unknown>) }
  if (f.protocol === 'decisions') spec.protocol = 'decisions'
  else if (spec.protocol) spec.protocol = 'chat'

  if (f.litellmModel.trim()) spec.litellmModel = f.litellmModel.trim()
  else delete spec.litellmModel

  if (f.model.trim()) spec.model = f.model.trim()
  else delete spec.model

  if (f.baseURL.trim()) spec.baseURL = f.baseURL.trim()
  else delete spec.baseURL

  spec.latencyProfile = f.latencyProfile

  const caps = f.capabilities.split(',').map((c) => c.trim()).filter(Boolean)
  if (caps.length > 0) spec.capabilities = caps
  else delete spec.capabilities

  const constraints = { ...((spec.constraints ?? {}) as Record<string, unknown>) }
  const cw = Number.parseInt(f.contextWindow.trim(), 10)
  if (f.contextWindow.trim() && Number.isFinite(cw) && cw > 0) constraints.contextWindow = cw
  else delete constraints.contextWindow

  const mo = Number.parseInt(f.maxOutputTokens.trim(), 10)
  if (f.maxOutputTokens.trim() && Number.isFinite(mo) && mo > 0) constraints.maxOutputTokens = mo
  else delete constraints.maxOutputTokens

  if (f.costIn.trim()) constraints.costPerMillionInputTokens = f.costIn.trim()
  else delete constraints.costPerMillionInputTokens

  if (f.costOut.trim()) constraints.costPerMillionOutputTokens = f.costOut.trim()
  else delete constraints.costPerMillionOutputTokens

  if (Object.keys(constraints).length > 0) spec.constraints = constraints
  else delete spec.constraints

  if (f.secretName.trim() || f.secretKey.trim()) {
    const creds = { ...((spec.credentialsRef ?? {}) as Record<string, unknown>) }
    creds.name = f.secretName.trim()
    creds.key = f.secretKey.trim()
    spec.credentialsRef = creds
  }

  next.spec = spec
  return next
}

function validateProviderForm(f: ProviderFormState): string[] {
  const errs: string[] = []
  if (f.protocol === 'chat' && !f.litellmModel.trim()) {
    errs.push('Model (spec.litellmModel) is required for chat providers.')
  }
  if (f.protocol === 'decisions') {
    if (!f.baseURL.trim()) errs.push('Endpoint URL (spec.baseURL) is required for decisions providers.')
    if (!f.model.trim() && !f.litellmModel.trim()) errs.push('Wire model (spec.model) or LiteLLM model is required.')
  }
  if (f.contextWindow.trim() && (!/^\d+$/.test(f.contextWindow.trim()) || Number(f.contextWindow.trim()) <= 0)) {
    errs.push('Context window must be a positive whole number.')
  }
  if (f.maxOutputTokens.trim() && (!/^\d+$/.test(f.maxOutputTokens.trim()) || Number(f.maxOutputTokens.trim()) <= 0)) {
    errs.push('Max output tokens must be a positive whole number.')
  }
  return errs
}

// ── ModelSelector structured form helpers ────────────────────────────────────

interface SelectorProviderRow {
  name: string
  weight: string
  routingHint: string
}

interface SelectorFormState {
  strategy: 'rule-based' | 'llm-meta' | 'hybrid' | 'switchyard'
  providers: SelectorProviderRow[]
  fallbackChain: string
  perRun: string
  perDay: string
}

function selectorFromObject(obj: KubeObject): SelectorFormState {
  const spec = (obj.spec ?? {}) as Record<string, unknown>
  const rawProviders = Array.isArray(spec.providers) ? spec.providers : []
  const providers: SelectorProviderRow[] = rawProviders.map((item) => {
    const p = (item ?? {}) as Record<string, unknown>
    return {
      name: typeof p.name === 'string' ? p.name : '',
      weight: typeof p.weight === 'number' ? String(p.weight) : '100',
      routingHint: typeof p.routingHint === 'string' ? p.routingHint : '',
    }
  })
  const fallback = Array.isArray(spec.fallbackChain) ? spec.fallbackChain.map(String) : []
  const budget = (spec.budgetCap ?? {}) as Record<string, unknown>
  const strategy =
    spec.strategy === 'llm-meta' || spec.strategy === 'hybrid' || spec.strategy === 'switchyard'
      ? spec.strategy
      : 'rule-based'
  return {
    strategy,
    providers: providers.length > 0 ? providers : [{ name: '', weight: '100', routingHint: '' }],
    fallbackChain: fallback.join(', '),
    perRun: typeof budget.perRun === 'string' ? budget.perRun : '',
    perDay: typeof budget.perDay === 'string' ? budget.perDay : '',
  }
}

function applySelectorForm(base: KubeObject, f: SelectorFormState): KubeObject {
  const next = cloneObj(base)
  const spec = { ...((next.spec ?? {}) as Record<string, unknown>) }
  spec.strategy = f.strategy
  spec.providers = f.providers
    .filter((p) => p.name.trim() !== '')
    .map((p) => {
      const row: Record<string, unknown> = { name: p.name.trim() }
      const w = Number.parseInt(p.weight.trim(), 10)
      if (p.weight.trim() !== '' && Number.isFinite(w) && w >= 0) row.weight = w
      if (p.routingHint.trim()) row.routingHint = p.routingHint.trim()
      return row
    })
  const fallback = f.fallbackChain.split(',').map((s) => s.trim()).filter(Boolean)
  if (fallback.length > 0) spec.fallbackChain = fallback
  else delete spec.fallbackChain

  const budget = { ...((spec.budgetCap ?? {}) as Record<string, unknown>) }
  if (f.perRun.trim()) budget.perRun = f.perRun.trim()
  else delete budget.perRun
  if (f.perDay.trim()) budget.perDay = f.perDay.trim()
  else delete budget.perDay
  if (Object.keys(budget).length > 0) spec.budgetCap = budget
  else delete spec.budgetCap

  next.spec = spec
  return next
}

function validateSelectorForm(f: SelectorFormState): string[] {
  const errs: string[] = []
  const named = f.providers.filter((p) => p.name.trim() !== '')
  if (named.length === 0) {
    errs.push('At least one ModelProvider is required in spec.providers.')
  }
  for (const p of named) {
    if (p.weight.trim() !== '' && (!/^\d+$/.test(p.weight.trim()) || Number(p.weight.trim()) < 0)) {
      errs.push(`Weight for provider "${p.name.trim()}" must be a non-negative integer.`)
    }
  }
  return errs
}

// ── Structured form components ───────────────────────────────────────────────

function ModelProviderForm({
  value,
  onChange,
  disabled,
  isPhone,
}: {
  value: ProviderFormState
  onChange: (next: ProviderFormState) => void
  disabled: boolean
  isPhone: boolean
}) {
  const controlStyle: CSSProperties = isPhone
    ? { ...field.control, fontSize: 16, minHeight: 44 }
    : field.control
  const set = <K extends keyof ProviderFormState>(k: K, v: ProviderFormState[K]) =>
    onChange({ ...value, [k]: v })

  return (
    <fieldset disabled={disabled} style={s.fieldset}>
      <div style={isPhone ? s.grid1 : s.grid2}>
        <Field label="Protocol">
          {(p) => (
            <select {...p} style={controlStyle} value={value.protocol} onChange={(e) => set('protocol', e.target.value as 'chat' | 'decisions')}>
              <option value="chat">chat</option>
              <option value="decisions">decisions</option>
            </select>
          )}
        </Field>
        <Field label="Latency profile">
          {(p) => (
            <select {...p} style={controlStyle} value={value.latencyProfile} onChange={(e) => set('latencyProfile', e.target.value as 'fast' | 'medium' | 'slow')}>
              <option value="fast">fast</option>
              <option value="medium">medium</option>
              <option value="slow">slow</option>
            </select>
          )}
        </Field>
      </div>

      <Field
        label="Model (spec.litellmModel)"
        help="LiteLLM identifier such as anthropic/claude-sonnet-4-6 or openai/gpt-4o."
      >
        {(p) => (
          <input
            {...p}
            style={{ ...controlStyle, fontFamily: DESIGN.font.mono }}
            value={value.litellmModel}
            onChange={(e) => set('litellmModel', e.target.value)}
            placeholder="openai/gpt-4o"
          />
        )}
      </Field>

      <div style={isPhone ? s.grid1 : s.grid2}>
        <Field label="Wire model override (spec.model)" help="Optional model ID sent verbatim on the wire (overrides spec.litellmModel prefix handling).">
          {(p) => (
            <input
              {...p}
              style={{ ...controlStyle, fontFamily: DESIGN.font.mono }}
              value={value.model}
              onChange={(e) => set('model', e.target.value)}
              placeholder="Optional"
            />
          )}
        </Field>
        <Field label="Endpoint URL (spec.baseURL)" help="Leave blank for the provider's default API endpoint.">
          {(p) => (
            <input
              {...p}
              style={{ ...controlStyle, fontFamily: DESIGN.font.mono }}
              value={value.baseURL}
              onChange={(e) => set('baseURL', e.target.value)}
              placeholder="https://api.example.com/v1"
            />
          )}
        </Field>
      </div>

      <Field label="Capabilities" help="Comma-separated tags (e.g. reasoning, code, vision, fast, cheap).">
        {(p) => (
          <input
            {...p}
            style={controlStyle}
            value={value.capabilities}
            onChange={(e) => set('capabilities', e.target.value)}
            placeholder="reasoning, code, fast"
          />
        )}
      </Field>

      <div style={isPhone ? s.grid1 : s.grid2}>
        <Field label="Context window (tokens)">
          {(p) => (
            <input
              {...p}
              inputMode="numeric"
              style={controlStyle}
              value={value.contextWindow}
              onChange={(e) => set('contextWindow', e.target.value)}
              placeholder="128000"
            />
          )}
        </Field>
        <Field label="Max output tokens">
          {(p) => (
            <input
              {...p}
              inputMode="numeric"
              style={controlStyle}
              value={value.maxOutputTokens}
              onChange={(e) => set('maxOutputTokens', e.target.value)}
              placeholder="8192"
            />
          )}
        </Field>
      </div>

      <div style={isPhone ? s.grid1 : s.grid2}>
        <Field label="Input cost (USD / 1M tokens)">
          {(p) => (
            <input
              {...p}
              inputMode="decimal"
              style={controlStyle}
              value={value.costIn}
              onChange={(e) => set('costIn', e.target.value)}
              placeholder="3.00"
            />
          )}
        </Field>
        <Field label="Output cost (USD / 1M tokens)">
          {(p) => (
            <input
              {...p}
              inputMode="decimal"
              style={controlStyle}
              value={value.costOut}
              onChange={(e) => set('costOut', e.target.value)}
              placeholder="15.00"
            />
          )}
        </Field>
      </div>

      <div style={isPhone ? s.grid1 : s.grid2}>
        <Field label="Credentials Secret name">
          {(p) => (
            <input
              {...p}
              style={{ ...controlStyle, fontFamily: DESIGN.font.mono }}
              value={value.secretName}
              onChange={(e) => set('secretName', e.target.value)}
              placeholder="provider-secret"
            />
          )}
        </Field>
        <Field label="Credentials Secret key">
          {(p) => (
            <input
              {...p}
              style={{ ...controlStyle, fontFamily: DESIGN.font.mono }}
              value={value.secretKey}
              onChange={(e) => set('secretKey', e.target.value)}
              placeholder="api-key"
            />
          )}
        </Field>
      </div>
    </fieldset>
  )
}

function ModelSelectorForm({
  value,
  onChange,
  disabled,
  isPhone,
}: {
  value: SelectorFormState
  onChange: (next: SelectorFormState) => void
  disabled: boolean
  isPhone: boolean
}) {
  const controlStyle: CSSProperties = isPhone
    ? { ...field.control, fontSize: 16, minHeight: 44 }
    : field.control

  const updateRow = (idx: number, patch: Partial<SelectorProviderRow>) => {
    const next = value.providers.map((r, i) => (i === idx ? { ...r, ...patch } : r))
    onChange({ ...value, providers: next })
  }

  const addRow = () => {
    onChange({ ...value, providers: [...value.providers, { name: '', weight: '100', routingHint: '' }] })
  }

  const removeRow = (idx: number) => {
    const next = value.providers.filter((_, i) => i !== idx)
    onChange({ ...value, providers: next.length > 0 ? next : [{ name: '', weight: '100', routingHint: '' }] })
  }

  return (
    <fieldset disabled={disabled} style={s.fieldset}>
      <Field label="Routing strategy">
        {(p) => (
          <select
            {...p}
            style={controlStyle}
            value={value.strategy}
            onChange={(e) => onChange({ ...value, strategy: e.target.value as SelectorFormState['strategy'] })}
          >
            <option value="rule-based">rule-based</option>
            <option value="llm-meta">llm-meta</option>
            <option value="hybrid">hybrid</option>
            <option value="switchyard">switchyard</option>
          </select>
        )}
      </Field>

      <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
          <span style={field.label}>Providers</span>
          <DSButton type="button" size="sm" variant="secondary" onClick={addRow}>
            <Icon icon={ICON.create} size={12} /> Add provider
          </DSButton>
        </div>
        {value.providers.map((row, idx) => (
          <div key={idx} style={s.providerCard}>
            <div style={isPhone ? s.grid1 : { display: 'grid', gridTemplateColumns: '1fr 96px auto', gap: 8, alignItems: 'end' }}>
              <Field label={`Provider ${idx + 1} name`}>
                {(p) => (
                  <input
                    {...p}
                    style={{ ...controlStyle, fontFamily: DESIGN.font.mono }}
                    value={row.name}
                    onChange={(e) => updateRow(idx, { name: e.target.value })}
                    placeholder="claude-sonnet"
                  />
                )}
              </Field>
              <Field label="Weight">
                {(p) => (
                  <input
                    {...p}
                    inputMode="numeric"
                    style={controlStyle}
                    value={row.weight}
                    onChange={(e) => updateRow(idx, { weight: e.target.value })}
                    placeholder="100"
                  />
                )}
              </Field>
              <DSButton
                type="button"
                size="sm"
                variant="ghost"
                aria-label={`Remove provider ${idx + 1}`}
                onClick={() => removeRow(idx)}
                style={{ alignSelf: isPhone ? 'flex-start' : 'flex-end' }}
              >
                Remove
              </DSButton>
            </div>
            <Field label="Routing hint (optional)">
              {(p) => (
                <input
                  {...p}
                  style={controlStyle}
                  value={row.routingHint}
                  onChange={(e) => updateRow(idx, { routingHint: e.target.value })}
                  placeholder="Use for complex reasoning or code generation"
                />
              )}
            </Field>
          </div>
        ))}
      </div>

      <Field label="Fallback chain" help="Comma-separated ModelProvider names tried in order on 429/5xx.">
        {(p) => (
          <input
            {...p}
            style={{ ...controlStyle, fontFamily: DESIGN.font.mono }}
            value={value.fallbackChain}
            onChange={(e) => onChange({ ...value, fallbackChain: e.target.value })}
            placeholder="provider-a, provider-b"
          />
        )}
      </Field>

      <div style={isPhone ? s.grid1 : s.grid2}>
        <Field label="Budget per run (USD)">
          {(p) => (
            <input
              {...p}
              inputMode="decimal"
              style={controlStyle}
              value={value.perRun}
              onChange={(e) => onChange({ ...value, perRun: e.target.value })}
              placeholder="0.50"
            />
          )}
        </Field>
        <Field label="Budget per day (USD)">
          {(p) => (
            <input
              {...p}
              inputMode="decimal"
              style={controlStyle}
              value={value.perDay}
              onChange={(e) => onChange({ ...value, perDay: e.target.value })}
              placeholder="50.00"
            />
          )}
        </Field>
      </div>
    </fieldset>
  )
}

// ── In-place Edit Dialog ─────────────────────────────────────────────────────

export interface ResourceEditDialogProps {
  kind: ResourceApiKind
  initialObject: KubeObject
  onClose: () => void
  onSaved: (updated: KubeObject) => void
}

export function ResourceEditDialog({ kind, initialObject, onClose, onSaved }: ResourceEditDialogProps) {
  const { isPhone } = useViewport()
  const meta = RESOURCE_KIND_META[kind]
  const yamlId = useId()

  const [saved, setSaved] = useState<KubeObject>(initialObject)
  const [baseObj, setBaseObj] = useState<KubeObject>(() => editableSnapshot(initialObject))
  const [mode, setMode] = useState<'form' | 'yaml'>(meta.hasForm ? 'form' : 'yaml')
  const [providerForm, setProviderForm] = useState<ProviderFormState>(() => providerFromObject(initialObject))
  const [selectorForm, setSelectorForm] = useState<SelectorFormState>(() => selectorFromObject(initialObject))
  const [yamlText, setYamlText] = useState<string>(() => stringifyYAML(editableSnapshot(initialObject)))
  const [initialYAML, setInitialYAML] = useState<string>(() => stringifyYAML(editableSnapshot(initialObject)))

  const [yamlError, setYamlError] = useState('')
  const [saveErrors, setSaveErrors] = useState<string[]>([])
  const [conflict, setConflict] = useState<{ kind: 'conflict' | 'precondition'; message: string; currentVersion?: string } | null>(null)
  const [forbiddenMsg, setForbiddenMsg] = useState('')
  const [dryStatus, setDryStatus] = useState<{ state: 'idle' | 'checking' | 'ok' | 'invalid'; errors: string[] }>({ state: 'idle', errors: [] })
  const [notice, setNotice] = useState('')
  const [saving, setSaving] = useState(false)
  const [reloading, setReloading] = useState(false)
  const feedbackRef = useRef<HTMLDivElement>(null)

  useEffect(() => {
    if (conflict || forbiddenMsg || saveErrors.length > 0 || dryStatus.state === 'invalid' || dryStatus.state === 'ok') {
      feedbackRef.current?.scrollIntoView?.({ block: 'start' })
    }
  }, [conflict, forbiddenMsg, saveErrors, dryStatus.state])

  const buildCurrentObject = useCallback((): { obj?: KubeObject; errors: string[] } => {
    if (mode === 'form') {
      if (kind === 'modelproviders') {
        const errs = validateProviderForm(providerForm)
        if (errs.length > 0) return { errors: errs }
        return { obj: applyProviderForm(baseObj, providerForm), errors: [] }
      }
      if (kind === 'modelselectors') {
        const errs = validateSelectorForm(selectorForm)
        if (errs.length > 0) return { errors: errs }
        return { obj: applySelectorForm(baseObj, selectorForm), errors: [] }
      }
    }
    const parsed = parseYAML(yamlText)
    if (parsed.error) {
      return { errors: [`YAML syntax error: ${parsed.error}`] }
    }
    if (!parsed.value || typeof parsed.value !== 'object' || Array.isArray(parsed.value)) {
      return { errors: ['The manifest must be a YAML mapping/object.'] }
    }
    return { obj: parsed.value as KubeObject, errors: [] }
  }, [mode, kind, providerForm, selectorForm, baseObj, yamlText])

  const currentComparableYAML = useMemo(() => {
    if (mode === 'yaml') return yamlText
    if (kind === 'modelproviders') return stringifyYAML(applyProviderForm(baseObj, providerForm))
    if (kind === 'modelselectors') return stringifyYAML(applySelectorForm(baseObj, selectorForm))
    return yamlText
  }, [mode, kind, baseObj, providerForm, selectorForm, yamlText])

  const dirty = currentComparableYAML !== initialYAML

  const switchMode = (nextMode: 'form' | 'yaml') => {
    if (nextMode === mode) return
    setYamlError('')
    if (nextMode === 'yaml') {
      const built = kind === 'modelproviders'
        ? applyProviderForm(baseObj, providerForm)
        : kind === 'modelselectors'
          ? applySelectorForm(baseObj, selectorForm)
          : baseObj
      setBaseObj(built)
      setYamlText(stringifyYAML(built))
      setMode('yaml')
    } else {
      const parsed = parseYAML(yamlText)
      if (parsed.error || !parsed.value || typeof parsed.value !== 'object' || Array.isArray(parsed.value)) {
        setYamlError(parsed.error ? `Fix YAML syntax before switching to Form: ${parsed.error}` : 'The manifest must be a YAML object.')
        return
      }
      const nextBase = parsed.value as KubeObject
      setBaseObj(nextBase)
      if (kind === 'modelproviders') setProviderForm(providerFromObject(nextBase))
      if (kind === 'modelselectors') setSelectorForm(selectorFromObject(nextBase))
      setMode('form')
    }
  }

  const runValidate = async () => {
    setSaveErrors([])
    setConflict(null)
    setForbiddenMsg('')
    setNotice('')
    const built = buildCurrentObject()
    if (!built.obj) {
      setDryStatus({ state: 'invalid', errors: built.errors })
      return
    }
    setDryStatus({ state: 'checking', errors: [] })
    const payload = preparePutPayload(built.obj, saved, meta.gvk)
    try {
      const res = await dryRunResource(kind, payload, {
        namespace: saved.metadata.namespace ?? '',
        name: saved.metadata.name ?? '',
      })
      if (res.valid) {
        setDryStatus({ state: 'ok', errors: [] })
      } else {
        setDryStatus({ state: 'invalid', errors: res.errors.length > 0 ? res.errors : ['Validation failed.'] })
      }
    } catch (e: unknown) {
      if (e instanceof ApiError && e.status === 409) {
        setConflict({ kind: 'conflict', message: e.message, currentVersion: e.currentResourceVersion })
        setDryStatus({ state: 'idle', errors: [] })
      } else if (e instanceof ApiError && e.status === 428) {
        setConflict({ kind: 'precondition', message: e.message })
        setDryStatus({ state: 'idle', errors: [] })
      } else if (e instanceof ApiError && e.status === 403) {
        setForbiddenMsg(e.message || `You do not have permission to edit this ${meta.lowerLabel}.`)
        setDryStatus({ state: 'idle', errors: [] })
      } else if (e instanceof ApiError && e.errors.length > 0) {
        setDryStatus({ state: 'invalid', errors: e.errors })
      } else {
        setDryStatus({ state: 'invalid', errors: [messageOf(e)] })
      }
    }
  }

  const handleSave = async (e: React.FormEvent) => {
    e.preventDefault()
    setSaveErrors([])
    setConflict(null)
    setForbiddenMsg('')
    setNotice('')
    setDryStatus({ state: 'idle', errors: [] })

    const built = buildCurrentObject()
    if (!built.obj) {
      setSaveErrors(built.errors)
      return
    }

    setSaving(true)
    const payload = preparePutPayload(built.obj, saved, meta.gvk)
    try {
      const updated = await updateResource(
        kind,
        saved.metadata.namespace ?? '',
        saved.metadata.name ?? '',
        payload,
      )
      onSaved(updated)
    } catch (err: unknown) {
      if (err instanceof ApiError && err.status === 409) {
        setConflict({
          kind: 'conflict',
          message: err.message,
          currentVersion: err.currentResourceVersion,
        })
      } else if (err instanceof ApiError && err.status === 428) {
        setConflict({
          kind: 'precondition',
          message: err.message,
        })
      } else if (err instanceof ApiError && err.status === 403) {
        setForbiddenMsg(err.message || `You do not have permission to edit this ${meta.lowerLabel}.`)
      } else if (err instanceof ApiError && err.errors.length > 0) {
        setSaveErrors(err.errors)
      } else {
        setSaveErrors([messageOf(err)])
      }
    } finally {
      setSaving(false)
    }
  }

  const handleReload = async () => {
    setReloading(true)
    setSaveErrors([])
    setForbiddenMsg('')
    setDryStatus({ state: 'idle', errors: [] })
    try {
      const fresh = await getResource(kind, saved.metadata.namespace ?? '', saved.metadata.name ?? '')
      const snap = editableSnapshot(fresh)
      const freshYAML = stringifyYAML(snap)
      setSaved(fresh)
      setBaseObj(snap)
      setProviderForm(providerFromObject(fresh))
      setSelectorForm(selectorFromObject(fresh))
      setYamlText(freshYAML)
      setInitialYAML(freshYAML)
      setConflict(null)
      setYamlError('')
      setNotice(`Reloaded latest version${fresh.metadata.resourceVersion ? ` (v${fresh.metadata.resourceVersion})` : ''}.`)
    } catch (err: unknown) {
      setSaveErrors([`Could not reload latest version: ${messageOf(err)}`])
    } finally {
      setReloading(false)
    }
  }

  return (
    <Dialog title={`Edit ${meta.label}: ${saved.metadata.name}`} onClose={onClose} width={720}>
      <div style={s.dialogMetaRow}>
        <span style={s.metaText}>
          {saved.metadata.namespace}/{saved.metadata.name}
          {saved.metadata.resourceVersion ? ` · rv ${saved.metadata.resourceVersion}` : ''}
        </span>
        {dirty && <DSChip size="sm" variant="warning" dot>Unsaved changes</DSChip>}
      </div>

      {meta.hasForm && (
        <div role="tablist" aria-label="Editor mode" style={s.tabBar}>
          <button
            type="button"
            role="tab"
            aria-selected={mode === 'form'}
            style={{ ...s.tabBtn, ...(mode === 'form' ? s.tabBtnActive : {}), ...(isPhone ? { minHeight: 44 } : {}) }}
            onClick={() => switchMode('form')}
          >
            Form
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={mode === 'yaml'}
            style={{ ...s.tabBtn, ...(mode === 'yaml' ? s.tabBtnActive : {}), ...(isPhone ? { minHeight: 44 } : {}) }}
            onClick={() => switchMode('yaml')}
          >
            YAML
          </button>
        </div>
      )}

      <div ref={feedbackRef} style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
        {conflict && (
          <div role="alert" style={{ ...s.banner, borderColor: ds.error, background: 'rgba(239,68,68,.08)' }}>
            <strong style={{ color: ds.error }}>
              {conflict.kind === 'precondition'
                ? `Version check required before saving this ${meta.lowerLabel}.`
                : `This ${meta.lowerLabel} changed since you opened it.`}
            </strong>
            <p style={s.bannerText}>
              {conflict.kind === 'precondition'
                ? `${conflict.message || 'The server requires a current metadata.resourceVersion (HTTP 428).'} Reload to fetch the current resource version before saving.`
                : `${conflict.message || 'Someone else saved a newer version.'}${conflict.currentVersion ? ` (Current version: ${conflict.currentVersion}.)` : ''} Your edits are still here and have not been saved. Reload to fetch the latest version before applying your changes.`}
            </p>
            <div style={{ display: 'flex', gap: 8, marginTop: 6 }}>
              <DSButton type="button" size="sm" variant="secondary" disabled={reloading} onClick={handleReload}>
                <Icon icon={ICON.retry} size={12} /> {reloading ? 'Reloading…' : 'Reload latest'}
              </DSButton>
            </div>
          </div>
        )}

        {forbiddenMsg && (
          <div role="alert" style={{ ...s.banner, borderColor: ds.error, background: 'rgba(239,68,68,.08)' }}>
            <strong style={{ color: ds.error }}>Permission denied (HTTP 403).</strong>
            <p style={s.bannerText}>
              {forbiddenMsg.endsWith('.') ? forbiddenMsg : `${forbiddenMsg}.`} Your edits were not saved.{' '}
              {meta.adminOnly
                ? `Ask a tenant admin to apply changes to ${meta.pluralLower}.`
                : `Check that you hold the required tenant role and that this ${meta.lowerLabel} is not platform-shared.`}
            </p>
          </div>
        )}

        {saveErrors.length > 0 && (
          <div role="alert" style={{ ...s.banner, borderColor: ds.error, background: 'rgba(239,68,68,.08)' }}>
            <strong style={{ color: ds.error }}>Changes could not be saved.</strong>
            <ul style={s.errorList}>
              {saveErrors.map((msg) => <li key={msg}>{msg}</li>)}
            </ul>
          </div>
        )}

        {dryStatus.state === 'invalid' && dryStatus.errors.length > 0 && (
          <div role="alert" style={{ ...s.banner, borderColor: ds.warning, background: 'rgba(245,158,11,.08)' }}>
            <strong style={{ color: ds.warning }}>Validation found issues.</strong>
            <ul style={s.errorList}>
              {dryStatus.errors.map((msg) => <li key={msg}>{msg}</li>)}
            </ul>
          </div>
        )}

        {dryStatus.state === 'ok' && (
          <p role="status" style={{ ...s.statusMsg, color: ds.success }}>
            <Icon icon={ICON.check} size={13} /> Validation passed — ready to save.
          </p>
        )}

        {notice && (
          <p role="status" style={{ ...s.statusMsg, color: ds.textSecondary }}>
            {notice}
          </p>
        )}
      </div>

      <form onSubmit={handleSave} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
        {mode === 'form' && kind === 'modelproviders' && (
          <ModelProviderForm
            value={providerForm}
            onChange={(next) => { setProviderForm(next); setDryStatus({ state: 'idle', errors: [] }) }}
            disabled={saving || reloading}
            isPhone={isPhone}
          />
        )}

        {mode === 'form' && kind === 'modelselectors' && (
          <ModelSelectorForm
            value={selectorForm}
            onChange={(next) => { setSelectorForm(next); setDryStatus({ state: 'idle', errors: [] }) }}
            disabled={saving || reloading}
            isPhone={isPhone}
          />
        )}

        {mode === 'yaml' && (
          <div style={field.wrap}>
            <label htmlFor={yamlId} style={field.label}>
              {meta.label} manifest (YAML)
            </label>
            <p style={field.help}>
              Edit <code>spec</code>, <code>metadata.labels</code>, or <code>metadata.annotations</code>. Name, namespace, and optimistic concurrency version are preserved automatically.
            </p>
            <textarea
              id={yamlId}
              spellCheck={false}
              disabled={saving || reloading}
              value={yamlText}
              aria-invalid={yamlError ? true : undefined}
              onChange={(e) => {
                setYamlText(e.target.value)
                setYamlError('')
                setDryStatus({ state: 'idle', errors: [] })
              }}
              style={{
                ...field.control,
                fontFamily: DESIGN.font.mono,
                fontSize: isPhone ? 16 : 13,
                lineHeight: 1.5,
                minHeight: isPhone ? 240 : 320,
                resize: 'vertical',
              }}
            />
            {yamlError && <p role="alert" style={field.error}>{yamlError}</p>}
          </div>
        )}

        <div style={isPhone ? s.footerPhone : s.footer}>
          <DSButton
            type="button"
            variant="secondary"
            disabled={saving || reloading || dryStatus.state === 'checking'}
            onClick={runValidate}
            style={isPhone ? { width: '100%' } : undefined}
          >
            {dryStatus.state === 'checking' ? 'Validating…' : 'Validate'}
          </DSButton>
          <div style={isPhone ? { display: 'flex', gap: 8, width: '100%' } : { display: 'flex', gap: 8, marginLeft: 'auto' }}>
            <DSButton
              type="button"
              variant="ghost"
              disabled={saving}
              onClick={onClose}
              style={isPhone ? { flex: 1 } : undefined}
            >
              Cancel
            </DSButton>
            <DSButton
              type="submit"
              variant="primary"
              disabled={saving || reloading || !dirty}
              style={isPhone ? { flex: 1 } : undefined}
            >
              {saving ? 'Saving…' : 'Save changes'}
            </DSButton>
          </div>
        </div>
      </form>
    </Dialog>
  )
}

// ── Ownership + Action Bar for any CRD detail view ───────────────────────────

export interface ResourceOwnershipBarProps {
  kind: ResourceApiKind
  namespace: string
  name: string
  /** Called after an in-place edit succeeds so the parent view can refresh its summary. */
  onSaved?: (updated: KubeObject) => void
  /** Optional extra control (e.g. "Open in Builder" for Agents). */
  extraAction?: ReactNode
  /** Slightly tighter spacing for dense headers like DeploymentView. */
  compact?: boolean
}

export function ResourceOwnershipBar({
  kind,
  namespace,
  name,
  onSaved,
  extraAction,
  compact = false,
}: ResourceOwnershipBarProps) {
  const { isPhone } = useViewport()
  const meta = RESOURCE_KIND_META[kind]

  const [obj, setObj] = useState<KubeObject | null>(null)
  const [editing, setEditing] = useState(false)
  const [exporting, setExporting] = useState(false)
  const [cancellingHandoff, setCancellingHandoff] = useState(false)
  const [copied, setCopied] = useState(false)
  const [statusNotice, setStatusNotice] = useState('')
  const [statusError, setStatusError] = useState('')

  const refresh = useCallback(async () => {
    try {
      const fresh = await getResource(kind, namespace, name)
      if (fresh && typeof fresh === 'object' && fresh.metadata && fresh.ownership) {
        setObj(fresh)
      }
    } catch {
      // Resource API unavailable or unmocked in isolated tests — stay unobtrusive.
    }
  }, [kind, namespace, name])

  useEffect(() => {
    let live = true
    setObj(null)
    setStatusNotice('')
    setStatusError('')
    setEditing(false)
    setExporting(false)
    getResource(kind, namespace, name)
      .then((fresh) => {
        if (live && fresh && typeof fresh === 'object' && fresh.metadata && fresh.ownership) {
          setObj(fresh)
        }
      })
      .catch(() => { /* silent fallback */ })
    return () => { live = false }
  }, [kind, namespace, name])

  if (!obj?.ownership) return null

  const ownership = obj.ownership
  const isUI = ownership.owner === 'ui'
  const editable = isUI && ownership.editable
  const handoffPending = isUI && !!ownership.handoff?.pending
  const readOnly = readOnlyExplanation(ownership, meta)
  const annotations = obj.metadata?.annotations ?? {}
  const lastModBy = annotations[LAST_MODIFIED_BY]
  const lastModAt = annotations[LAST_MODIFIED_AT]

  const copyYAML = () => {
    const text = stringifyYAML(editableSnapshot(obj))
    navigator.clipboard?.writeText(text)
      .then(() => { setCopied(true); setTimeout(() => setCopied(false), 1500) })
      .catch(() => {})
  }

  const handleCancelHandoff = async () => {
    setCancellingHandoff(true)
    setStatusError('')
    setStatusNotice('')
    try {
      await cancelHandoff(kind, namespace, name)
      await refresh()
      setStatusNotice(`Handoff to Git cancelled. This ${meta.lowerLabel} stays managed here.`)
    } catch (e: unknown) {
      setStatusError(`Could not cancel handoff: ${messageOf(e)}`)
    } finally {
      setCancellingHandoff(false)
    }
  }

  const handleSaved = (updated: KubeObject) => {
    setObj(updated)
    setEditing(false)
    setStatusError('')
    setStatusNotice(`Saved changes to ${name}.`)
    onSaved?.(updated)
  }

  return (
    <div style={compact ? s.barWrapCompact : s.barWrap} data-testid="resource-ownership-bar">
      <div style={s.actionRow}>
        <div style={s.chipGroup}>
          {isUI ? (
            <DSChip size="sm" variant={editable ? 'info' : 'neutral'}>
              {editable ? 'UI-managed' : 'UI-managed · Read-only'}
            </DSChip>
          ) : ownership.owner === 'git' ? (
            <DSChip size="sm" variant="warning">
              <Icon icon={ICON.gitBranch} size={11} /> Managed in Git
            </DSChip>
          ) : (
            <DSChip size="sm" variant="neutral">
              <Icon icon={ICON.lock} size={11} /> Read-only
            </DSChip>
          )}
          {handoffPending && (
            <DSChip size="sm" variant="warning" dot>
              GitOps handoff pending
            </DSChip>
          )}
        </div>

        <div style={isPhone ? s.btnGroupPhone : s.btnGroup}>
          {editable && (
            <>
              <DSButton type="button" size="sm" variant="primary" onClick={() => { setStatusNotice(''); setStatusError(''); setEditing(true) }}>
                <Icon icon={ICON.edit} size={12} /> Edit
              </DSButton>
              <DSButton type="button" size="sm" variant="secondary" onClick={() => { setStatusNotice(''); setStatusError(''); setExporting(true) }}>
                <Icon icon={ICON.gitBranch} size={12} /> Export to Git
              </DSButton>
            </>
          )}
          {extraAction}
        </div>
      </div>

      {(lastModBy || lastModAt) && (
        <div style={s.lastMod}>
          Last modified{lastModBy ? ` by ${lastModBy}` : ''}{lastModAt ? ` · ${formatTimestamp(lastModAt)}` : ''}
        </div>
      )}

      {readOnly && (
        <div
          role="note"
          data-testid="resource-readonly-banner"
          style={{
            ...s.banner,
            borderColor: ownership.owner === 'git' ? ds.warning : 'var(--ds-border)',
            background: ownership.owner === 'git' ? 'rgba(245,158,11,.08)' : 'var(--ds-surface)',
          }}
        >
          <div style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
            <Icon icon={ownership.owner === 'git' ? ICON.gitBranch : ICON.lock} size={13} color={ownership.owner === 'git' ? ds.warning : ds.textSecondary} />
            <strong style={{ fontSize: 12, color: ds.textPrimary }}>{readOnly.heading}</strong>
          </div>
          <p style={s.bannerText}>{readOnly.body}</p>
          {ownership.owner !== 'ui' && (
            <div style={{ display: 'flex', gap: 8, marginTop: 4 }}>
              <DSButton type="button" size="sm" variant="secondary" onClick={copyYAML}>
                <Icon icon={copied ? ICON.check : ICON.copy} size={12} /> {copied ? 'Copied YAML' : 'Copy YAML'}
              </DSButton>
            </div>
          )}
        </div>
      )}

      {handoffPending && (
        <div
          role="status"
          data-testid="resource-handoff-banner"
          style={{ ...s.banner, borderColor: ds.warning, background: 'rgba(245,158,11,.08)' }}
        >
          <strong style={{ fontSize: 12, color: ds.textPrimary }}>Being handed over to Git.</strong>
          <p style={s.bannerText}>
            You can keep editing here until {ownership.handoff.expires ? formatTimestamp(ownership.handoff.expires) : 'the handoff expires'}. Once Git adopts this {meta.lowerLabel}, it becomes read-only here.
          </p>
          {editable && (
            <div style={{ display: 'flex', gap: 8, marginTop: 4 }}>
              <DSButton type="button" size="sm" variant="secondary" disabled={cancellingHandoff} onClick={handleCancelHandoff}>
                {cancellingHandoff ? 'Cancelling…' : 'Cancel handoff'}
              </DSButton>
            </div>
          )}
        </div>
      )}

      {statusNotice && (
        <p role="status" style={{ ...s.statusMsg, color: ds.success }}>
          <Icon icon={ICON.check} size={13} /> {statusNotice}
        </p>
      )}
      {statusError && (
        <p role="alert" style={field.error}>
          {statusError}
        </p>
      )}

      {editing && (
        <ResourceEditDialog
          kind={kind}
          initialObject={obj}
          onClose={() => setEditing(false)}
          onSaved={handleSaved}
        />
      )}

      {exporting && (
        <ExportDialog
          kind={kind}
          namespace={namespace}
          name={name}
          kindLabel={meta.lowerLabel}
          onClose={() => setExporting(false)}
          onExported={() => { void refresh() }}
        />
      )}
    </div>
  )
}

const s: Record<string, CSSProperties> = {
  barWrap: {
    display: 'flex',
    flexDirection: 'column',
    gap: 10,
    marginBottom: 16,
    minWidth: 0,
  },
  barWrapCompact: {
    display: 'flex',
    flexDirection: 'column',
    gap: 8,
    padding: '8px 14px',
    borderBottom: '1px solid var(--ds-border)',
    background: 'var(--ds-surface)',
    minWidth: 0,
  },
  actionRow: {
    display: 'flex',
    alignItems: 'center',
    justifyContent: 'space-between',
    flexWrap: 'wrap',
    gap: 8,
  },
  chipGroup: {
    display: 'flex',
    alignItems: 'center',
    flexWrap: 'wrap',
    gap: 6,
  },
  btnGroup: {
    display: 'flex',
    alignItems: 'center',
    flexWrap: 'wrap',
    gap: 8,
  },
  btnGroupPhone: {
    display: 'flex',
    alignItems: 'center',
    flexWrap: 'wrap',
    gap: 8,
    width: '100%',
  },
  lastMod: {
    fontSize: 11,
    color: ds.textMuted,
    fontVariantNumeric: 'tabular-nums',
  },
  banner: {
    border: '1px solid var(--ds-border)',
    borderRadius: DESIGN.radii.md,
    padding: '10px 12px',
    display: 'flex',
    flexDirection: 'column',
    gap: 4,
    fontSize: 12,
    lineHeight: 1.45,
  },
  bannerText: {
    margin: 0,
    fontSize: 12,
    color: ds.textSecondary,
    lineHeight: 1.45,
  },
  statusMsg: {
    margin: 0,
    fontSize: 12,
    display: 'flex',
    alignItems: 'center',
    gap: 6,
  },
  dialogMetaRow: {
    display: 'flex',
    alignItems: 'center',
    justifyContent: 'space-between',
    flexWrap: 'wrap',
    gap: 8,
  },
  metaText: {
    fontSize: 12,
    color: ds.textMuted,
    fontFamily: DESIGN.font.mono,
    overflowWrap: 'anywhere',
  },
  tabBar: {
    display: 'flex',
    gap: 4,
    borderBottom: '1px solid var(--ds-border)',
  },
  tabBtn: {
    background: 'transparent',
    borderTop: 'none',
    borderLeft: 'none',
    borderRight: 'none',
    borderBottom: '2px solid transparent',
    padding: '6px 14px',
    fontSize: 13,
    fontWeight: 500,
    color: ds.textSecondary,
    cursor: 'pointer',
    fontFamily: DESIGN.font.family,
  },
  tabBtnActive: {
    color: ds.textPrimary,
    borderBottom: `2px solid ${ds.accent}`,
    fontWeight: 600,
  },
  fieldset: {
    border: 'none',
    margin: 0,
    padding: 0,
    display: 'flex',
    flexDirection: 'column',
    gap: 12,
    minWidth: 0,
  },
  grid1: {
    display: 'grid',
    gridTemplateColumns: '1fr',
    gap: 10,
  },
  grid2: {
    display: 'grid',
    gridTemplateColumns: '1fr 1fr',
    gap: 10,
  },
  providerCard: {
    border: '1px solid var(--ds-border)',
    borderRadius: DESIGN.radii.md,
    padding: 10,
    display: 'flex',
    flexDirection: 'column',
    gap: 8,
    background: 'var(--ds-surface)',
  },
  errorList: {
    margin: '4px 0 0',
    paddingLeft: 18,
    color: ds.error,
    fontSize: 12,
    lineHeight: 1.4,
  },
  footer: {
    display: 'flex',
    alignItems: 'center',
    gap: 8,
    paddingTop: 6,
    borderTop: '1px solid var(--ds-border)',
  },
  footerPhone: {
    display: 'flex',
    flexDirection: 'column',
    gap: 8,
    paddingTop: 8,
    borderTop: '1px solid var(--ds-border)',
  },
}

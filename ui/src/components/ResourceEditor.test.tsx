import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { ApiError, type KubeObject, type Ownership } from '../api/builder'
import { ResourceOwnershipBar } from './ResourceEditor'

const m = vi.hoisted(() => ({
  getResource: vi.fn(),
  updateResource: vi.fn(),
  dryRunResource: vi.fn(),
  exportResource: vi.fn(),
  cancelHandoff: vi.fn(),
}))

vi.mock('../api/builder', async (orig) => {
  const actual = await orig<typeof import('../api/builder')>()
  return {
    ...actual,
    getResource: (...a: unknown[]) => m.getResource(...a),
    updateResource: (...a: unknown[]) => m.updateResource(...a),
    dryRunResource: (...a: unknown[]) => m.dryRunResource(...a),
    exportResource: (...a: unknown[]) => m.exportResource(...a),
    cancelHandoff: (...a: unknown[]) => m.cancelHandoff(...a),
  }
})

const UI_EDITABLE: Ownership = { owner: 'ui', editable: true, handoff: { pending: false } }
const UI_READONLY: Ownership = { owner: 'ui', editable: false, handoff: { pending: false } }
const GIT_OWNED: Ownership = { owner: 'git', tool: 'Argo CD', app: 'homelab-apps', editable: false, handoff: { pending: false } }

function modelProvider(over: Partial<KubeObject> = {}, ownership: Ownership = UI_EDITABLE): KubeObject {
  return {
    apiVersion: 'agentorca.agentorca.io/v1alpha1',
    kind: 'ModelProvider',
    metadata: {
      name: 'glm-flash',
      namespace: 'default',
      resourceVersion: '42',
      annotations: {
        'agentorca.io/owner': 'ui',
        'agentorca.io/last-modified-by': 'alice@example.com',
        'agentorca.io/last-modified-at': '2026-12-31T12:00:00Z',
      },
      ...over.metadata,
    },
    spec: {
      protocol: 'chat',
      litellmModel: 'openai/glm-5-3-flash',
      baseURL: 'http://maple-proxy:8080/v1',
      latencyProfile: 'fast',
      capabilities: ['fast', 'code'],
      constraints: {
        contextWindow: 128000,
        costPerMillionInputTokens: '0.50',
        costPerMillionOutputTokens: '1.50',
      },
      credentialsRef: { name: 'maple-key', key: 'api-key' },
      ...((over.spec as Record<string, unknown> | undefined) ?? {}),
    },
    ownership,
  }
}

function modelSelector(ownership: Ownership = UI_EDITABLE): KubeObject {
  return {
    apiVersion: 'agentorca.agentorca.io/v1alpha1',
    kind: 'ModelSelector',
    metadata: { name: 'default-router', namespace: 'default', resourceVersion: '11' },
    spec: {
      strategy: 'rule-based',
      providers: [{ name: 'glm-flash', weight: 100, routingHint: 'Fast general chat' }],
      fallbackChain: ['claude-sonnet'],
      budgetCap: { perRun: '0.50', perDay: '25.00' },
    },
    ownership,
  }
}

function mcpServer(ownership: Ownership = UI_EDITABLE): KubeObject {
  return {
    apiVersion: 'agentorca.agentorca.io/v1alpha1',
    kind: 'MCPServer',
    metadata: { name: 'github-mcp', namespace: 'default', resourceVersion: '7' },
    spec: {
      transport: 'http',
      url: 'http://github-mcp:8080/mcp',
      allowedAgents: ['coder'],
    },
    ownership,
  }
}

beforeEach(() => {
  vi.clearAllMocks()
})

describe('ResourceOwnershipBar & ResourceEditDialog', () => {
  it('edits a UI-managed ModelProvider in place and preserves resourceVersion', async () => {
    const user = userEvent.setup()
    const onSaved = vi.fn()
    m.getResource.mockResolvedValue(modelProvider())
    const updated = modelProvider({
      metadata: {
        name: 'glm-flash',
        namespace: 'default',
        resourceVersion: '43',
        annotations: { 'agentorca.io/owner': 'ui', 'agentorca.io/last-modified-by': 'bob@example.com' },
      },
      spec: { latencyProfile: 'medium', model: 'glm-5-3-flash' },
    })
    m.updateResource.mockResolvedValue(updated)

    render(<ResourceOwnershipBar kind="modelproviders" namespace="default" name="glm-flash" onSaved={onSaved} />)

    expect(await screen.findByText('UI-managed')).toBeInTheDocument()
    expect(screen.getByText(/Last modified by alice@example\.com/)).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Edit' }))
    expect(screen.getByRole('dialog', { name: /Edit Model Provider: glm-flash/ })).toBeInTheDocument()

    const wireInput = screen.getByLabelText(/Wire model override/)
    await user.type(wireInput, 'glm-5-3-flash')
    await user.selectOptions(screen.getByLabelText('Latency profile'), 'medium')

    // Switch Form -> YAML -> Form to verify round-trip sync
    await user.click(screen.getByRole('tab', { name: 'YAML' }))
    const yamlArea = screen.getByLabelText(/Model Provider manifest/) as HTMLTextAreaElement
    expect(yamlArea.value).toContain('model: glm-5-3-flash')
    expect(yamlArea.value).toContain('latencyProfile: medium')
    expect(yamlArea.value).not.toContain('resourceVersion')
    await user.click(screen.getByRole('tab', { name: 'Form' }))

    await user.click(screen.getByRole('button', { name: 'Save changes' }))

    await waitFor(() => expect(m.updateResource).toHaveBeenCalledTimes(1))
    const [kind, ns, name, body] = m.updateResource.mock.calls[0] as [string, string, string, KubeObject]
    expect(kind).toBe('modelproviders')
    expect(ns).toBe('default')
    expect(name).toBe('glm-flash')
    expect(body.metadata.resourceVersion).toBe('42')
    expect(body.spec).toMatchObject({
      litellmModel: 'openai/glm-5-3-flash',
      model: 'glm-5-3-flash',
      latencyProfile: 'medium',
      credentialsRef: { name: 'maple-key', key: 'api-key' },
    })
    expect(onSaved).toHaveBeenCalledWith(updated)
    expect(await screen.findByText(/Saved changes to glm-flash/)).toBeInTheDocument()
  })

  it('edits a ModelSelector via its structured form', async () => {
    const user = userEvent.setup()
    m.getResource.mockResolvedValue(modelSelector())
    m.updateResource.mockResolvedValue(modelSelector())

    render(<ResourceOwnershipBar kind="modelselectors" namespace="default" name="default-router" />)
    await user.click(await screen.findByRole('button', { name: 'Edit' }))

    await user.selectOptions(screen.getByLabelText('Routing strategy'), 'hybrid')
    const weightInput = screen.getByLabelText('Weight')
    await user.clear(weightInput)
    await user.type(weightInput, '80')

    await user.click(screen.getByRole('button', { name: 'Save changes' }))

    await waitFor(() => expect(m.updateResource).toHaveBeenCalledTimes(1))
    const [, , , body] = m.updateResource.mock.calls[0] as [string, string, string, KubeObject]
    expect(body.metadata.resourceVersion).toBe('11')
    expect(body.spec).toMatchObject({
      strategy: 'hybrid',
      providers: [{ name: 'glm-flash', weight: 80, routingHint: 'Fast general chat' }],
    })
  })

  it('surfaces 422 validation errors and dry-run validation results without losing edits', async () => {
    const user = userEvent.setup()
    m.getResource.mockResolvedValue(modelProvider())
    m.dryRunResource.mockResolvedValue({ valid: false, errors: ['spec.baseURL: must use http or https'] })
    m.updateResource.mockRejectedValue(new ApiError(422, 'invalid spec', ['spec.litellmModel: must contain provider/model']))

    render(<ResourceOwnershipBar kind="modelproviders" namespace="default" name="glm-flash" />)
    await user.click(await screen.findByRole('button', { name: 'Edit' }))

    const modelInput = screen.getByLabelText(/Model \(spec\.litellmModel\)/)
    await user.clear(modelInput)
    await user.type(modelInput, 'bare-model')

    await user.click(screen.getByRole('button', { name: 'Validate' }))
    expect(await screen.findByText('spec.baseURL: must use http or https')).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Save changes' }))
    expect(await screen.findByText('spec.litellmModel: must contain provider/model')).toBeInTheDocument()
    // User's edit stays intact in the input
    expect((screen.getByLabelText(/Model \(spec\.litellmModel\)/) as HTMLInputElement).value).toBe('bare-model')
  })

  it('handles 409 optimistic concurrency conflict and reloads the latest version', async () => {
    const user = userEvent.setup()
    m.getResource
      .mockResolvedValueOnce(modelProvider())
      .mockResolvedValueOnce(modelProvider({
        metadata: { name: 'glm-flash', namespace: 'default', resourceVersion: '49' },
        spec: { latencyProfile: 'slow' },
      }))
    m.updateResource.mockRejectedValue(new ApiError(409, 'ModelProvider default/glm-flash changed since you read it', [], '49'))

    render(<ResourceOwnershipBar kind="modelproviders" namespace="default" name="glm-flash" />)
    await user.click(await screen.findByRole('button', { name: 'Edit' }))

    await user.selectOptions(screen.getByLabelText('Latency profile'), 'medium')
    await user.click(screen.getByRole('button', { name: 'Save changes' }))

    expect(await screen.findByText(/This model provider changed since you opened it/)).toBeInTheDocument()
    expect(screen.getByText(/Current version: 49/)).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Reload latest' }))
    expect(await screen.findByText(/Reloaded latest version \(v49\)/)).toBeInTheDocument()
    expect((screen.getByLabelText('Latency profile') as HTMLSelectElement).value).toBe('slow')
  })

  it('shows read-only GitOps indicator without Edit or Export buttons for Git-owned resources', async () => {
    m.getResource.mockResolvedValue(modelProvider({}, GIT_OWNED))

    render(<ResourceOwnershipBar kind="modelproviders" namespace="default" name="glm-flash" />)

    expect(await screen.findByText('Managed in Git')).toBeInTheDocument()
    expect(screen.getByText(/Managed in Git by Argo CD \(homelab-apps\)/)).toBeInTheDocument()
    expect(screen.getByText(/Changes are made in Git, so this model provider is read-only here/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Edit' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Export to Git' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Copy YAML' })).toBeInTheDocument()
  })

  it('shows role-based read-only indicator when UI-managed resource is not editable by caller', async () => {
    m.getResource.mockResolvedValue(modelProvider({}, UI_READONLY))

    render(<ResourceOwnershipBar kind="modelproviders" namespace="default" name="glm-flash" />)

    expect(await screen.findByText('UI-managed · Read-only')).toBeInTheDocument()
    expect(screen.getByText(/Editing model providers requires the tenant admin role/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Edit' })).not.toBeInTheDocument()
  })

  it('exports for GitOps handoff, displays pending handoff banner, and cancels handoff', async () => {
    const user = userEvent.setup()
    const pendingOwn: Ownership = {
      owner: 'ui',
      editable: true,
      handoff: { pending: true, expires: '2030-01-02T03:04:05Z' },
    }
    m.getResource
      .mockResolvedValueOnce(modelProvider())
      .mockResolvedValueOnce(modelProvider({}, pendingOwn))
      .mockResolvedValueOnce(modelProvider())
    m.exportResource.mockResolvedValue('apiVersion: agentorca.agentorca.io/v1alpha1\nkind: ModelProvider\nmetadata:\n  name: glm-flash\n')
    m.cancelHandoff.mockResolvedValue(undefined)

    render(<ResourceOwnershipBar kind="modelproviders" namespace="default" name="glm-flash" />)

    await user.click(await screen.findByRole('button', { name: 'Export to Git' }))
    expect(await screen.findByRole('dialog', { name: 'Export to Git' })).toBeInTheDocument()
    expect(screen.getByText(/this model provider can still be edited here/)).toBeInTheDocument()
    await waitFor(() => expect(m.exportResource).toHaveBeenCalledWith('modelproviders', 'default', 'glm-flash'))
    expect((await screen.findByLabelText('Manifest') as HTMLTextAreaElement).value).toContain('kind: ModelProvider')

    await user.click(screen.getByRole('button', { name: 'Done' }))
    expect(await screen.findByText('Being handed over to Git.')).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Cancel handoff' }))
    await waitFor(() => expect(m.cancelHandoff).toHaveBeenCalledWith('modelproviders', 'default', 'glm-flash'))
    expect(await screen.findByText(/Handoff to Git cancelled/)).toBeInTheDocument()
  })

  it('edits YAML-only CRDs (e.g. MCPServer) and catches YAML syntax errors inline', async () => {
    const user = userEvent.setup()
    m.getResource.mockResolvedValue(mcpServer())
    m.updateResource.mockResolvedValue(mcpServer())

    render(<ResourceOwnershipBar kind="mcpservers" namespace="default" name="github-mcp" />)
    await user.click(await screen.findByRole('button', { name: 'Edit' }))

    const area = screen.getByLabelText(/MCP Server manifest/) as HTMLTextAreaElement
    await user.clear(area)
    await user.click(area)
    await user.paste('spec:\n  url: [broken')
    await user.click(screen.getByRole('button', { name: 'Save changes' }))
    expect(await screen.findByText(/YAML syntax error/)).toBeInTheDocument()
    expect(m.updateResource).not.toHaveBeenCalled()

    await user.clear(area)
    await user.click(area)
    await user.paste('spec:\n  transport: http\n  url: http://github-mcp:9090/mcp\n')
    await user.click(screen.getByRole('button', { name: 'Save changes' }))
    await waitFor(() => expect(m.updateResource).toHaveBeenCalledTimes(1))
    const [kind, , , body] = m.updateResource.mock.calls[0] as [string, string, string, KubeObject]
    expect(kind).toBe('mcpservers')
    expect(body.metadata.resourceVersion).toBe('7')
    expect((body.spec as Record<string, unknown>).url).toBe('http://github-mcp:9090/mcp')
  })

  it('handles 403 Forbidden and 428 Precondition Required coherently', async () => {
    const user = userEvent.setup()
    m.getResource
      .mockResolvedValueOnce(modelProvider())
      .mockResolvedValueOnce(modelProvider({ metadata: { name: 'glm-flash', namespace: 'default', resourceVersion: '44' } }))
    m.updateResource
      .mockRejectedValueOnce(new ApiError(403, 'this needs the admin role in your tenant'))
      .mockRejectedValueOnce(new ApiError(428, 'metadata.resourceVersion is required on update'))

    render(<ResourceOwnershipBar kind="modelproviders" namespace="default" name="glm-flash" />)
    await user.click(await screen.findByRole('button', { name: 'Edit' }))

    await user.selectOptions(screen.getByLabelText('Latency profile'), 'medium')
    await user.click(screen.getByRole('button', { name: 'Save changes' }))
    expect(await screen.findByText(/Permission denied \(HTTP 403\)/)).toBeInTheDocument()
    expect(screen.getByText(/this needs the admin role in your tenant/)).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Save changes' }))
    expect(await screen.findByText(/Version check required before saving this model provider/)).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Reload latest' }))
    expect(await screen.findByText(/Reloaded latest version \(v44\)/)).toBeInTheDocument()
  })

  it('shows unknown-owner read-only indicator with Copy YAML', async () => {
    const unknownOwn: Ownership = { owner: 'unknown', editable: false, handoff: { pending: false } }
    m.getResource.mockResolvedValue(modelProvider({}, unknownOwn))

    render(<ResourceOwnershipBar kind="modelproviders" namespace="default" name="glm-flash" />)

    expect(await screen.findByText('Read-only')).toBeInTheDocument()
    expect(screen.getByText(/was not created in this UI and has no GitOps owner annotation/)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Edit' })).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Copy YAML' })).toBeInTheDocument()
  })
})

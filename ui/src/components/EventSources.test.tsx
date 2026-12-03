import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router'

const mockListSources = vi.fn()
const mockCreate = vi.fn()
const mockTest = vi.fn()
const mockSetEnabled = vi.fn()
const mockDelete = vi.fn()
const mockListWorkflows = vi.fn()

vi.mock('../api/integrations', async () => {
  const actual = await vi.importActual<typeof import('../api/integrations')>('../api/integrations')
  return {
    ...actual,
    listEventSources: (...a: unknown[]) => mockListSources(...a),
    createTrigger: (...a: unknown[]) => mockCreate(...a),
    testTrigger: (...a: unknown[]) => mockTest(...a),
    setTriggerEnabled: (...a: unknown[]) => mockSetEnabled(...a),
    deleteTrigger: (...a: unknown[]) => mockDelete(...a),
  }
})
vi.mock('../api/sse', () => ({
  listWorkflows: (...a: unknown[]) => mockListWorkflows(...a),
}))

import { EventSources } from './EventSources'

describe('EventSources', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    mockListWorkflows.mockResolvedValue([
      {
        name: 'soc-triage',
        namespace: 'default',
        mode: 'template',
        phase: 'Template',
        stepCount: 3,
        totalSpendUSD: '0',
        parameters: [{ name: 'alert_json', type: 'string', required: true }],
      },
    ])
  })

  it('connects an Elastic Security source, shows the one-time secret and fires a test event', async () => {
    const createdTrigger = {
      id: 'trg_00000000000000000000000000000001',
      namespace: 'default',
      agent: '',
      name: 'Elastic prod',
      targetKind: 'workflow' as const,
      workflowTemplate: 'soc-triage',
      targetParam: 'alert_json',
      authMode: 'bearer' as const,
      protocol: 'raw' as const,
      preset: 'elastic',
      inputPath: '',
      rateLimitPerMin: 30,
      enabled: true,
      createdBy: 'ada',
      createdAt: '2026-01-01T00:00:00Z',
      fireCount: 0,
      refusedCount: 0,
      hookPath: '/hooks/trg_00000000000000000000000000000001',
      hookUrl: 'https://hooks.example.com/hooks/trg_00000000000000000000000000000001',
    }
    mockListSources.mockResolvedValueOnce([]).mockResolvedValue([createdTrigger])
    mockCreate.mockResolvedValue({
      trigger: createdTrigger,
      secret: 'orca_wh_secret123',
      hookPath: createdTrigger.hookPath,
      hookUrl: createdTrigger.hookUrl,
    })
    mockTest.mockResolvedValue({
      namespace: 'default',
      triggerId: createdTrigger.id,
      workflowName: 'soc-triage-ab12',
    })

    render(
      <MemoryRouter>
        <EventSources />
      </MemoryRouter>,
    )

    expect(await screen.findByText('No event sources are connected yet.')).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: /Elastic Security/i }))

    const dialog = await screen.findByRole('dialog', { name: 'Connect Elastic Security' })
    await userEvent.type(within(dialog).getByLabelText('Name'), 'Elastic prod')
    await userEvent.click(within(dialog).getByRole('button', { name: 'Start setup' }))

    await waitFor(() =>
      expect(mockCreate).toHaveBeenCalledWith(
        expect.objectContaining({
          namespace: 'default',
          workflowTemplate: 'soc-triage',
          targetParam: 'alert_json',
          name: 'Elastic prod',
          authMode: 'bearer',
          protocol: 'raw',
          preset: 'elastic',
        }),
      ),
    )

    expect(await screen.findByText('orca_wh_secret123')).toBeInTheDocument()
    expect(screen.getByText('https://hooks.example.com/hooks/trg_00000000000000000000000000000001')).toBeInTheDocument()

    const setup = screen.getByRole('group', { name: 'Set up Elastic prod' })
    await userEvent.click(within(setup).getByRole('button', { name: 'Send test event' }))
    expect(await within(setup).findByRole('link', { name: 'soc-triage-ab12' })).toHaveAttribute(
      'href',
      '/workflows/default/soc-triage-ab12',
    )
  })

  it('surfaces Needs attention when the latest request failed auth', async () => {
    mockListSources.mockResolvedValue([
      {
        id: 'trg_00000000000000000000000000000002',
        namespace: 'default',
        agent: '',
        name: 'Alertmanager',
        targetKind: 'workflow',
        workflowTemplate: 'soc-triage',
        targetParam: 'alert_json',
        authMode: 'bearer',
        protocol: 'raw',
        preset: 'alertmanager',
        inputPath: '',
        rateLimitPerMin: 30,
        enabled: true,
        createdBy: 'ada',
        createdAt: '2026-01-01T00:00:00Z',
        fireCount: 3,
        lastFiredAt: '2026-01-01T00:01:00Z',
        refusedCount: 2,
        lastAuthError: 'the bearer token is not this event source\'s secret',
        lastAuthErrorAt: '2026-01-01T00:05:00Z',
      },
    ])

    render(
      <MemoryRouter>
        <EventSources />
      </MemoryRouter>,
    )

    expect(await screen.findByText('Needs attention')).toBeInTheDocument()
    expect(screen.getByRole('alert')).toHaveTextContent('the bearer token is not this event source\'s secret')
    expect(screen.getByText(/3 received, 2 refused/)).toBeInTheDocument()
  })
})

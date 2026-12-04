import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

const mockListWorkflows = vi.fn()
const mockListExperiments = vi.fn()
vi.mock('../api/sse', () => ({
  listRuns: vi.fn(() => Promise.resolve([])),
  listDeployments: vi.fn(() => Promise.resolve([])),
  getCosts: vi.fn(() => Promise.resolve({ totalUSD: '0' })),
  listWorkflows: (...a: unknown[]) => mockListWorkflows(...a),
}))
vi.mock('../api/evals', async () => {
  const actual = await vi.importActual<typeof import('../api/evals')>('../api/evals')
  return { ...actual, listExperiments: (...a: unknown[]) => mockListExperiments(...a) }
})

import { ResourceList } from './ResourceList'

const exp = (id: number, status: string, kind: 'workflow' | 'agent', name = '') => ({
  id, namespace: 'team-a', datasetId: 6, datasetVersion: 1, name, status, repeats: 1, budgetUsd: 1, spentUsd: 0,
  resultsDone: 32, resultsTotal: 600,
  arms: [kind === 'workflow' ? { label: 'workflow', kind, workflowTemplate: 'soc-triage' } : { label: 'a', kind, agent: 'helper' }],
})

describe('Workflows list: Experiments', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    mockListWorkflows.mockResolvedValue([])
    mockListExperiments.mockResolvedValue({
      experiments: [exp(9, 'running', 'workflow', 'Replay soc-triage-dev-smoke -> soc-triage'), exp(8, 'complete', 'workflow'), exp(7, 'running', 'agent', 'agent only')],
      nextCursor: '',
    })
  })

  it('lists the experiments that run a workflow, active first, and opens one', async () => {
    const onSelect = vi.fn()
    render(<ResourceList tab="workflows" namespace="team-a" selection={null} onSelect={onSelect} />)
    await userEvent.click(await screen.findByRole('button', { name: 'Experiments' }))

    const active = await screen.findByRole('button', { name: /Active/ })
    expect(active).toHaveTextContent('1')
    expect(screen.getByRole('button', { name: /Finished/ })).toHaveTextContent('1')
    expect(screen.queryByText('agent only')).not.toBeInTheDocument()
    const item = screen.getByRole('button', { name: /Replay soc-triage-dev-smoke/ })
    expect(within(item).getByText(/soc-triage · 32 of 600/)).toBeInTheDocument()
    expect(screen.getByText('Experiment #8')).toBeInTheDocument()

    await userEvent.click(item)
    expect(onSelect).toHaveBeenCalledWith({ kind: 'experiment', name: '9', namespace: 'team-a' })
    expect(mockListExperiments).toHaveBeenCalledWith({ namespace: 'team-a', limit: 100 })
  })

  it('starts on Experiments when an experiment is open', async () => {
    render(<ResourceList tab="workflows" namespace="team-a" selection={{ kind: 'experiment', name: '9', namespace: '' }} onSelect={vi.fn()} />)
    expect(await screen.findByRole('button', { name: 'Experiments' })).toHaveAttribute('aria-pressed', 'true')
  })
})

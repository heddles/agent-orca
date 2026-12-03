import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes, useLocation } from 'react-router'

const mockListDatasets = vi.fn()
const mockListExperiments = vi.fn()
const mockReplay = vi.fn()
const mockListWorkflows = vi.fn()

vi.mock('../api/evals', async () => {
  const actual = await vi.importActual<typeof import('../api/evals')>('../api/evals')
  return {
    ...actual,
    listDatasets: (...a: unknown[]) => mockListDatasets(...a),
    listExperiments: (...a: unknown[]) => mockListExperiments(...a),
    replayDatasetToWorkflow: (...a: unknown[]) => mockReplay(...a),
  }
})
vi.mock('../api/sse', () => ({
  listWorkflows: (...a: unknown[]) => mockListWorkflows(...a),
}))

import { DatasetReplayForm, DatasetRunsSection } from './DatasetReplay'

function Where() {
  return <div data-testid="where">{useLocation().pathname}</div>
}

describe('DatasetReplayForm & DatasetRunsSection', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    mockListDatasets.mockResolvedValue([
      { id: 6, namespace: 'default', name: 'soc-triage-dev-smoke', version: 1, caseCount: 600, createdBy: 'ada', createdAt: '', updatedAt: '' },
    ])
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
    mockReplay.mockResolvedValue({
      experimentId: 42,
      datasetId: 6,
      datasetName: 'soc-triage-dev-smoke',
      workflowTemplate: 'soc-triage',
      namespace: 'default',
      batchSize: 50,
      totalCases: 600,
      experiment: { id: 42, status: 'queued', arms: [] },
    })
    mockListExperiments.mockResolvedValue({
      experiments: [
        {
          id: 42,
          namespace: 'default',
          datasetId: 6,
          datasetVersion: 1,
          name: 'Replay soc-triage-dev-smoke -> soc-triage',
          status: 'running',
          arms: [{ label: 'workflow', kind: 'workflow', workflowTemplate: 'soc-triage', inputParam: 'alert_json' }],
          repeats: 1,
          budgetUsd: 25,
          spentUsd: 1.25,
          concurrency: 50,
          cases: 600,
          resultsDone: 150,
          resultsTotal: 600,
          createdBy: 'ada',
          createdAt: '2026-12-03T00:00:00Z',
        },
      ],
      nextCursor: '',
    })
  })

  it('queues a durable batch replay experiment and navigates to its live tracking page', async () => {
    render(
      <MemoryRouter initialEntries={['/evaluate/6']}>
        <Routes>
          <Route
            path="*"
            element={
              <>
                <DatasetReplayForm
                  dataset={{ id: 6, namespace: 'default', name: 'soc-triage-dev-smoke', version: 1, caseCount: 600, createdBy: 'ada', createdAt: '', updatedAt: '' }}
                />
                <Where />
              </>
            }
          />
        </Routes>
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByLabelText('Workflow template')).toHaveValue('default/soc-triage'))
    await userEvent.clear(screen.getByLabelText('Batch size (in flight)'))
    await userEvent.type(screen.getByLabelText('Batch size (in flight)'), '50')
    await userEvent.click(screen.getByRole('button', { name: 'Start dataset run' }))

    await waitFor(() =>
      expect(mockReplay).toHaveBeenCalledWith(6, {
        namespace: 'default',
        workflowTemplate: 'soc-triage',
        targetParam: 'alert_json',
        outputStep: undefined,
        batchSize: 50,
        budgetUsd: 25,
      }),
    )
    await waitFor(() => expect(screen.getByTestId('where')).toHaveTextContent('/evaluate/experiments/42'))
  })

  it('shows persistent workflow & evaluation runs attributed to the dataset', async () => {
    render(
      <MemoryRouter>
        <DatasetRunsSection datasetId={6} namespace="default" />
      </MemoryRouter>,
    )

    expect(await screen.findByRole('link', { name: 'Replay soc-triage-dev-smoke -> soc-triage' })).toHaveAttribute(
      'href',
      '/evaluate/experiments/42',
    )
    expect(screen.getByText('150 of 600')).toBeInTheDocument()
    expect(screen.getByText('workflow soc-triage (alert_json)')).toBeInTheDocument()
    expect(screen.getByText('50')).toBeInTheDocument()
  })
})

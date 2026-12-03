import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router'

const mockListDatasets = vi.fn()
const mockReplay = vi.fn()
const mockListWorkflows = vi.fn()

vi.mock('../api/evals', async () => {
  const actual = await vi.importActual<typeof import('../api/evals')>('../api/evals')
  return {
    ...actual,
    listDatasets: (...a: unknown[]) => mockListDatasets(...a),
    replayDatasetToWorkflow: (...a: unknown[]) => mockReplay(...a),
  }
})
vi.mock('../api/sse', () => ({
  listWorkflows: (...a: unknown[]) => mockListWorkflows(...a),
}))

import { DatasetReplayForm } from './DatasetReplay'

describe('DatasetReplayForm', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    mockListDatasets.mockResolvedValue([
      { id: 6, namespace: 'default', name: 'soc-triage-dev-smoke', version: 1, caseCount: 600, createdAt: '', updatedAt: '' },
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
      datasetId: 6,
      datasetName: 'soc-triage-dev-smoke',
      workflowTemplate: 'soc-triage',
      namespace: 'default',
      started: 2,
      runs: [
        { caseId: 1, workflowName: 'soc-triage-ds6-c1-abcd', namespace: 'default' },
        { caseId: 2, workflowName: 'soc-triage-ds6-c2-ef01', namespace: 'default' },
      ],
    })
  })

  it('replays from a fixed dataset into an auto-selected workflow template and links the started runs', async () => {
    render(
      <MemoryRouter>
        <DatasetReplayForm
          dataset={{ id: 6, namespace: 'default', name: 'soc-triage-dev-smoke', version: 1, caseCount: 600, createdBy: 'ada', createdAt: '', updatedAt: '' }}
        />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByLabelText('Workflow template')).toHaveValue('default/soc-triage'))
    await userEvent.clear(screen.getByLabelText('Cases to replay'))
    await userEvent.type(screen.getByLabelText('Cases to replay'), '2')
    await userEvent.type(screen.getByLabelText('Tag filter (optional)'), 'malicious')
    await userEvent.click(screen.getByRole('button', { name: 'Replay into workflow' }))

    await waitFor(() =>
      expect(mockReplay).toHaveBeenCalledWith(6, {
        namespace: 'default',
        workflowTemplate: 'soc-triage',
        targetParam: 'alert_json',
        inputPath: undefined,
        limit: 2,
        tag: 'malicious',
      }),
    )

    expect(await screen.findByRole('link', { name: 'soc-triage-ds6-c1-abcd' })).toHaveAttribute(
      'href',
      '/workflows/default/soc-triage-ds6-c1-abcd',
    )
    expect(screen.getByRole('link', { name: 'soc-triage-ds6-c2-ef01' })).toHaveAttribute(
      'href',
      '/workflows/default/soc-triage-ds6-c2-ef01',
    )
  })

  it('replays from a fixed workflow template by picking a dataset', async () => {
    render(
      <MemoryRouter>
        <DatasetReplayForm
          workflowTemplate={{
            namespace: 'default',
            name: 'soc-triage',
            parameters: [{ name: 'alert_json', type: 'string', required: true }],
          }}
        />
      </MemoryRouter>,
    )

    await waitFor(() => expect(screen.getByLabelText('Dataset')).toHaveValue('6'))
    await userEvent.click(screen.getByRole('button', { name: 'Replay into workflow' }))

    await waitFor(() =>
      expect(mockReplay).toHaveBeenCalledWith(6, {
        namespace: 'default',
        workflowTemplate: 'soc-triage',
        targetParam: 'alert_json',
        inputPath: undefined,
        limit: 5,
        tag: undefined,
      }),
    )
  })
})

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router'

const mockListExperiments = vi.fn()
const mockListDatasets = vi.fn()
const mockCreateExperiment = vi.fn()
const mockGetCatalog = vi.fn()
const mockListModelProviders = vi.fn()
const mockListWorkflows = vi.fn()

vi.mock('../api/evals', async () => {
  const actual = await vi.importActual<typeof import('../api/evals')>('../api/evals')
  return {
    ...actual,
    listExperiments: (...a: unknown[]) => mockListExperiments(...a),
    listDatasets: (...a: unknown[]) => mockListDatasets(...a),
    createExperiment: (...a: unknown[]) => mockCreateExperiment(...a),
  }
})
vi.mock('../api/catalog', () => ({ getCatalog: (...a: unknown[]) => mockGetCatalog(...a) }))
vi.mock('../api/sse', () => ({
  listModelProviders: (...a: unknown[]) => mockListModelProviders(...a),
  listWorkflows: (...a: unknown[]) => mockListWorkflows(...a),
}))
vi.mock('../api/revisions', () => ({ listRevisions: vi.fn(() => Promise.resolve({ revisions: [] })) }))
vi.mock('../lib/access', () => ({ canWriteEvals: () => true, useRoles: () => ['builder'] }))
vi.mock('../lib/namespace', () => ({ useNamespace: () => ({ namespace: 'default', setNamespace: vi.fn() }) }))

import { EvalExperiments } from './EvalExperiments'
import { configFromForm, emptyGraderForm, formFromConfig, summarizeGrader } from '../lib/graderForm'

describe('graderForm json_field_equals reference mode', () => {
  it('round-trips useReference and fallbackPlain without requiring a static value', () => {
    const form = { ...emptyGraderForm(), path: 'verdict', useReference: true, fallbackPlain: true }
    const built = configFromForm('json_field_equals', form)
    expect(built).toEqual({ ok: true, config: { path: 'verdict', useReference: true, fallbackPlain: true } })
    if (built.ok) {
      expect(summarizeGrader('json_field_equals', built.config)).toBe('verdict = case reference')
      const back = formFromConfig('json_field_equals', built.config)
      expect(back.path).toBe('verdict')
      expect(back.useReference).toBe(true)
      expect(back.fallbackPlain).toBe(true)
    }
  })
})

describe('EvalExperiments multi-target wizard', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    mockListExperiments.mockResolvedValue({ experiments: [] })
    mockListDatasets.mockResolvedValue([
      { id: 6, namespace: 'default', name: 'soc-triage-dev-smoke', version: 1, caseCount: 600, agent: 'soc-tier2' },
    ])
    mockGetCatalog.mockResolvedValue([{ name: 'soc-tier2', namespace: 'default', template: false }])
    mockListModelProviders.mockResolvedValue([
      { name: 'claude', namespace: 'default', protocol: 'chat', litellmModel: 'anthropic/claude', ready: true },
      { name: 'd1-omni', namespace: 'default', protocol: 'decisions', litellmModel: '', model: 'd1-Omni-2B', ready: true },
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
    mockCreateExperiment.mockResolvedValue({ id: 99, status: 'queued', arms: [] })
  })

  it('creates a 1-arm decision model benchmark', async () => {
    render(<MemoryRouter><EvalExperiments /></MemoryRouter>)
    await userEvent.click(await screen.findByRole('button', { name: 'New experiment' }))

    await userEvent.selectOptions(await screen.findByLabelText('Dataset'), '6')
    await userEvent.click(screen.getByRole('button', { name: 'Next' }))

    // Remove version 2 to run a 1-arm benchmark.
    await userEvent.click(screen.getByRole('button', { name: 'Remove version 2' }))
    await userEvent.selectOptions(screen.getByLabelText('Version 1 runs'), 'decisionModel')
    await userEvent.selectOptions(screen.getByLabelText('Version 1 decision model'), 'd1-omni')
    await userEvent.type(screen.getByLabelText('Version 1 instructions'), 'Is this alert malicious?')

    await userEvent.click(screen.getByRole('button', { name: 'Next' }))
    await userEvent.click(screen.getByRole('button', { name: 'Start experiment' }))

    await waitFor(() =>
      expect(mockCreateExperiment).toHaveBeenCalledWith(
        expect.objectContaining({
          datasetId: 6,
          arms: [
            expect.objectContaining({
              kind: 'decisionModel',
              modelProvider: 'd1-omni',
              question: { type: 'noul', instructions: 'Is this alert malicious?' },
              route: [{ max: '0.50', output: 'benign' }, { output: 'malicious' }],
            }),
          ],
        }),
      ),
    )
  })

  it('creates a 2-arm agent vs workflow comparison', async () => {
    render(<MemoryRouter><EvalExperiments /></MemoryRouter>)
    await userEvent.click(await screen.findByRole('button', { name: 'New experiment' }))

    await userEvent.selectOptions(await screen.findByLabelText('Dataset'), '6')
    await userEvent.click(screen.getByRole('button', { name: 'Next' }))

    // Version 1 is already live soc-tier2 (auto-selected from dataset.agent).
    // Switch Version 2 to workflow template soc-triage.
    await userEvent.selectOptions(screen.getByLabelText('Version 2 runs'), 'workflow')
    await userEvent.selectOptions(screen.getByLabelText('Version 2 workflow template'), 'soc-triage')

    await userEvent.click(screen.getByRole('button', { name: 'Next' }))
    await userEvent.click(screen.getByRole('button', { name: 'Start experiment' }))

    await waitFor(() =>
      expect(mockCreateExperiment).toHaveBeenCalledWith(
        expect.objectContaining({
          datasetId: 6,
          arms: [
            expect.objectContaining({ agent: 'soc-tier2' }),
            expect.objectContaining({ kind: 'workflow', workflowTemplate: 'soc-triage', inputParam: 'alert_json' }),
          ],
        }),
      ),
    )
  })
})

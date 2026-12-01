import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes, useLocation } from 'react-router'

const mockRun = vi.fn()
vi.mock('../api/sse', () => ({ runWorkflowTemplate: (...a: unknown[]) => mockRun(...a) }))

import { DecisionCard } from './DecisionCard'
import { WorkflowRunForm } from './WorkflowRunForm'

function Where() {
  return <div data-testid="where">{useLocation().pathname}</div>
}

describe('DecisionCard', () => {
  it('shows a noul answer as a P(yes) meter with the routed label, tokens and cost', () => {
    render(
      <DecisionCard
        route="escalate"
        providerRef="nemotron"
        decision={{ model: 'd1-Omni-2B', questionType: 'noul', score: '0.82', inputTokens: 271, outputTokens: 1, costUSD: '0.0001' }}
      />,
    )
    expect(screen.getByText('Decision')).toBeInTheDocument()
    expect(screen.getByText('d1-Omni-2B')).toBeInTheDocument()
    expect(screen.getByTestId('decision-route')).toHaveTextContent('escalate')
    expect(screen.getByRole('meter', { name: 'P(yes)' })).toHaveAttribute('aria-valuenow', '0.82')
    expect(screen.getByText('82%')).toBeInTheDocument()
    expect(screen.getByText('272 tokens')).toBeInTheDocument()
    expect(screen.getByText('$0.0001')).toBeInTheDocument()
    expect(screen.getByText('no AgentRun')).toBeInTheDocument()
  })

  it('shows choice probabilities highest first', () => {
    render(
      <DecisionCard
        decision={{ questionType: 'choice', choice: 'malicious', confidence: '0.7', probabilities: { benign: '0.3', malicious: '0.7' } }}
      />,
    )
    const meters = screen.getAllByRole('meter')
    expect(meters.map((m) => m.getAttribute('aria-label'))).toEqual(['malicious', 'benign'])
    expect(screen.getByText('malicious', { selector: 'strong' })).toBeInTheDocument()
  })
})

describe('WorkflowRunForm', () => {
  beforeEach(() => vi.clearAllMocks())

  function renderForm() {
    return render(
      <MemoryRouter initialEntries={['/workflows/ns/soc-triage']}>
        <Routes>
          <Route
            path="*"
            element={
              <>
                <WorkflowRunForm
                  namespace="ns"
                  name="soc-triage"
                  parameters={[
                    { name: 'alert_json', type: 'string', required: true, maxLength: 65536, description: 'The alert' },
                    { name: 'priority', type: 'string', enum: ['low', 'high'], default: 'low' },
                    { name: 'retries', type: 'integer' },
                  ]}
                />
                <Where />
              </>
            }
          />
        </Routes>
      </MemoryRouter>,
    )
  }

  it('renders typed inputs and blocks submit until required values are set', async () => {
    renderForm()
    expect(screen.getByLabelText(/alert_json/).tagName).toBe('TEXTAREA')
    expect(screen.getByLabelText(/priority/).tagName).toBe('SELECT')
    expect(screen.getByLabelText(/retries/)).toHaveAttribute('type', 'number')
    expect(screen.getByRole('button', { name: 'Run workflow' })).toBeDisabled()
  })

  it('starts a run with only the filled values and opens it', async () => {
    mockRun.mockResolvedValue({ name: 'soc-triage-ab12', namespace: 'ns', template: 'soc-triage' })
    renderForm()
    await userEvent.type(screen.getByLabelText(/alert_json/), 'x')
    await userEvent.click(screen.getByRole('button', { name: 'Run workflow' }))
    await waitFor(() => expect(mockRun).toHaveBeenCalledWith('ns', 'soc-triage', { alert_json: 'x', priority: 'low' }))
    await waitFor(() => expect(screen.getByTestId('where')).toHaveTextContent('/workflows/ns/soc-triage-ab12'))
  })

  it('shows the server error', async () => {
    mockRun.mockRejectedValue(new Error('missing required parameter "alert_json"'))
    renderForm()
    await userEvent.type(screen.getByLabelText(/alert_json/), 'x')
    await userEvent.click(screen.getByRole('button', { name: 'Run workflow' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('missing required parameter')
  })
})

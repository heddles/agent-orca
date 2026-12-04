import { describe, it, expect, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router'

vi.mock('../api/sse', () => ({
  listRuns: vi.fn(() => Promise.resolve([])),
  listDeployments: vi.fn(() => Promise.resolve([])),
  getCosts: vi.fn(() => Promise.resolve({ totalUSD: '0' })),
  listWorkflows: vi.fn(() => Promise.resolve([])),
}))

import { ResourceList } from './ResourceList'

describe('Workflows list', () => {
  it('points to the experiments list, narrowed to workflows, for dataset runs', async () => {
    render(<MemoryRouter><ResourceList tab="workflows" namespace="team-a" selection={null} onSelect={vi.fn()} /></MemoryRouter>)
    expect(await screen.findByRole('link', { name: /Dataset runs and experiments/ })).toHaveAttribute('href', '/evaluate/experiments?kind=workflow')
  })
})

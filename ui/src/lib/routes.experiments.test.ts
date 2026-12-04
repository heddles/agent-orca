import { describe, it, expect } from 'vitest'
import { experimentsListPath } from './routes'

describe('experimentsListPath', () => {
  it('builds the narrowed experiments list', () => {
    expect(experimentsListPath()).toBe('/evaluate/experiments')
    expect(experimentsListPath({ kind: 'workflow', template: 'soc-triage' })).toBe('/evaluate/experiments?kind=workflow&template=soc-triage')
    expect(experimentsListPath({ datasetId: 6 })).toBe('/evaluate/experiments?dataset=6')
  })
})

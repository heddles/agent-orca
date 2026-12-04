import { describe, it, expect } from 'vitest'
import { pathForSelection, selectionFromPath, workflowExperimentPath } from './routes'

describe('workflow experiment paths', () => {
  it('round-trips an experiment selection', () => {
    expect(workflowExperimentPath(9)).toBe('/workflows/experiments/9')
    expect(selectionFromPath('/workflows/experiments/9')).toEqual({ kind: 'experiment', namespace: '', name: '9' })
    expect(pathForSelection({ kind: 'experiment', namespace: 'team-a', name: '9' })).toBe('/workflows/experiments/9')
  })
  it('still reads other workflow paths as workflows', () => {
    expect(selectionFromPath('/workflows/team-a/flow')).toEqual({ kind: 'workflow', namespace: 'team-a', name: 'flow' })
    expect(selectionFromPath('/workflows/experiments/not-a-number')).toEqual({ kind: 'workflow', namespace: 'experiments', name: 'not-a-number' })
  })
})

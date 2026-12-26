import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes } from 'react-router'
import type { BoardDecryptedArtifact, BoardDetail, BoardMessage, BoardSummary } from '../api/boards'
import type { Approval } from '../api/sse'
import type { CatalogEntry, MyRuns } from '../api/catalog'

const mockListBoards = vi.fn()
const mockGetBoard = vi.fn()
const mockGetBoardArtifact = vi.fn()
const mockPostBoardMessage = vi.fn()
const mockPauseBoard = vi.fn()
const mockResumeBoard = vi.fn()
const mockCloseBoard = vi.fn()

vi.mock('../api/boards', () => ({
  listBoards: (...args: unknown[]) => mockListBoards(...args),
  getBoard: (...args: unknown[]) => mockGetBoard(...args),
  getBoardArtifact: (...args: unknown[]) => mockGetBoardArtifact(...args),
  postBoardMessage: (...args: unknown[]) => mockPostBoardMessage(...args),
  pauseBoard: (...args: unknown[]) => mockPauseBoard(...args),
  resumeBoard: (...args: unknown[]) => mockResumeBoard(...args),
  closeBoard: (...args: unknown[]) => mockCloseBoard(...args),
  subscribeBoardStream: () => () => {},
}))

const mockGetMe = vi.fn()
vi.mock('../api/fleet', () => ({
  getMe: () => mockGetMe(),
  getFleet: vi.fn(() => Promise.resolve({ agents: [] })),
}))

const mockListApprovals = vi.fn()
const mockDecideApproval = vi.fn()
const mockAnswerClarification = vi.fn()
const mockListRuns = vi.fn()
const mockGetDeployment = vi.fn()
const mockGetCosts = vi.fn()
const mockGetChatHistory = vi.fn()
const mockExecuteDeployment = vi.fn()

vi.mock('../api/sse', async () => {
  const actual = await vi.importActual<typeof import('../api/sse')>('../api/sse')
  return {
    ...actual,
    listApprovals: (...args: unknown[]) => mockListApprovals(...args),
    decideApproval: (...args: unknown[]) => mockDecideApproval(...args),
    answerClarification: (...args: unknown[]) => mockAnswerClarification(...args),
    listRuns: (...args: unknown[]) => mockListRuns(...args),
    getDeployment: (...args: unknown[]) => mockGetDeployment(...args),
    getCosts: (...args: unknown[]) => mockGetCosts(...args),
    getChatHistory: (...args: unknown[]) => mockGetChatHistory(...args),
    executeDeployment: (...args: unknown[]) => mockExecuteDeployment(...args),
    getRunFeedback: vi.fn(() => Promise.resolve([])),
    subscribeToRunStream: vi.fn(() => () => {}),
  }
})

const mockGetCatalog = vi.fn()
const mockGetAgentManifest = vi.fn()
const mockGetMyRuns = vi.fn()
const mockStartAgentRun = vi.fn()

vi.mock('../api/catalog', async () => {
  const actual = await vi.importActual<typeof import('../api/catalog')>('../api/catalog')
  return {
    ...actual,
    getCatalog: (...args: unknown[]) => mockGetCatalog(...args),
    getAgentManifest: (...args: unknown[]) => mockGetAgentManifest(...args),
    getMyRuns: (...args: unknown[]) => mockGetMyRuns(...args),
    startAgentRun: (...args: unknown[]) => mockStartAgentRun(...args),
  }
})

vi.mock('../api/schedules', () => ({
  listSchedules: vi.fn(() => Promise.resolve([])),
}))

vi.mock('../api/routing', () => ({
  getRouting: vi.fn(() => Promise.resolve({ auto: false, hasDefault: false })),
}))

vi.mock('./RequiredConnections', () => ({
  RequiredConnections: () => null,
  useRequiredConnections: () => [],
  useInvokerIdentities: () => [],
  useOwnerNeedsReconnect: () => [],
}))

import { NamespaceProvider } from '../lib/namespace'
import { BoardsView } from './BoardsView'
import { ApprovalsView } from './ApprovalsView'
import { HomeBoard } from './HomeBoard'
import { AskWidget } from './HomeWidgets'
import { NeedsYou } from './MyWork'
import { AgentCatalog } from './AgentCatalog'
import { AgentPage } from './AgentPage'
import { DeploymentView } from './DeploymentView'

function mockViewportWidth(width: number) {
  Object.defineProperty(window, 'matchMedia', {
    value: (query: string) => {
      const m = /\(max-width:\s*(\d+)px\)/.exec(query)
      const matches = m ? width <= Number(m[1]) : false
      return {
        matches,
        media: query,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
      }
    },
    configurable: true,
    writable: true,
  })
}

const sampleBoard: BoardSummary = {
  id: 'brd-1',
  tenantId: 'tnt_alpha',
  namespace: 'team-a',
  topic: 'Investigate checkout latency spike',
  kind: 'task',
  rootRunId: 'run-root-1',
  createdByType: 'agent',
  createdById: 'team-a/alice',
  status: 'open',
  maxWakes: 20,
  wakeCount: 2,
  budgetMaxUsd: 5.0,
  spentUsd: 0.35,
  idleSandboxTtlSec: 900,
  nextSeq: 2,
  memberCount: 2,
  createdAt: '2026-12-07T06:00:00Z',
  updatedAt: '2026-12-07T06:10:00Z',
}

const sampleBoardDetail: BoardDetail = {
  board: sampleBoard,
  members: [
    { agent: 'team-a/alice', namespace: 'team-a', agentName: 'alice', role: 'read_write', addedBy: 'team-a/alice', lastReadSeq: 1, joinedAt: '2026-12-07T06:00:00Z' },
    { agent: 'team-a/bob', namespace: 'team-a', agentName: 'bob', role: 'read_write', addedBy: 'team-a/alice', lastReadSeq: 1, joinedAt: '2026-12-07T06:00:00Z' },
  ],
  messages: [
    {
      seq: 1,
      msgId: 'msg-1',
      senderType: 'agent',
      senderId: 'team-a/alice',
      senderRunId: 'run-alice-1',
      recipients: ['team-a/alice', 'team-a/bob'],
      isNarrowed: false,
      body: 'Pool saturation detected.\n\n| Service | P99 |\n|---|---|\n| checkout | 920ms |',
      artifacts: [
        { name: 'report.md', version: 1, content_type: 'text/markdown', sha384: 'sha-1', size_bytes: 180 },
      ],
      verified: true,
      signatureAlg: 'ml-dsa-87',
      provenanceLabel: 'Agent team-a/alice (run run-alice-1)',
      createdAt: '2026-12-07T06:01:00Z',
    },
  ],
  artifacts: [
    { name: 'report.md', version: 1, contentType: 'text/markdown', sizeBytes: 180, plaintextSha384: 'sha-1', isNarrowed: false, createdAt: '2026-12-07T06:01:00Z' },
  ],
  wakes: [],
}

const sampleArtifact: BoardDecryptedArtifact = {
  boardId: 'brd-1',
  name: 'report.md',
  version: 1,
  contentType: 'text/markdown',
  sizeBytes: 180,
  plaintextSha384: 'sha-1',
  isNarrowed: false,
  senderType: 'agent',
  senderId: 'team-a/alice',
  content: '# Findings\n\nPool max was 10.',
  encoding: 'utf-8',
  verified: true,
  signatureAlg: 'ml-dsa-87',
  provenanceLabel: 'Agent team-a/alice',
  createdAt: '2026-12-07T06:01:00Z',
}

const sampleCatalog: CatalogEntry[] = [
  {
    name: 'triage',
    namespace: 'team-a',
    description: 'Sorts incoming tickets',
    exampleInputs: ['Triage ticket 42'],
    maintainer: 'Support',
    published: true,
    conversational: true,
    deployment: 'triage',
    template: false,
    tools: [],
    modelSelector: 'auto',
    runCount: 4,
    typicalCostUSD: 0.12,
  },
  {
    name: 'analyst',
    namespace: 'team-a',
    description: 'Reads financial filings',
    exampleInputs: [],
    maintainer: 'Finance',
    published: false,
    conversational: false,
    template: false,
    tools: [],
    modelSelector: 'auto',
    runCount: 0,
    typicalCostUSD: null,
  },
]

describe('PR 2 Core Phone Workflows (390px phone viewport)', () => {
  const originalMatchMedia = window.matchMedia

  beforeEach(() => {
    vi.clearAllMocks()
    localStorage.clear()
    mockViewportWidth(390)
    mockGetMe.mockResolvedValue({
      userId: 'ada',
      groups: [],
      tenant: { id: 'tnt_alpha', name: 'alpha' },
      workspaces: ['team-a'],
      roles: ['viewer', 'runner'],
    })
    mockListBoards.mockResolvedValue([sampleBoard])
    mockGetBoard.mockResolvedValue(sampleBoardDetail)
    mockGetBoardArtifact.mockResolvedValue(sampleArtifact)
    mockPostBoardMessage.mockResolvedValue({
      seq: 2,
      msgId: 'msg-2',
      senderType: 'human',
      senderId: 'ada',
      recipients: ['team-a/bob'],
      isNarrowed: true,
      body: 'Scale pool to 50',
      verified: true,
      signatureAlg: 'ml-dsa-87',
      provenanceLabel: 'Human ada',
      createdAt: '2026-12-07T06:05:00Z',
    } satisfies BoardMessage)
    mockPauseBoard.mockResolvedValue({ boardId: 'brd-1', status: 'paused' })
    mockResumeBoard.mockResolvedValue({ boardId: 'brd-1', status: 'open', woken: 1 })
    mockCloseBoard.mockResolvedValue({ boardId: 'brd-1', status: 'closed' })
    mockListApprovals.mockResolvedValue([])
    mockDecideApproval.mockResolvedValue({})
    mockAnswerClarification.mockResolvedValue({ runName: 'run-2' })
    mockListRuns.mockResolvedValue([])
    mockGetCatalog.mockResolvedValue(sampleCatalog)
    mockGetAgentManifest.mockResolvedValue({ name: 'triage', description: 'Sorts tickets', example_inputs: ['Triage ticket 42'] })
    mockGetMyRuns.mockResolvedValue({ scope: 'user', userId: 'ada', runs: [] } satisfies MyRuns)
    mockGetDeployment.mockResolvedValue({
      name: 'triage',
      namespace: 'team-a',
      phase: 'Failed',
      readyReplicas: 0,
      agentRef: 'triage',
      message: 'Failed to pull container image due to very long upstream registry error',
    })
    mockGetCosts.mockResolvedValue({ totalUSD: '0.1200' })
    mockGetChatHistory.mockResolvedValue({ messages: [] })
  })

  afterEach(() => {
    Object.defineProperty(window, 'matchMedia', {
      value: originalMatchMedia,
      configurable: true,
      writable: true,
    })
  })

  it('BoardsView drills down from full-width list to thread, opens artifacts dialog, uses overflow menu and collapsible To composer', async () => {
    render(
      <MemoryRouter initialEntries={['/boards']}>
        <NamespaceProvider>
          <Routes>
            <Route path="/boards" element={<BoardsView />} />
            <Route path="/boards/:ns/:id" element={<BoardsView />} />
          </Routes>
        </NamespaceProvider>
      </MemoryRouter>,
    )

    // On /boards phone shows list only (detail pane hidden)
    const listAside = await screen.findByRole('complementary', { name: 'Boards' })
    expect(listAside).toBeInTheDocument()
    expect(screen.queryByRole('region', { name: 'Board detail' })).not.toBeInTheDocument()

    // Tap board to drill down
    await userEvent.click(await screen.findByText('Investigate checkout latency spike'))

    // Detail pane visible; list pane hidden
    expect(await screen.findByText('Pool saturation detected.')).toBeInTheDocument()
    expect(screen.queryByRole('complementary', { name: 'Boards' })).not.toBeInTheDocument()

    // Sticky back link is present
    const backLink = screen.getByRole('link', { name: 'Back to Boards' })
    expect(backLink).toHaveAttribute('href', '/boards')

    // Overflow menu exposes Pause wakes and Close board
    const menuBtn = screen.getByRole('button', { name: 'Board actions' })
    await userEvent.click(menuBtn)
    const menu = screen.getByRole('menu', { name: 'Board actions' })
    await userEvent.click(within(menu).getByRole('menuitem', { name: 'Pause wakes' }))
    expect(mockPauseBoard).toHaveBeenCalledWith('team-a', 'brd-1')

    // Artifacts opens as a full-screen dialog on phone
    await userEvent.click(screen.getByRole('button', { name: /Artifacts \(1\)/ }))
    const sheet = await screen.findByRole('dialog', { name: 'Board artifacts' })
    expect(await within(sheet).findByText('Pool max was 10.')).toBeInTheDocument()
    await userEvent.click(within(sheet).getByRole('button', { name: 'Close artifacts panel' }))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Board artifacts' })).not.toBeInTheDocument())

    // Steering composer starts with collapsed To: toggle, expands chips, and sends
    const toToggle = screen.getByRole('button', { name: /To: All members/i })
    expect(toToggle).toHaveAttribute('aria-expanded', 'false')
    await userEvent.click(toToggle)
    expect(toToggle).toHaveAttribute('aria-expanded', 'true')
    await userEvent.click(screen.getByRole('button', { name: 'team-a/bob' }))
    await userEvent.type(screen.getByLabelText('Steering message'), 'Scale pool to 50')
    await userEvent.click(screen.getByRole('button', { name: 'Send' }))
    await waitFor(() => {
      expect(mockPostBoardMessage).toHaveBeenCalledWith('team-a', 'brd-1', {
        body: 'Scale pool to 50',
        to: ['team-a/bob'],
        wake: true,
      })
    })

    // Back link returns to board list
    await userEvent.click(backLink)
    expect(await screen.findByRole('complementary', { name: 'Boards' })).toBeInTheDocument()
  })

  it('ApprovalsView renders stacked mobile cards with DefinitionList and 44px Reject/Approve row', async () => {
    const approval: Approval = {
      id: 'ap-1',
      namespace: 'team-a',
      runName: 'coder-run',
      kind: 'egress',
      summary: '/usr/bin/curl wants to reach registry.example.com:443',
      details: {
        hosts: ['registry.example.com:443'],
        binaries: ['/usr/bin/curl'],
        rationale: 'Download release artifact',
      },
      approverGroups: ['platform'],
      status: 'pending',
      requestedAt: new Date().toISOString(),
      expiresAt: new Date(Date.now() + 15 * 60000).toISOString(),
    }
    mockListApprovals.mockResolvedValueOnce([approval]).mockResolvedValue([])

    render(<ApprovalsView onNavigateToRun={vi.fn()} />)
    expect(await screen.findByText('/usr/bin/curl wants to reach registry.example.com:443')).toBeInTheDocument()
    expect(screen.getByText('registry.example.com:443')).toBeInTheDocument()

    const rejectBtn = screen.getByRole('button', { name: 'Reject' })
    const approveBtn = screen.getByRole('button', { name: 'Approve' })
    expect(rejectBtn).toHaveStyle({ minHeight: '44px' })
    expect(approveBtn).toHaveStyle({ minHeight: '44px' })

    await userEvent.type(screen.getByLabelText('Reason for the decision'), 'verified')
    await userEvent.click(approveBtn)
    await waitFor(() => expect(mockDecideApproval).toHaveBeenCalledWith('ap-1', 'approve', 'verified'))
  })

  it('HomeBoard hides Half/Full width toggle on phone and sizes customize controls to 44px', async () => {
    render(<MemoryRouter><HomeBoard /></MemoryRouter>)
    await screen.findByRole('heading', { name: 'Waiting for you' })

    await userEvent.click(screen.getByRole('button', { name: 'Customize' }))
    expect(screen.queryByRole('button', { name: /half width|full width/i })).not.toBeInTheDocument()

    const moveBtn = screen.getByRole('button', { name: 'Move Problems earlier' })
    expect(moveBtn).toHaveStyle({ minHeight: '44px', minWidth: '44px' })
    const removeBtn = screen.getByRole('button', { name: 'Remove Problems' })
    expect(removeBtn).toHaveStyle({ minHeight: '44px' })
  })

  it('MyWork QuestionCard and HomeWidgets AskWidget use 16px controls and 44px submit on phone', async () => {
    mockGetMyRuns.mockResolvedValue({
      scope: 'user',
      userId: 'ada',
      runs: [{
        name: 'run-q',
        namespace: 'team-a',
        agentRef: 'triage',
        phase: 'WaitingForInput',
        clarifyQuestion: 'Which region?',
        spendUSD: '0.01',
        input: 'Check latency',
        createdAt: new Date().toISOString(),
      }],
    } satisfies MyRuns)

    render(
      <MemoryRouter>
        <NamespaceProvider>
          <NeedsYou />
          <AskWidget />
        </NamespaceProvider>
      </MemoryRouter>,
    )

    const answerBox = await screen.findByLabelText('Your answer to triage')
    expect(answerBox).toHaveStyle({ fontSize: '16px' })
    const sendBtn = screen.getByRole('button', { name: 'Send answer' })
    expect(sendBtn).toHaveStyle({ minHeight: '44px', width: '100%' })

    const agentSelect = await screen.findByRole('combobox', { name: 'Agent' })
    expect(agentSelect).toHaveStyle({ width: '100%', fontSize: '16px', minHeight: '44px' })
  })

  it('AgentCatalog collapses Status/Maintainer filters behind Filters toggle on phone', async () => {
    render(
      <MemoryRouter>
        <NamespaceProvider>
          <AgentCatalog />
        </NamespaceProvider>
      </MemoryRouter>,
    )

    await screen.findByRole('list', { name: 'Agents' })
    expect(screen.queryByLabelText('Status')).not.toBeInTheDocument()

    const toggle = screen.getByRole('button', { name: 'Filters' })
    expect(toggle).toHaveAttribute('aria-expanded', 'false')
    await userEvent.click(toggle)
    expect(toggle).toHaveAttribute('aria-expanded', 'true')

    await userEvent.selectOptions(screen.getByLabelText('Status'), 'published')
    expect(screen.getByRole('button', { name: 'Filters (1)' })).toBeInTheDocument()
    expect(screen.getAllByRole('link', { name: /,/ })).toHaveLength(1)
  })

  it('AgentPage and DeploymentView render scrollable tabs, 16px composer, and 44px controls on phone', async () => {
    const { unmount } = render(
      <MemoryRouter>
        <AgentPage
          namespace="team-a"
          name="triage"
          tab="run"
          onTabChange={vi.fn()}
          onNavigateToRun={vi.fn()}
        />
      </MemoryRouter>,
    )

    const runBtn = await screen.findByRole('button', { name: 'Run agent' })
    expect(runBtn).toHaveStyle({ width: '100%', minHeight: '44px' })
    const exampleBtn = screen.getByRole('button', { name: 'Triage ticket 42' })
    expect(exampleBtn).toHaveStyle({ minHeight: '44px' })
    unmount()

    render(
      <DeploymentView
        namespace="team-a"
        name="triage"
        examplePrompts={['Triage ticket 42']}
      />,
    )

    const tablist = screen.getByRole('tablist')
    expect(tablist.className).toContain('ao-scroll-x')
    const chatTab = screen.getByRole('tab', { name: 'Chat' })
    expect(chatTab).toHaveStyle({ minHeight: '44px' })

    const errChip = await screen.findByText(/Failed to pull container image/)
    expect(errChip).toHaveStyle({ maxWidth: '100%' })

    const input = screen.getByPlaceholderText('Send a message…')
    expect(input).toHaveStyle({ fontSize: '16px', minHeight: '44px' })
    const sendBtn = screen.getByRole('button', { name: 'Send message' })
    expect(sendBtn).toHaveStyle({ width: '44px', height: '44px' })
  })
})

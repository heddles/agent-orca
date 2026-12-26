import { describe, expect, it, vi, beforeEach } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router'
import type { ChatApp, PlatformPlace } from '../api/chatApps'
import type { NotificationTargetsView } from '../api/notifications'

const mockRoles = vi.fn()
vi.mock('../lib/access', async () => {
  const actual = await vi.importActual<typeof import('../lib/access')>('../lib/access')
  return { ...actual, useRoles: () => mockRoles() }
})

const mockListChatApps = vi.fn<() => Promise<ChatApp[]>>()
const mockListPlaces = vi.fn<(id: string) => Promise<PlatformPlace[]>>()
vi.mock('../api/chatApps', async () => {
  const actual = await vi.importActual<typeof import('../api/chatApps')>('../api/chatApps')
  return {
    ...actual,
    listChatApps: () => mockListChatApps(),
    listPlatformPlaces: (id: string) => mockListPlaces(id),
  }
})

const mockGetTargets = vi.fn<() => Promise<NotificationTargetsView>>()
const mockSaveTarget = vi.fn()
const mockResetTarget = vi.fn()
const mockTestTarget = vi.fn()
vi.mock('../api/notifications', async () => {
  const actual = await vi.importActual<typeof import('../api/notifications')>('../api/notifications')
  return {
    ...actual,
    getNotificationTargets: () => mockGetTargets(),
    saveNotificationTarget: (...a: unknown[]) => mockSaveTarget(...a),
    resetNotificationTarget: (...a: unknown[]) => mockResetTarget(...a),
    testNotificationTarget: (...a: unknown[]) => mockTestTarget(...a),
  }
})

import { NotificationsSettings } from './NotificationsSettings'
import { ChatTargetPicker, chatTargetProblem } from './ChatTargetPicker'

const SLACK_APP: ChatApp = {
  id: 'inb_slack',
  namespace: '',
  agent: '',
  name: 'orca-bot',
  kind: 'slack',
  enabled: true,
  config: {},
  secretRef: '',
  createdBy: 'admin',
  createdAt: '2026-12-25T00:00:00Z',
  receivedCount: 1,
  repliedCount: 1,
  rejectedCount: 0,
  path: '/inbound/slack/inb_slack',
  credentials: 'stored',
  canListPlaces: true,
  canPost: true,
  canDirect: true,
  people: [{ id: 'U0OWNER', name: 'Owner' }],
  routes: [],
}

const POST_ONLY_APP: ChatApp = {
  ...SLACK_APP,
  id: 'inb_post',
  name: 'alerts-bot',
  kind: 'mattermost',
  canListPlaces: false,
  canPost: true,
  canDirect: false,
  people: [],
}

const NON_POST_APP: ChatApp = {
  ...SLACK_APP,
  id: 'inb_teams',
  name: 'teams-ro',
  kind: 'teams',
  canListPlaces: false,
  canPost: false,
  canDirect: false,
  people: [],
}

const BASE_VIEW: NotificationTargetsView = {
  approvals: {
    event: 'approvals',
    activeSource: 'git',
    effective: { mode: 'chat', chat: { kind: 'slack', app: 'orca-bot', channelID: 'C0GITOPS' } },
    git: { mode: 'chat', chat: { kind: 'slack', app: 'orca-bot', channelID: 'C0GITOPS' } },
  },
  workflows: {
    event: 'workflows',
    activeSource: 'legacy_webhook',
  },
  channels: [{ name: 'ops-webhook', type: 'webhook' }],
  legacyWebhookConfigured: true,
  legacyWebhookActive: true,
  databaseAvailable: true,
}

function renderSettings() {
  return render(
    <MemoryRouter>
      <NotificationsSettings />
    </MemoryRouter>,
  )
}

beforeEach(() => {
  vi.clearAllMocks()
  mockRoles.mockReturnValue(['viewer', 'runner', 'builder', 'admin'])
  mockListChatApps.mockResolvedValue([SLACK_APP, NON_POST_APP])
  mockListPlaces.mockResolvedValue([
    { id: 'C0GITOPS', name: '#ops', member: true },
    { id: 'C0NOINVITE', name: '#private', member: false },
  ])
  mockGetTargets.mockResolvedValue(BASE_VIEW)
})

describe('ChatTargetPicker', () => {
  it('filters apps by canPost and disables Direct message when !app.canDirect', async () => {
    const onChange = vi.fn()
    render(
      <MemoryRouter>
        <ChatTargetPicker
          choice={{
            kind: 'mattermost',
            app: 'alerts-bot',
            targetType: 'channel',
            channelID: '',
            channelName: '',
            userID: '',
            userName: '',
          }}
          editable
          allowDirect
          apps={[SLACK_APP, POST_ONLY_APP, NON_POST_APP]}
          onChange={onChange}
        />
      </MemoryRouter>,
    )
    const appSelect = screen.getByLabelText('Chat app')
    expect(within(appSelect).getByRole('option', { name: /orca-bot/ })).toBeInTheDocument()
    expect(within(appSelect).getByRole('option', { name: /alerts-bot/ })).toBeInTheDocument()
    expect(within(appSelect).queryByRole('option', { name: /teams-ro/ })).not.toBeInTheDocument()

    const dmRadio = screen.getByRole('radio', { name: /Direct message/ })
    expect(dmRadio).toBeDisabled()
    expect(screen.getByText(/Direct messages are unavailable/i)).toBeInTheDocument()
  })

  it('validates Slack channel (C/G/D) and member (U/W) IDs', () => {
    expect(chatTargetProblem({ kind: 'slack', app: 'orca-bot', targetType: 'channel', channelID: 'D0123ABCD', channelName: '', userID: '', userName: '' })).toBe('')
    expect(chatTargetProblem({ kind: 'slack', app: 'orca-bot', targetType: 'direct', channelID: '', channelName: '', userID: 'U0123ABCD', userName: '' })).toBe('')
    expect(chatTargetProblem({ kind: 'slack', app: 'orca-bot', targetType: 'direct', channelID: '', channelName: '', userID: 'C0123ABCD', userName: '' })).toMatch(/U0123ABCD/)
  })
})

describe('NotificationsSettings', () => {
  it('renders Approvals and Workflow completions sections with active sources and legacy fallback banner', async () => {
    renderSettings()
    const approvals = await screen.findByRole('form', { name: 'Approvals notifications' })
    const workflows = screen.getByRole('form', { name: 'Workflow completions notifications' })

    expect(within(approvals).getByText('TenantConfig (Git)')).toBeInTheDocument()
    expect(within(approvals).getByText(/approverGroups/i)).toBeInTheDocument()
    expect(within(workflows).getByText('Legacy webhook fallback')).toBeInTheDocument()
    expect(screen.getByText(/Legacy webhook fallback is active/i)).toBeInTheDocument()
  })

  it('saves a DM override, sends a test notice, and resets to Git', async () => {
    const overridden: NotificationTargetsView = {
      ...BASE_VIEW,
      approvals: {
        ...BASE_VIEW.approvals,
        activeSource: 'override',
        effective: { mode: 'chat', chat: { kind: 'slack', app: 'orca-bot', userID: 'U0OWNER', userName: 'Owner' } },
        override: {
          mode: 'chat',
          chat: { kind: 'slack', app: 'orca-bot', userID: 'U0OWNER', userName: 'Owner' },
          setBy: 'admin@example.com',
          setAt: '2026-12-25T21:00:00Z',
        },
      },
    }
    mockSaveTarget.mockResolvedValue(overridden)
    mockTestTarget.mockResolvedValueOnce({ ok: false, error: 'missing_scope (add the im:write scope to the app and reinstall it)' })
    mockResetTarget.mockResolvedValue(BASE_VIEW)

    renderSettings()
    const approvals = await screen.findByRole('form', { name: 'Approvals notifications' })

    // Switch to Direct message (person) and select paired Owner (U0OWNER).
    await userEvent.click(within(approvals).getByRole('radio', { name: /Direct message/ }))
    await userEvent.selectOptions(within(approvals).getByLabelText('Person'), 'U0OWNER')

    // Send test notice -> shows alert with im:write guidance.
    await userEvent.click(within(approvals).getByRole('button', { name: 'Send test notice' }))
    expect(await within(approvals).findByRole('alert')).toHaveTextContent(/im:write/)

    // Save override.
    await userEvent.click(within(approvals).getByRole('button', { name: 'Save' }))
    await waitFor(() =>
      expect(mockSaveTarget).toHaveBeenCalledWith('approvals', {
        mode: 'chat',
        chat: { kind: 'slack', app: 'orca-bot', userID: 'U0OWNER', userName: 'Owner' },
      }),
    )
    expect(await within(approvals).findByText('UI override')).toBeInTheDocument()

    // Reset to Git calls DELETE and removes UI override chip.
    await userEvent.click(within(approvals).getByRole('button', { name: 'Reset to Git' }))
    await waitFor(() => expect(mockResetTarget).toHaveBeenCalledWith('approvals'))
    expect(await within(approvals).findByText('TenantConfig (Git)')).toBeInTheDocument()
  })

  it('warns when the selected channel does not have the app invited', async () => {
    renderSettings()
    const approvals = await screen.findByRole('form', { name: 'Approvals notifications' })
    const chanSelect = await within(approvals).findByRole('combobox', { name: 'Channel' })
    await userEvent.selectOptions(chanSelect, 'C0NOINVITE')
    expect(await within(approvals).findByRole('alert')).toHaveTextContent(/not in #private/i)
  })

  it('blocks non-admin callers in the UI', () => {
    mockRoles.mockReturnValue(['viewer', 'builder'])
    renderSettings()
    expect(screen.getByRole('alert')).toHaveTextContent(/Only an administrator/)
  })

  it('uses 16px inputs and 44px full-width controls on a 390px phone viewport', async () => {
    const origMatchMedia = window.matchMedia
    Object.defineProperty(window, 'matchMedia', {
      value: (query: string) => {
        const m = /\(max-width:\s*(\d+)px\)/.exec(query)
        return {
          matches: m ? 390 <= Number(m[1]) : false,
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
    try {
      renderSettings()
      const approvals = await screen.findByRole('form', { name: 'Approvals notifications' })
      const appSelect = within(approvals).getByLabelText('Chat app') as HTMLSelectElement
      expect(appSelect.style.fontSize).toBe('16px')
      expect(appSelect.style.minHeight).toBe('44px')

      const saveBtn = within(approvals).getByRole('button', { name: 'Save' }) as HTMLButtonElement
      expect(saveBtn.style.minHeight).toBe('44px')
      expect(saveBtn.style.width).toBe('100%')

      // Semantic fieldset/legend controls for Delivery method and Target type.
      expect(within(approvals).getByRole('group', { name: 'Delivery method' })).toBeInTheDocument()
      expect(within(approvals).getByRole('group', { name: 'Target type' })).toBeInTheDocument()
    } finally {
      Object.defineProperty(window, 'matchMedia', { value: origMatchMedia, configurable: true, writable: true })
    }
  })
})

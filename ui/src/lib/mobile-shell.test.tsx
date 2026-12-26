import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, within, fireEvent, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes, useLocation } from 'react-router'

vi.mock('../api/sse', () => ({
  getSystemStatus: vi.fn(() => Promise.resolve({ stateConfigured: true })),
  listApprovals: vi.fn(() => Promise.resolve([{ id: 'a' }, { id: 'b' }])),
}))
const mockGetMe = vi.fn()
vi.mock('../api/fleet', () => ({ getMe: () => mockGetMe() }))

import { AppShell, shouldHideBottomNav } from '../shell/AppShell'
import { DefinitionList, MasterDetail, PageHeader, ScrollTable, SubNav } from './layout'
import { Dialog } from './dialog'
import { NamespaceProvider } from './namespace'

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

function Where() {
  const l = useLocation()
  return <div data-testid="where">{l.pathname}{l.search}</div>
}

function renderMobileShell(url: string) {
  return render(
    <MemoryRouter initialEntries={[url]}>
      <NamespaceProvider>
        <Routes>
          <Route element={<AppShell />}>
            <Route index element={<div>page:home</div>} />
            <Route path="agents" element={<div>page:agents</div>} />
            <Route path="agents/details/:ns/:name" element={<div>page:agent-detail</div>} />
            <Route path="agents/published/:ns/:name" element={<div>page:published</div>} />
            <Route path="runs" element={<div>page:runs</div>} />
            <Route path="boards" element={<div>page:boards</div>} />
            <Route path="boards/:ns/:id" element={<div>page:board-thread</div>} />
            <Route path="approvals" element={<div>page:approvals</div>} />
            <Route path="operate" element={<div>page:operate</div>} />
            <Route path="operate/fleet" element={<div>page:fleet</div>} />
            <Route
              path="settings/providers"
              element={
                <MasterDetail title="Providers" backTo="/settings/providers" list={<div>provider-list</div>}>
                  <div>provider-empty</div>
                </MasterDetail>
              }
            />
            <Route
              path="settings/providers/:ns/:name"
              element={
                <MasterDetail title="Providers" backTo="/settings/providers" list={<div>provider-list</div>}>
                  <div>provider-detail</div>
                </MasterDetail>
              }
            />
          </Route>
        </Routes>
        <Where />
      </NamespaceProvider>
    </MemoryRouter>,
  )
}

describe('shouldHideBottomNav', () => {
  it('hides bottom nav on board threads, agent chat tab, and published agent chat', () => {
    expect(shouldHideBottomNav('/boards/ns/brd-1')).toBe(true)
    expect(shouldHideBottomNav('/agents/published/ns/helper')).toBe(true)
    expect(shouldHideBottomNav('/agents/details/ns/helper', '?tab=chat')).toBe(true)
    expect(shouldHideBottomNav('/boards')).toBe(false)
    expect(shouldHideBottomNav('/agents/details/ns/helper', '')).toBe(false)
    expect(shouldHideBottomNav('/agents/details/ns/helper', '?tab=run')).toBe(false)
    expect(shouldHideBottomNav('/')).toBe(false)
  })
})

describe('mobile AppShell (390px phone)', () => {
  const originalMatchMedia = window.matchMedia

  beforeEach(() => {
    vi.clearAllMocks()
    mockViewportWidth(390)
    mockGetMe.mockResolvedValue({ userId: '', groups: [], tenant: null, workspaces: [], roles: [] })
  })

  afterEach(() => {
    Object.defineProperty(window, 'matchMedia', {
      value: originalMatchMedia,
      configurable: true,
      writable: true,
    })
  })

  it('hides desktop sidebar, shows bottom tab bar with 5 items, and opens/closes drawer', async () => {
    renderMobileShell('/')
    expect(await screen.findByText('page:home')).toBeInTheDocument()

    // Desktop sidebar is not rendered when drawer is closed
    expect(screen.queryByRole('navigation', { name: 'Main' })).not.toBeInTheDocument()

    // Bottom tab bar has all 5 primary destinations + approvals badge
    const bottomNav = screen.getByRole('navigation', { name: 'Primary' })
    for (const label of ['Home', 'Agents', 'Runs', 'Boards']) {
      expect(within(bottomNav).getByRole('link', { name: label })).toBeInTheDocument()
    }
    expect(await within(bottomNav).findByRole('link', { name: 'Approvals, 2 pending' })).toBeInTheDocument()

    // Open navigation drawer via hamburger button
    const menuBtn = screen.getByRole('button', { name: 'Open navigation' })
    await userEvent.click(menuBtn)
    const drawer = screen.getByRole('dialog', { name: 'Navigation' })
    expect(drawer).toBeInTheDocument()
    expect(within(drawer).getByRole('combobox', { name: 'Workspace' })).toBeInTheDocument()
    expect(within(drawer).getByRole('link', { name: 'Operate' })).toBeInTheDocument()
    expect(within(drawer).getByRole('link', { name: 'Settings' })).toBeInTheDocument()

    // Escape closes the drawer
    await userEvent.keyboard('{Escape}')
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Navigation' })).not.toBeInTheDocument())

    // Navigating via drawer closes it automatically
    await userEvent.click(menuBtn)
    await userEvent.click(within(screen.getByRole('dialog', { name: 'Navigation' })).getByRole('link', { name: 'Operate' }))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Navigation' })).not.toBeInTheDocument())
    expect(screen.getByTestId('where').textContent).toBe('/operate')
  })

  it('auto-hides bottom tab bar on composer detail routes', async () => {
    const { unmount } = renderMobileShell('/boards/default/brd-1')
    expect(await screen.findByText('page:board-thread')).toBeInTheDocument()
    expect(screen.queryByRole('navigation', { name: 'Primary' })).not.toBeInTheDocument()
    unmount()

    renderMobileShell('/agents/details/default/helper?tab=chat')
    expect(await screen.findByText('page:agent-detail')).toBeInTheDocument()
    expect(screen.queryByRole('navigation', { name: 'Primary' })).not.toBeInTheDocument()
  })

  it('drills down in MasterDetail between list and detail with sticky Back link', async () => {
    const { unmount } = renderMobileShell('/settings/providers')
    expect(await screen.findByText('provider-list')).toBeInTheDocument()
    expect(screen.queryByText('provider-empty')).not.toBeInTheDocument()
    unmount()

    renderMobileShell('/settings/providers/default/anthropic')
    expect(await screen.findByText('provider-detail')).toBeInTheDocument()
    expect(screen.queryByText('provider-list')).not.toBeInTheDocument()
    const backLink = screen.getByRole('link', { name: /Back to Providers/i })
    expect(backLink).toHaveAttribute('href', '/settings/providers')
    await userEvent.click(backLink)
    expect(await screen.findByText('provider-list')).toBeInTheDocument()
  })
})

describe('mobile layout primitives & dialog (390px phone)', () => {
  const originalMatchMedia = window.matchMedia

  beforeEach(() => {
    mockViewportWidth(390)
  })

  afterEach(() => {
    Object.defineProperty(window, 'matchMedia', {
      value: originalMatchMedia,
      configurable: true,
      writable: true,
    })
  })

  it('renders Dialog as a phone bottom sheet with close button and backdrop dismiss', async () => {
    const onClose = vi.fn()
    render(
      <Dialog title="Edit item" onClose={onClose}>
        <input aria-label="Item name" />
      </Dialog>,
    )
    expect(screen.getByRole('dialog', { name: 'Edit item' })).toBeInTheDocument()
    const closeBtn = screen.getByRole('button', { name: 'Close dialog' })
    expect(closeBtn).toHaveStyle({ width: '44px', height: '44px' })
    await userEvent.click(closeBtn)
    expect(onClose).toHaveBeenCalledTimes(1)
  })

  it('renders PageHeader compactOnMobile, scrollable SubNav, ScrollTable, and stacked DefinitionList', () => {
    render(
      <MemoryRouter initialEntries={['/operate/fleet']}>
        <PageHeader title="Operate" description="Long description hidden on mobile" compactOnMobile />
        <SubNav
          label="Operate"
          items={[
            { to: '/operate/fleet', label: 'Fleet' },
            { to: '/operate/status', label: 'System status' },
          ]}
        />
        <ScrollTable stickyFirstCol ariaLabel="Data table">
          <table><tbody><tr><td>Cell</td></tr></tbody></table>
        </ScrollTable>
        <DefinitionList items={[{ term: 'Agent', detail: 'ops-investigator' }, { term: 'Status', detail: 'Ready' }]} />
      </MemoryRouter>,
    )
    expect(screen.getByRole('heading', { name: 'Operate' })).toBeInTheDocument()
    expect(screen.queryByText('Long description hidden on mobile')).not.toBeInTheDocument()
    expect(screen.getByRole('navigation', { name: 'Operate' }).className).toContain('ao-scroll-x')
    expect(screen.getByRole('region', { name: 'Data table' }).className).toContain('ao-scroll-table-sticky')
    expect(screen.getByText('ops-investigator')).toBeInTheDocument()
    expect(screen.getByText('Ready')).toBeInTheDocument()
  })

  it('closes Dialog when clicking the backdrop', () => {
    const onClose = vi.fn()
    const { container } = render(
      <Dialog title="Confirm" onClose={onClose}>
        <p>Body</p>
      </Dialog>,
    )
    const backdrop = container.firstChild as HTMLElement
    fireEvent.click(backdrop)
    expect(onClose).toHaveBeenCalledTimes(1)
  })
})

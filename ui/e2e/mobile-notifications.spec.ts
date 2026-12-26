import fs from 'node:fs'
import path from 'node:path'
import { test, expect, type Page } from '@playwright/test'

const SHOT_DIR = path.join(process.cwd(), 'test-results', 'mobile-screenshots')

async function saveShot(page: Page, filename: string) {
  fs.mkdirSync(SHOT_DIR, { recursive: true })
  await page.screenshot({ path: path.join(SHOT_DIR, filename), fullPage: true })
}

async function mockNotificationsBackend(page: Page) {
  let state = {
    approvals: {
      event: 'approvals',
      activeSource: 'git',
      effective: { mode: 'chat', chat: { kind: 'slack', app: 'orca-bot', channelID: 'C0GITOPS', channelName: '#ops' } },
      git: { mode: 'chat', chat: { kind: 'slack', app: 'orca-bot', channelID: 'C0GITOPS', channelName: '#ops' } },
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

  await page.route('**/api/me', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        userId: 'owner@homelab.invalid',
        groups: ['admins'],
        tenant: { id: 'tnt_01960a10-0000-7000-8000-000000000001', name: 'homelab' },
        workspaces: [{ namespace: 'default', name: 'default', primary: true }],
        roles: ['viewer', 'runner', 'builder', 'admin'],
      }),
    }),
  )
  await page.route('**/api/system/status', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ stateConfigured: true }) }),
  )
  await page.route('**/api/approvals*', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([]) }),
  )
  await page.route('**/api/chat-apps', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        {
          id: 'inb_slack',
          namespace: '',
          agent: '',
          name: 'orca-bot',
          kind: 'slack',
          enabled: true,
          config: {},
          secretRef: '',
          createdBy: 'owner',
          createdAt: '2026-12-25T00:00:00Z',
          receivedCount: 4,
          repliedCount: 4,
          rejectedCount: 0,
          path: '/inbound/slack/inb_slack',
          credentials: 'stored',
          canListPlaces: true,
          canPost: true,
          canDirect: true,
          people: [{ id: 'U0OWNER', name: 'Owner' }],
          routes: [],
        },
        {
          id: 'inb_mm',
          namespace: '',
          agent: '',
          name: 'mm-alerts',
          kind: 'mattermost',
          enabled: true,
          config: {},
          secretRef: '',
          createdBy: 'owner',
          createdAt: '2026-12-25T00:00:00Z',
          receivedCount: 0,
          repliedCount: 0,
          rejectedCount: 0,
          path: '/inbound/mattermost/inb_mm',
          credentials: 'stored',
          canListPlaces: false,
          canPost: true,
          canDirect: false,
          people: [],
          routes: [],
        },
      ]),
    }),
  )
  await page.route('**/api/chat-apps/inb_slack/places', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        { id: 'C0GITOPS', name: '#ops', member: true },
        { id: 'C0ALERTS', name: '#alerts', member: false },
      ]),
    }),
  )
  // Register routes from least specific to most specific (Playwright matches in LIFO order).
  await page.route('**/api/notifications/targets', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(state) }),
  )
  await page.route('**/api/notifications/targets/*', async (route) => {
    const method = route.request().method()
    const event = route.request().url().split('/').pop()
    if (method === 'PUT' && event === 'approvals') {
      const body = route.request().postDataJSON() as { mode: string; chat?: { kind: string; app: string; userID?: string; userName?: string; channelID?: string; channelName?: string } }
      state = {
        ...state,
        approvals: {
          ...state.approvals,
          activeSource: 'override',
          effective: { mode: body.mode, chat: body.chat } as typeof state.approvals.effective,
          override: {
            mode: body.mode,
            chat: body.chat,
            setBy: 'owner@homelab.invalid',
            setAt: '2026-12-25T21:30:00Z',
          },
        } as typeof state.approvals,
      }
    } else if (method === 'DELETE' && event === 'approvals') {
      state = {
        ...state,
        approvals: {
          event: 'approvals',
          activeSource: 'git',
          effective: state.approvals.git,
          git: state.approvals.git,
        },
      }
    }
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(state) })
  })
  await page.route('**/api/notifications/targets/test', async (route) => {
    const req = route.request().postDataJSON() as { event?: string; chat?: { userID?: string } }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        ok: true,
        message: `Test ${req.event ?? 'approvals'} notice sent to slack DM ${req.chat?.userID ?? 'U0OWNER'} via app "orca-bot".`,
      }),
    })
  })
}

test.describe('Settings -> Notifications on 390px phone', () => {
  test('navigates from Approvals to Settings -> Notifications, configures DM override, tests, and resets with zero overflow', async ({ page }) => {
    await page.addInitScript(() => {
      try { localStorage.setItem('agentorca-theme', 'dark') } catch { /* ignore */ }
    })
    await mockNotificationsBackend(page)

    // Start on Approvals page and follow admin link to Settings -> Notifications.
    await page.goto('/approvals')
    const notifyLink = page.getByRole('link', { name: 'Notification settings' })
    await expect(notifyLink).toBeVisible()
    const linkBox = await notifyLink.boundingBox()
    expect(linkBox!.height).toBeGreaterThanOrEqual(44)
    await notifyLink.tap()

    await expect(page).toHaveURL(/\/settings\/notifications$/)
    const approvalsForm = page.getByRole('form', { name: 'Approvals notifications' })
    await expect(approvalsForm).toBeVisible()
    await expect(approvalsForm.getByText('TenantConfig (Git)')).toBeVisible()

    // Check zero horizontal overflow on 390px phone.
    const metrics = await page.evaluate(() => ({
      innerWidth: window.innerWidth,
      scrollWidth: document.documentElement.scrollWidth,
    }))
    expect(metrics.scrollWidth).toBeLessThanOrEqual(metrics.innerWidth)

    // Verify 16px input/select font size and >=44px touch targets on phone.
    const appSelect = approvalsForm.getByLabel('Chat app', { exact: true })
    const appFontSize = await appSelect.evaluate((el) => parseFloat(getComputedStyle(el).fontSize))
    expect(appFontSize).toBeGreaterThanOrEqual(16)
    const appBox = await appSelect.boundingBox()
    expect(appBox!.height).toBeGreaterThanOrEqual(44)

    // Switch to Direct message (person), pick Owner, send test, save override.
    const dmRadio = approvalsForm.getByRole('radio', { name: /Direct message/ })
    await dmRadio.check()
    const personSelect = approvalsForm.getByLabel('Person', { exact: true })
    await personSelect.selectOption('U0OWNER')

    const testBtn = approvalsForm.getByRole('button', { name: 'Send test notice' })
    const testBox = await testBtn.boundingBox()
    expect(testBox!.height).toBeGreaterThanOrEqual(44)
    await testBtn.tap()
    await expect(approvalsForm.getByRole('status')).toContainText('Test approvals notice sent')

    const saveBtn = approvalsForm.getByRole('button', { name: 'Save' })
    await saveBtn.tap()
    await expect(approvalsForm.getByText('UI override')).toBeVisible()
    await expect(approvalsForm.getByRole('button', { name: 'Reset to Git' })).toBeVisible()

    await saveShot(page, 'notifications-mobile-dark-390x844.png')

    // Verify still zero overflow after saving override & showing Reset to Git.
    const metricsAfter = await page.evaluate(() => ({
      innerWidth: window.innerWidth,
      scrollWidth: document.documentElement.scrollWidth,
    }))
    expect(metricsAfter.scrollWidth).toBeLessThanOrEqual(metricsAfter.innerWidth)

    // Switch to light mode for visual check.
    await page.getByRole('button', { name: 'Switch to light theme' }).tap()
    await saveShot(page, 'notifications-mobile-light-390x844.png')

    // Reset to Git works.
    await approvalsForm.getByRole('button', { name: 'Reset to Git' }).tap()
    await expect(approvalsForm.getByText('TenantConfig (Git)')).toBeVisible()
  })
})

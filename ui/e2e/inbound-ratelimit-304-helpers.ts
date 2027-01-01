import fs from 'node:fs'
import path from 'node:path'
import { expect, type Page } from '@playwright/test'

const DEFAULT_SHOT_DIR = path.join(process.cwd(), 'test-results', 'ui-304-screenshots')

function shotDir(): string {
  return process.env.SHOT_DIR || DEFAULT_SHOT_DIR
}

async function saveShot(page: Page, filename: string) {
  const dir = shotDir()
  fs.mkdirSync(dir, { recursive: true })
  await page.screenshot({ path: path.join(dir, filename), fullPage: true })
}

async function assertNoOverflow(page: Page) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)
  expect(overflow).toBeLessThanOrEqual(1)
}

interface MockConnection {
  id: string
  namespace: string
  agent: string
  name: string
  kind: string
  enabled: boolean
  config: Record<string, unknown>
  secretRef: string
  createdBy: string
  createdAt: string
  lastPollAt?: string
  receivedCount: number
  repliedCount: number
  rejectedCount: number
  path: string
  url?: string
  refused?: Record<string, number>
  credentials?: string
  canStoreCredentials?: boolean
}

export async function runInboundRateLimitFlow(page: Page, mode: 'desktop' | 'mobile') {
  const isMobile = mode === 'mobile'
  const patchPayloads: Array<{ url: string; body: Record<string, unknown> }> = []
  const postPayloads: Array<{ url: string; body: Record<string, unknown> }> = []

  const slackKind = {
    kind: 'slack',
    descriptor: {
      title: 'Slack',
      summary: 'Ask the agent from Slack channels or direct messages.',
      fields: [
        { key: 'workspaceId', label: 'Workspace id', type: 'string', required: true, help: 'Starts with T.' },
      ],
      secretKeys: [
        { key: 'botToken', required: true },
        { key: 'signingSecret', required: true },
      ],
      allow: { users: 'Slack member IDs.', groups: 'Slack workspace IDs.', channels: 'Slack channel IDs.' },
      setup: ['Paste {{url}} into Slack Event Subscriptions.', 'Invite the bot to the channel.'],
    },
    capabilities: { threads: true, dialect: 'mrkdwn', modes: ['direct', 'mention', 'command', 'channel'], ackFirst: true },
    testable: true,
    receives: true,
  }

  let connections: MockConnection[] = [
    {
      id: 'inb_chat_01',
      namespace: 'default',
      agent: 'support-bot',
      name: 'Support Slack',
      kind: 'slack',
      enabled: true,
      config: {
        allowSenders: ['U01ALICE'],
        allowChannels: ['C01SUPPORT'],
        modes: ['direct', 'mention'],
        ratePerMin: 40,
        senderPerHour: 20,
        adapter: { workspaceId: 'T01ACME' },
      },
      secretRef: 'slack-support-creds',
      createdBy: 'owner@homelab.invalid',
      createdAt: '2026-12-20T00:00:00Z',
      receivedCount: 42,
      repliedCount: 38,
      rejectedCount: 4,
      path: '/inbound/slack/inb_chat_01',
      url: 'https://hooks.example.com/inbound/slack/inb_chat_01',
      refused: { sender_rate: 3, connection_rate: 1 },
      credentials: 'secret',
      canStoreCredentials: true,
    },
    {
      id: 'inb_mail_01',
      namespace: 'default',
      agent: 'support-bot',
      name: 'Support mailbox',
      kind: 'email',
      enabled: true,
      config: {
        allowSenders: ['alice@example.com'],
        allowGroups: ['corp.example'],
        adapter: { mode: 'imap', requireAuthResults: true },
      },
      secretRef: 'mail-creds',
      createdBy: 'owner@homelab.invalid',
      createdAt: '2026-12-19T00:00:00Z',
      lastPollAt: '2027-01-01T00:25:00Z',
      receivedCount: 12,
      repliedCount: 12,
      rejectedCount: 0,
      path: '/inbound/email/inb_mail_01',
      credentials: 'secret',
      canStoreCredentials: true,
    },
  ]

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
  await page.route('**/api/catalog*', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        {
          name: 'support-bot',
          namespace: 'default',
          description: 'Answers customer questions over Slack and email.',
          exampleInputs: ['Summarize open tickets'],
          maintainer: 'platform-team',
          published: true,
          conversational: true,
          deployment: 'support-bot',
          template: false,
          tools: [],
          modelSelector: 'default-chat',
          runCount: 42,
          typicalCostUSD: 0.02,
        },
      ]),
    }),
  )
  await page.route('**/api/agents/default/support-bot/manifest', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        name: 'support-bot',
        namespace: 'default',
        description: 'Answers customer questions over Slack and email.',
        example_inputs: ['Summarize open tickets'],
      }),
    }),
  )
  await page.route('**/api/agents/default/support-bot/connections*', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ required: [], identities: [] }) }),
  )
  await page.route('**/api/inbound-kinds', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([slackKind]) }),
  )
  await page.route('**/api/chat-apps', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify([
        {
          id: 'inb_shared_slack',
          namespace: '',
          agent: '',
          name: 'Acme Workspace',
          kind: 'slack',
          enabled: true,
          config: {},
          secretRef: '',
          createdBy: 'owner@homelab.invalid',
          createdAt: '2026-12-20T00:00:00Z',
          receivedCount: 18,
          repliedCount: 16,
          rejectedCount: 2,
          refused: { sender_rate: 2 },
          path: '/inbound/slack/inb_shared_slack',
          credentials: 'stored',
          canListPlaces: true,
          canPost: true,
          canDirect: true,
          people: [{ id: 'U01ALICE', name: 'Alice' }],
          routes: [
            {
              namespace: 'default',
              agent: 'support-bot',
              allowSenders: ['U01ALICE'],
              approvers: [],
              places: [{ id: 'C01SUPPORT', name: '#support', default: true }],
            },
          ],
          autoPlaces: [],
        },
      ]),
    }),
  )
  await page.route('**/api/inbound-connections/*', async (route) => {
    const method = route.request().method()
    const url = route.request().url()
    if (method === 'PATCH') {
      const id = url.split('/api/inbound-connections/')[1]?.split(/[/?]/)[0]
      const body = route.request().postDataJSON() as Record<string, unknown>
      patchPayloads.push({ url, body })
      connections = connections.map((c) => {
        if (c.id !== id) return c
        return {
          ...c,
          ...(body.enabled !== undefined ? { enabled: Boolean(body.enabled) } : {}),
          ...(body.config !== undefined ? { config: body.config as Record<string, unknown> } : {}),
        }
      })
      const updated = connections.find((c) => c.id === id)
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(updated) })
      return
    }
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ ok: true }) })
  })
  await page.route('**/api/inbound-connections*', async (route) => {
    const method = route.request().method()
    if (method === 'GET') {
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(connections) })
      return
    }
    if (method === 'POST') {
      const body = route.request().postDataJSON() as Record<string, unknown>
      postPayloads.push({ url: route.request().url(), body })
      const created: MockConnection = {
        id: 'inb_chat_new',
        namespace: String(body.namespace ?? 'default'),
        agent: String(body.agent ?? 'support-bot'),
        name: String(body.name ?? 'New channel'),
        kind: String(body.kind ?? 'slack'),
        enabled: true,
        config: (body.config as Record<string, unknown>) ?? {},
        secretRef: String(body.secretRef ?? ''),
        createdBy: 'owner@homelab.invalid',
        createdAt: '2027-01-01T00:35:00Z',
        receivedCount: 0,
        repliedCount: 0,
        rejectedCount: 0,
        path: '/inbound/slack/inb_chat_new',
        url: 'https://hooks.example.com/inbound/slack/inb_chat_new',
        credentials: body.secretRef ? 'secret' : '',
        canStoreCredentials: true,
      }
      connections = [...connections, created]
      await route.fulfill({ status: 201, contentType: 'application/json', body: JSON.stringify(created) })
      return
    }
    await route.continue()
  })

  // 1. Navigate to Agent → Channels tab.
  await page.goto('/agents/details/default/support-bot')
  await page.getByRole('tab', { name: 'Channels' }).click()

  const slackCard = page.getByRole('listitem', { name: 'Channel Support Slack' })
  const mailCard = page.getByRole('listitem', { name: 'Channel Support mailbox' })
  await expect(slackCard).toBeVisible()
  await expect(slackCard.getByText('Rate limit: 20 runs per sender / hour.')).toBeVisible()
  await expect(slackCard.getByText('3: one sender reached the hourly limit')).toBeVisible()
  await expect(mailCard.getByText('Rate limit: 10 runs per sender / hour (default).')).toBeVisible()
  await assertNoOverflow(page)
  await saveShot(page, `ui-304-${mode}-channels-list.png`)

  // 2. Open Edit limit, verify mobile touch/font geometry, and test out-of-range validation.
  await slackCard.getByRole('button', { name: 'Edit limit' }).click()
  const limitForm = slackCard.getByRole('form', { name: 'Rate limit for Support Slack' })
  const limitInput = limitForm.getByLabel('Runs per sender per hour')
  await expect(limitInput).toHaveValue('20')

  if (isMobile) {
    const metrics = await limitInput.evaluate((el) => {
      const style = window.getComputedStyle(el)
      const rect = el.getBoundingClientRect()
      return { fontSize: parseFloat(style.fontSize), height: rect.height }
    })
    expect(metrics.fontSize).toBeGreaterThanOrEqual(16)
    expect(metrics.height).toBeGreaterThanOrEqual(44)
  }

  await limitInput.fill('121')
  await limitForm.getByRole('button', { name: 'Save limit' }).click()
  await expect(limitForm.getByRole('alert')).toContainText('between 1 and 120')
  expect(patchPayloads).toHaveLength(0)
  await assertNoOverflow(page)
  await saveShot(page, `ui-304-${mode}-edit-validation.png`)

  // 3. Save valid rate limit and confirm existing config fields are preserved.
  await limitInput.fill('35')
  await limitForm.getByRole('button', { name: 'Save limit' }).click()
  await expect(slackCard.getByRole('status')).toContainText('Saved rate limit: 35 runs per sender / hour.')
  await expect(slackCard.getByText('Rate limit: 35 runs per sender / hour.', { exact: true })).toBeVisible()
  expect(patchPayloads).toHaveLength(1)
  expect(patchPayloads[0].body).toEqual({
    config: {
      allowSenders: ['U01ALICE'],
      allowChannels: ['C01SUPPORT'],
      modes: ['direct', 'mention'],
      ratePerMin: 40,
      senderPerHour: 35,
      adapter: { workspaceId: 'T01ACME' },
    },
  })
  await assertNoOverflow(page)
  await saveShot(page, `ui-304-${mode}-edit-saved.png`)

  // 4. Open Add a channel → Slack and verify optional senderPerHour input.
  await page.getByRole('button', { name: 'Add a channel' }).click()
  await page.getByRole('button', { name: 'Slack', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: 'Add a Slack channel' })
  await dialog.getByLabel('Name').fill('Urgent alerts')
  await dialog.getByLabel('Workspace id').fill('T01ACME')
  const createLimit = dialog.getByLabel('Runs per sender per hour (optional)')
  await createLimit.fill('45')
  await assertNoOverflow(page)
  await saveShot(page, `ui-304-${mode}-create-dialog.png`)

  await dialog.getByRole('button', { name: 'Create channel' }).click()
  await expect.poll(() => postPayloads.length).toBe(1)
  expect(postPayloads[0].body).toMatchObject({
    name: 'Urgent alerts',
    kind: 'slack',
    config: { senderPerHour: 45 },
  })
  await expect(page.getByRole('listitem', { name: 'Channel Urgent alerts' }).getByText('Rate limit: 45 runs per sender / hour.')).toBeVisible()

  // 5. Verify Settings → Chat apps shows read-only effective limit without an Edit limit button.
  await page.goto('/settings/chat-apps')
  const sharedCard = page.getByRole('listitem', { name: 'Chat app Acme Workspace' })
  await expect(sharedCard).toBeVisible()
  await expect(sharedCard.getByText(/Rate limit: 10 runs per sender \/ hour \(default\)/)).toBeVisible()
  await expect(sharedCard.getByRole('button', { name: 'Edit limit' })).toHaveCount(0)
  await assertNoOverflow(page)
  await saveShot(page, `ui-304-${mode}-chat-apps.png`)
}

import fs from 'node:fs'
import path from 'node:path'
import { test, expect, type Page } from '@playwright/test'

const SHOT_DIR = path.join(process.cwd(), 'test-results', 'mobile-screenshots')

function ensureShotDir() {
  fs.mkdirSync(SHOT_DIR, { recursive: true })
}

async function saveShot(page: Page, filename: string) {
  ensureShotDir()
  await page.screenshot({ path: path.join(SHOT_DIR, filename) })
}

async function assertPhoneMetrics(page: Page) {
  const metrics = await page.evaluate(() => {
    const doc = document.documentElement
    const main = document.querySelector('main')
    const mainRect = main ? main.getBoundingClientRect() : { width: 0, left: 0 }
    const inputSizes = (Array.from(document.querySelectorAll('input, select, textarea')) as HTMLElement[])
      .filter((el) => {
        const r = el.getBoundingClientRect()
        return r.width > 0 && r.height > 0 && !['checkbox', 'radio', 'range'].includes((el as HTMLInputElement).type)
      })
      .map((el) => parseFloat(getComputedStyle(el).fontSize))
    return {
      innerWidth: window.innerWidth,
      scrollWidth: doc.scrollWidth,
      mainWidth: mainRect.width,
      inputSizes,
    }
  })
  expect(metrics.scrollWidth, 'page must not overflow horizontally').toBeLessThanOrEqual(metrics.innerWidth)
  expect(metrics.mainWidth, '<main> must span phone viewport').toBeGreaterThanOrEqual(360)
  for (const sz of metrics.inputSizes) {
    expect(sz, 'visible input/select/textarea font size must be >=16px').toBeGreaterThanOrEqual(16)
  }
}

async function mockCommonApi(page: Page) {
  await page.addInitScript(() => {
    try { localStorage.setItem('agentorca-theme', 'dark') } catch { /* ignore */ }
  })
  await page.route('**/api/system/status**', (route) =>
    route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ stateConfigured: true, subsystems: [], metrics: [] }) }),
  )
  await page.route('**/api/me**', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        userId: 'ada',
        groups: ['platform'],
        tenant: { id: 'tnt_alpha', name: 'alpha' },
        workspaces: [{ name: 'team-a', namespace: 'team-a', primary: true }],
        roles: ['viewer', 'runner', 'builder', 'approver', 'operator', 'admin'],
      }),
    }),
  )
  await page.route('**/api/fleet**', (route) =>
    route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ window: '24h', since: '2026-12-24T12:00:00Z', tenantSpendUSD: 0, tenantBudgetUSD: null, agents: [] }),
    }),
  )
}

test.describe('Mobile Core Phone Workflows (390x844 touch)', () => {
  test('BoardsView drills down list -> thread -> artifacts sheet -> composer -> back', async ({ page }) => {
    await mockCommonApi(page)
    await page.route('**/api/approvals**', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ approvals: [] }) }),
    )

    const boardSummary = {
      id: 'brd-demo-1',
      tenantId: 'tnt_alpha',
      namespace: 'team-a',
      topic: 'Investigate checkout API latency spike across EU replicas',
      kind: 'task',
      rootRunId: 'run-root-42',
      createdByType: 'agent',
      createdById: 'team-a/ops-investigator',
      status: 'open',
      maxWakes: 20,
      wakeCount: 3,
      budgetMaxUsd: 5.0,
      spentUsd: 0.42,
      idleSandboxTtlSec: 900,
      nextSeq: 2,
      memberCount: 3,
      createdAt: '2026-12-25T10:00:00Z',
      updatedAt: '2026-12-25T11:30:00Z',
    }
    const messages: Array<Record<string, unknown>> = [
      {
        seq: 1,
        msgId: 'msg-1',
        senderType: 'agent',
        senderId: 'team-a/ops-investigator',
        senderRunId: 'run-inv-1',
        recipients: ['team-a/ops-investigator', 'team-a/ops-fixer', 'team-a/net-sentinel'],
        isNarrowed: false,
        body: 'Detected DB pool saturation:\n\n| Service | Region | Active Conns | Max Conns | P99 Latency |\n|---|---|---|---|---|\n| checkout-api | eu-west-1 | 50 | 50 | 1420ms |\n| payment-svc | eu-west-1 | 18 | 50 | 112ms |',
        artifacts: [
          { name: 'pool-report.md', version: 2, content_type: 'text/markdown', sha384: 'sha384-demo-v2', size_bytes: 512 },
        ],
        verified: true,
        signatureAlg: 'ml-dsa-87',
        provenanceLabel: 'Agent team-a/ops-investigator (run run-inv-1)',
        createdAt: '2026-12-25T11:20:00Z',
      },
    ]

    let paused = false
    await page.route('**/api/boards/team-a/brd-demo-1/stream**', (route) =>
      route.fulfill({ status: 200, contentType: 'text/event-stream', body: ': ok\n\n' }),
    )
    await page.route('**/api/boards/team-a/brd-demo-1/artifacts/pool-report.md**', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          boardId: 'brd-demo-1',
          name: 'pool-report.md',
          version: 2,
          contentType: 'text/markdown',
          sizeBytes: 512,
          plaintextSha384: 'sha384-demo-v2',
          isNarrowed: false,
          senderType: 'agent',
          senderId: 'team-a/ops-investigator',
          content: '# Pool Saturation Report\n\nIncrease `max_open_conns` from 50 to 120.',
          encoding: 'utf-8',
          verified: true,
          signatureAlg: 'ml-dsa-87',
          provenanceLabel: 'Agent team-a/ops-investigator',
          createdAt: '2026-12-25T11:20:00Z',
        }),
      }),
    )
    await page.route('**/api/boards/team-a/brd-demo-1/pause**', (route) => {
      paused = true
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ boardId: 'brd-demo-1', status: 'paused' }) })
    })
    await page.route('**/api/boards/team-a/brd-demo-1/messages**', async (route) => {
      const body = route.request().postDataJSON() as { body: string; to?: string[] }
      const posted = {
        seq: 2,
        msgId: 'msg-2',
        senderType: 'human',
        senderId: 'ada',
        recipients: body.to ?? ['team-a/ops-investigator', 'team-a/ops-fixer'],
        isNarrowed: Boolean(body.to?.length),
        body: body.body,
        verified: true,
        signatureAlg: 'ml-dsa-87',
        provenanceLabel: 'Human ada (via operator gateway)',
        createdAt: '2026-12-25T11:35:00Z',
      }
      messages.push(posted)
      await route.fulfill({ status: 201, contentType: 'application/json', body: JSON.stringify(posted) })
    })
    await page.route('**/api/boards/team-a/brd-demo-1', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          board: { ...boardSummary, status: paused ? 'paused' : 'open' },
          members: [
            { agent: 'team-a/ops-investigator', namespace: 'team-a', agentName: 'ops-investigator', role: 'read_write', addedBy: 'team-a/ops-investigator', lastReadSeq: 1, joinedAt: '2026-12-25T10:00:00Z' },
            { agent: 'team-a/ops-fixer', namespace: 'team-a', agentName: 'ops-fixer', role: 'read_write', addedBy: 'team-a/ops-investigator', lastReadSeq: 1, joinedAt: '2026-12-25T10:00:00Z' },
            { agent: 'team-a/net-sentinel', namespace: 'team-a', agentName: 'net-sentinel', role: 'read_write', addedBy: 'team-a/ops-investigator', lastReadSeq: 1, joinedAt: '2026-12-25T10:00:00Z' },
          ],
          messages,
          artifacts: [
            { name: 'pool-report.md', version: 1, contentType: 'text/markdown', sizeBytes: 240, plaintextSha384: 'sha384-demo-v1', isNarrowed: false, createdAt: '2026-12-25T11:10:00Z' },
            { name: 'pool-report.md', version: 2, contentType: 'text/markdown', sizeBytes: 512, plaintextSha384: 'sha384-demo-v2', isNarrowed: false, createdAt: '2026-12-25T11:20:00Z' },
          ],
          wakes: [],
        }),
      }),
    )
    await page.route('**/api/boards**', (route) => {
      if (route.request().url().includes('/boards/team-a/brd-demo-1')) return route.fallback()
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ boards: [boardSummary] }) })
    })

    // 1. List view on /boards
    await page.goto('/boards')
    const listAside = page.locator('aside[aria-label="Boards"]')
    await expect(listAside).toBeVisible()
    const asideBox = await listAside.boundingBox()
    expect(asideBox!.width).toBeGreaterThanOrEqual(360)
    await assertPhoneMetrics(page)
    await saveShot(page, '10-boards-list-390x844.png')

    // 2. Drill down to thread
    await page.getByText('Investigate checkout API latency spike across EU replicas').tap()
    await expect(page).toHaveURL(/\/boards\/team-a\/brd-demo-1$/)
    await expect(listAside).toHaveCount(0)
    await expect(page.getByRole('navigation', { name: 'Primary' })).toHaveCount(0)
    await expect(page.getByText('Detected DB pool saturation:')).toBeVisible()
    await assertPhoneMetrics(page)

    const backLink = page.getByRole('link', { name: 'Back to Boards' })
    const backBox = await backLink.boundingBox()
    expect(backBox!.height).toBeGreaterThanOrEqual(44)
    await saveShot(page, '11-boards-thread-390x844.png')

    // 3. Open full-screen artifacts sheet
    await page.getByRole('button', { name: /Artifacts \(1\)/ }).tap()
    const sheet = page.getByRole('dialog', { name: 'Board artifacts' })
    await expect(sheet).toBeVisible()
    const sheetBox = await sheet.boundingBox()
    expect(sheetBox!.width).toBeGreaterThanOrEqual(380)
    await expect(sheet.getByText(/Increase/)).toBeVisible()
    await assertPhoneMetrics(page)
    await saveShot(page, '12-boards-artifacts-390x844.png')
    await sheet.getByRole('button', { name: 'Close artifacts panel' }).tap()
    await expect(sheet).toHaveCount(0)

    // 4. Overflow menu -> Pause wakes
    await page.getByRole('button', { name: 'Board actions' }).tap()
    await page.getByRole('menuitem', { name: 'Pause wakes' }).tap()
    expect(paused).toBe(true)

    // 5. Steering composer with collapsible To: chips and 44px Send
    const toToggle = page.getByRole('button', { name: /To: All members/i })
    await toToggle.tap()
    await page.getByRole('button', { name: 'team-a/ops-fixer' }).tap()
    await page.getByLabel('Steering message').fill('Proceed with pool increase to 120.')
    const sendBtn = page.getByRole('button', { name: 'Send' })
    const sendBox = await sendBtn.boundingBox()
    expect(sendBox!.height).toBeGreaterThanOrEqual(44)
    await sendBtn.tap()
    await expect(page.getByText('Proceed with pool increase to 120.')).toBeVisible()

    // 6. Back to Boards restores list
    await backLink.tap()
    await expect(page).toHaveURL(/\/boards$/)
    await expect(listAside).toBeVisible()
  })

  test('ApprovalsView stacks header cleanly without narrow wrapping and renders 50/50 44px Reject/Approve', async ({ page }) => {
    await mockCommonApi(page)
    let pendingList = [
      {
        id: 'ap-demo-1',
        namespace: 'team-a',
        runName: 'ops-fixer-run-99',
        kind: 'tool',
        summary: 'ops-fixer-run-99 wants to run actuate tool "kubectl_rollout_restart" on checkout-api',
        details: {
          tool: 'kubectl_rollout_restart',
          sideEffect: 'actuate',
          arguments: '{"namespace":"prod","deployment":"checkout-api","reason":"apply_pool_config"}',
          rationale: 'Apply updated database pool limits cleanly.',
        },
        approverGroups: ['platform-sre'],
        status: 'pending',
        requestedAt: '2026-12-25T11:25:00Z',
        expiresAt: '2026-12-25T13:25:00Z',
      },
    ]

    await page.route('**/api/approvals**', (route) => {
      if (/\/api\/approvals\/[^/]+\/(approve|reject)/.test(route.request().url())) return route.fallback()
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ approvals: pendingList }) })
    })
    await page.route('**/api/approvals/ap-demo-1/approve**', async (route) => {
      pendingList = []
      await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ status: 'approved' }) })
    })

    await page.goto('/approvals')
    const summaryEl = page.getByText(/wants to run actuate tool/)
    await expect(summaryEl).toBeVisible()
    await assertPhoneMetrics(page)

    // Summary must span full card width (fixing 1-char/line wrap)
    const summaryBox = await summaryEl.boundingBox()
    expect(summaryBox!.width).toBeGreaterThanOrEqual(280)

    // Reject & Approve buttons sit side by side, each >= 44px tall and ~50% width
    const rejectBtn = page.getByRole('button', { name: 'Reject' })
    const approveBtn = page.getByRole('button', { name: 'Approve' })
    const rBox = await rejectBtn.boundingBox()
    const aBox = await approveBtn.boundingBox()
    expect(rBox!.height).toBeGreaterThanOrEqual(44)
    expect(aBox!.height).toBeGreaterThanOrEqual(44)
    expect(Math.abs(rBox!.y - aBox!.y)).toBeLessThanOrEqual(2)
    expect(Math.abs(rBox!.width - aBox!.width)).toBeLessThanOrEqual(4)
    await saveShot(page, '13-approvals-390x844.png')

    await page.getByLabel('Reason for the decision').fill('Looks safe after canary check')
    await approveBtn.tap()
    await expect(page.getByText('Nothing waiting for a decision')).toBeVisible()
  })

  test('HomeBoard stacks single-column, hides Half/Full toggle on phone, and supports Ask + Clarify', async ({ page }) => {
    await mockCommonApi(page)
    await page.route('**/api/approvals**', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ approvals: [] }) }),
    )
    await page.route('**/api/schedules**', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([]) }),
    )
    await page.route('**/api/runs**', (route) => {
      if (route.request().url().includes('/answer')) return route.fallback()
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([]) })
    })
    await page.route('**/api/runs/team-a/run-q1/answer**', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ runName: 'run-q2' }) }),
    )
    await page.route('**/api/routing**', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ auto: false, hasDefault: false }) }),
    )
    await page.route('**/api/catalog**', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([
          {
            name: 'ops-investigator',
            namespace: 'team-a',
            description: 'Investigates cluster incidents',
            exampleInputs: ['Check pod restarts in prod'],
            maintainer: 'Platform',
            published: true,
            conversational: true,
            deployment: 'ops-investigator',
            template: false,
            tools: ['kubectl'],
            modelSelector: 'auto',
            runCount: 12,
            typicalCostUSD: 0.08,
          },
        ]),
      }),
    )
    await page.route('**/api/agents/team-a/ops-investigator/manifest**', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          name: 'ops-investigator',
          description: 'Investigates cluster incidents',
          example_inputs: ['Check pod restarts in prod'],
        }),
      }),
    )
    await page.route('**/api/connections**', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([]) }),
    )

    let answered = false
    await page.route('**/api/my/runs**', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          scope: 'user',
          userId: 'ada',
          runs: answered
            ? []
            : [
                {
                  name: 'run-q1',
                  namespace: 'team-a',
                  agentRef: 'ops-investigator',
                  phase: 'WaitingForInput',
                  clarifyQuestion: 'Should I check staging or production namespaces?',
                  spendUSD: '0.02',
                  input: 'Check pod restarts',
                  createdAt: '2026-12-25T11:15:00Z',
                },
              ],
        }),
      }),
    )

    await page.goto('/')
    await expect(page.getByText('Should I check staging or production namespaces?')).toBeVisible()
    await assertPhoneMetrics(page)
    await saveShot(page, '14-home-workflows-390x844.png')

    // Customize mode hides Half/Full toggle on phone and provides >=44px controls
    await page.getByRole('button', { name: 'Customize' }).tap()
    await expect(page.getByRole('button', { name: /half width|full width/i })).toHaveCount(0)
    const moveBtn = page.getByRole('button', { name: 'Move Problems earlier' })
    const moveBox = await moveBtn.boundingBox()
    expect(moveBox!.height).toBeGreaterThanOrEqual(44)
    expect(moveBox!.width).toBeGreaterThanOrEqual(44)
    await saveShot(page, '15-home-customize-390x844.png')
    await page.getByRole('button', { name: 'Done' }).tap()

    // Answer clarification inline
    await page.getByLabel('Your answer to ops-investigator').fill('Check production only')
    answered = true
    const sendAnswer = page.getByRole('button', { name: 'Send answer' })
    const sendAnswerBox = await sendAnswer.boundingBox()
    expect(sendAnswerBox!.height).toBeGreaterThanOrEqual(44)
    await sendAnswer.tap()
    await expect(page.getByText('Should I check staging or production namespaces?')).toHaveCount(0)
  })

  test('AgentCatalog filters collapse, AgentPage scrolls tabs, and DeploymentView chat stays full-bleed', async ({ page }) => {
    await mockCommonApi(page)
    await page.route('**/api/approvals**', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ approvals: [] }) }),
    )
    await page.route('**/api/connections**', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([]) }),
    )
    await page.route('**/api/catalog**', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([
          {
            name: 'ops-investigator',
            namespace: 'team-a',
            description: 'Investigates cluster incidents and summarizes pod health.',
            exampleInputs: ['Check pod restarts in prod', 'Summarize failed jobs'],
            maintainer: 'Platform',
            published: true,
            conversational: true,
            deployment: 'ops-investigator',
            template: false,
            tools: ['kubectl'],
            modelSelector: 'auto',
            runCount: 12,
            typicalCostUSD: 0.08,
          },
          {
            name: 'draft-helper',
            namespace: 'team-a',
            description: 'Work-in-progress helper.',
            exampleInputs: [],
            maintainer: 'Apps',
            published: false,
            conversational: false,
            template: false,
            tools: [],
            modelSelector: 'auto',
            runCount: 0,
            typicalCostUSD: null,
          },
        ]),
      }),
    )
    await page.route('**/api/agents/team-a/ops-investigator/manifest**', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          name: 'ops-investigator',
          description: 'Investigates cluster incidents and summarizes pod health.',
          example_inputs: ['Check pod restarts in prod', 'Summarize failed jobs'],
        }),
      }),
    )
    await page.route('**/api/deployments/team-a/ops-investigator/history**', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ messages: [] }) }),
    )
    await page.route('**/api/deployments/team-a/ops-investigator', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          name: 'ops-investigator',
          namespace: 'team-a',
          phase: 'Failed',
          readyReplicas: 0,
          agentRef: 'ops-investigator',
          message: 'CrashLoopBackOff: upstream model router endpoint timed out after 30s while bootstrapping warm pod',
        }),
      }),
    )
    await page.route('**/api/costs**', (route) =>
      route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ totalUSD: '0.1800' }) }),
    )
    await page.route('**/api/runs**', (route) =>
      route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([
          {
            name: 'ops-investigator-chat-1',
            namespace: 'team-a',
            agentRef: 'ops-investigator',
            phase: 'Succeeded',
            spendUSD: '0.04',
            startTime: '2026-12-25T11:00:00Z',
          },
        ]),
      }),
    )

    // 1. AgentCatalog collapsed filters -> expand -> filter
    await page.goto('/agents')
    await expect(page.getByRole('list', { name: 'Agents' })).toBeVisible()
    await expect(page.getByLabel('Status')).toHaveCount(0)
    await assertPhoneMetrics(page)

    const filtersBtn = page.getByRole('button', { name: 'Filters' })
    const fBox = await filtersBtn.boundingBox()
    expect(fBox!.height).toBeGreaterThanOrEqual(44)
    await filtersBtn.tap()
    await expect(page.getByLabel('Status')).toBeVisible()
    await page.getByLabel('Status').selectOption('published')
    await expect(page.getByRole('button', { name: 'Filters (1)' })).toBeVisible()
    await assertPhoneMetrics(page)
    await saveShot(page, '16-agents-filters-390x844.png')

    // 2. AgentPage Run tab + scrollable DSTabBar
    await page.getByRole('link', { name: 'ops-investigator, published' }).tap()
    await expect(page).toHaveURL(/\/agents\/details\/team-a\/ops-investigator$/)
    const runBtn = page.getByRole('button', { name: 'Run agent' })
    await expect(runBtn).toBeVisible()
    const runBox = await runBtn.boundingBox()
    expect(runBox!.height).toBeGreaterThanOrEqual(44)
    expect(runBox!.width).toBeGreaterThanOrEqual(300)

    const widgetTab = page.getByRole('tab', { name: 'Chat widget' })
    await widgetTab.scrollIntoViewIfNeeded()
    await expect(widgetTab).toBeVisible()
    await assertPhoneMetrics(page)
    await saveShot(page, '17-agent-page-run-390x844.png')

    // 3. AgentPage Chat tab -> DeploymentView full-bleed chat + clamped errorChip + scrollable tabs + 44px send
    const chatTab = page.getByRole('tab', { name: 'Chat', exact: true })
    await chatTab.scrollIntoViewIfNeeded()
    await chatTab.tap()
    await expect(page).toHaveURL(/\/agents\/details\/team-a\/ops-investigator\?tab=chat$/)
    await expect(page.getByRole('navigation', { name: 'Primary' })).toHaveCount(0)
    await expect(page.getByText(/CrashLoopBackOff/)).toBeVisible()
    await assertPhoneMetrics(page)

    const sendBtn = page.getByRole('button', { name: 'Send message' })
    const sBox = await sendBtn.boundingBox()
    expect(sBox!.width).toBeGreaterThanOrEqual(44)
    expect(sBox!.height).toBeGreaterThanOrEqual(44)
    await saveShot(page, '18-agent-chat-390x844.png')

    // Switch DeploymentView's custom tabBar to Runs and verify
    await page.getByRole('tab', { name: /Runs \(1\)/ }).tap()
    await expect(page.getByText('ops-investigator-chat-1')).toBeVisible()
    await assertPhoneMetrics(page)

    // 4. Published-agent chat route hides bottom nav and renders full-bleed chat
    await page.goto('/agents/published/team-a/ops-investigator')
    await expect(page.getByRole('navigation', { name: 'Primary' })).toHaveCount(0)
    await expect(page.getByRole('link', { name: /Back to Agents/i })).toBeVisible()
    await expect(page.getByText(/CrashLoopBackOff/)).toBeVisible()
    await assertPhoneMetrics(page)
    const pubSendBox = await page.getByRole('button', { name: 'Send message' }).boundingBox()
    expect(pubSendBox!.width).toBeGreaterThanOrEqual(44)
    expect(pubSendBox!.height).toBeGreaterThanOrEqual(44)
    await saveShot(page, '19-published-chat-390x844.png')
  })
})

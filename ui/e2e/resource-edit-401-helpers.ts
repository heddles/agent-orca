import fs from 'node:fs'
import path from 'node:path'
import { expect, type Page, type Route } from '@playwright/test'

export const SHOT_DIR =
  process.env.SHOT_DIR ||
  path.join(process.cwd(), 'test-results', 'resource-edit-401')

export async function saveShot(page: Page, filename: string) {
  fs.mkdirSync(SHOT_DIR, { recursive: true })
  await page.screenshot({ path: path.join(SHOT_DIR, filename), fullPage: false })
}

export async function assertNoHorizontalOverflow(page: Page, label: string) {
  const m = await page.evaluate(() => ({
    innerWidth: window.innerWidth,
    scrollWidth: document.documentElement.scrollWidth,
    bodyScrollWidth: document.body.scrollWidth,
  }))
  expect(m.scrollWidth, `${label}: documentElement horizontal overflow`).toBeLessThanOrEqual(m.innerWidth)
  expect(m.bodyScrollWidth, `${label}: body horizontal overflow`).toBeLessThanOrEqual(m.innerWidth)
}

export async function assertPhoneInputFontSize(page: Page, label: string) {
  const sizes = await page.evaluate(() =>
    Array.from(document.querySelectorAll<HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement>('input, select, textarea'))
      .filter((el) => {
        const r = el.getBoundingClientRect()
        return r.width > 0 && r.height > 0 && !['checkbox', 'radio', 'range', 'hidden'].includes(el.type)
      })
      .map((el) => ({ tag: el.tagName, size: parseFloat(getComputedStyle(el).fontSize) })),
  )
  for (const item of sizes) {
    expect(item.size, `${label}: ${item.tag} fontSize must be >= 16px on phone`).toBeGreaterThanOrEqual(16)
  }
}

export interface MockState {
  providerRV: number
  providerSpec: Record<string, unknown>
  providerLastModBy: string
  providerHandoffPending: boolean
  providerHandoffExpires?: string
  nextPutMode: 'ok' | '422' | '409' | '403' | '428'
  lastPutBody: Record<string, unknown> | null
}

export function createInitialMockState(): MockState {
  return {
    providerRV: 12,
    providerSpec: {
      protocol: 'chat',
      litellmModel: 'openai/glm-5-3-flash',
      baseURL: 'http://maple-proxy:8080/v1',
      latencyProfile: 'fast',
      capabilities: ['fast', 'code'],
      constraints: {
        contextWindow: 128000,
        costPerMillionInputTokens: '0.50',
        costPerMillionOutputTokens: '1.50',
      },
      credentialsRef: { name: 'maple-key', key: 'api-key' },
    },
    providerLastModBy: 'alice@example.com',
    providerHandoffPending: false,
    nextPutMode: 'ok',
    lastPutBody: null,
  }
}

const NS = 'default'

const ME = {
  userId: 'bob@example.com',
  groups: ['platform-admins'],
  tenant: { id: 'tnt_default', name: 'default' },
  workspaces: [{ name: 'default', namespace: NS, primary: true }],
  roles: ['viewer', 'runner', 'builder', 'approver', 'operator', 'admin'],
}

function json(route: Route, body: unknown, status = 200) {
  return route.fulfill({
    status,
    contentType: 'application/json',
    body: JSON.stringify(body),
  })
}

export async function installResourceApiMocks(page: Page, state: MockState) {
  const buildUIProvider = () => ({
    apiVersion: 'agentorca.agentorca.io/v1alpha1',
    kind: 'ModelProvider',
    metadata: {
      name: 'glm-flash-ui',
      namespace: NS,
      resourceVersion: String(state.providerRV),
      annotations: {
        'agentorca.io/owner': 'ui',
        'agentorca.io/last-modified-by': state.providerLastModBy,
        'agentorca.io/last-modified-at': '2026-12-31T18:30:00Z',
      },
    },
    spec: state.providerSpec,
    ownership: {
      owner: 'ui',
      editable: true,
      handoff: state.providerHandoffPending
        ? { pending: true, expires: state.providerHandoffExpires ?? '2027-01-01T12:00:00Z' }
        : { pending: false },
    },
  })

  const buildGitProvider = () => ({
    apiVersion: 'agentorca.agentorca.io/v1alpha1',
    kind: 'ModelProvider',
    metadata: {
      name: 'claude-sonnet-git',
      namespace: NS,
      resourceVersion: '88',
      annotations: {
        'argocd.argoproj.io/tracking-id': 'homelab-apps:agentorca.agentorca.io/ModelProvider:default/claude-sonnet-git',
      },
    },
    spec: {
      protocol: 'chat',
      litellmModel: 'anthropic/claude-sonnet-4-6',
      latencyProfile: 'medium',
      capabilities: ['reasoning', 'code', 'vision'],
      constraints: {
        contextWindow: 200000,
        costPerMillionInputTokens: '3.00',
        costPerMillionOutputTokens: '15.00',
      },
      credentialsRef: { name: 'anthropic-key', key: 'api-key' },
    },
    ownership: {
      owner: 'git',
      tool: 'Argo CD',
      app: 'homelab-apps',
      editable: false,
      handoff: { pending: false },
    },
  })

  await page.route('**/api/**', async (route) => {
    const req = route.request()
    const url = new URL(req.url())
    const p = url.pathname
    const method = req.method()

    if (p === '/api/me') return json(route, ME)
    if (p === '/api/namespaces') return json(route, [NS])
    if (p === '/api/version') return json(route, { version: '0.1.0-verify' })
    if (p === '/api/approvals') return json(route, [])

    // Summary list endpoint used by ConfigList & ConfigDetailView
    if (p === '/api/modelproviders') {
      const uiSpec = state.providerSpec as Record<string, unknown>
      const uiConstraints = (uiSpec.constraints ?? {}) as Record<string, unknown>
      return json(route, [
        {
          name: 'glm-flash-ui',
          namespace: NS,
          litellmModel: String(uiSpec.litellmModel ?? ''),
          baseURL: String(uiSpec.baseURL ?? ''),
          latencyProfile: String(uiSpec.latencyProfile ?? 'medium'),
          capabilities: Array.isArray(uiSpec.capabilities) ? uiSpec.capabilities : [],
          contextWindow: Number(uiConstraints.contextWindow ?? 0),
          costPerMillionInputTokens: String(uiConstraints.costPerMillionInputTokens ?? ''),
          costPerMillionOutputTokens: String(uiConstraints.costPerMillionOutputTokens ?? ''),
          ready: true,
        },
        {
          name: 'claude-sonnet-git',
          namespace: NS,
          litellmModel: 'anthropic/claude-sonnet-4-6',
          latencyProfile: 'medium',
          capabilities: ['reasoning', 'code', 'vision'],
          contextWindow: 200000,
          costPerMillionInputTokens: '3.00',
          costPerMillionOutputTokens: '15.00',
          ready: true,
        },
        {
          name: 'legacy-unknown',
          namespace: NS,
          litellmModel: 'openai/gpt-4o-mini',
          latencyProfile: 'fast',
          capabilities: ['fast'],
          contextWindow: 128000,
          ready: true,
        },
        {
          name: 'restricted-ui',
          namespace: NS,
          litellmModel: 'openai/gpt-4o',
          latencyProfile: 'medium',
          capabilities: ['reasoning'],
          contextWindow: 128000,
          ready: true,
        },
      ])
    }

    // Deployment detail + resource for AgentDeployment matrix check
    if (p === `/api/deployments/${NS}/support-bot` && method === 'GET') {
      return json(route, {
        name: 'support-bot',
        namespace: NS,
        agentRef: 'support-agent',
        phase: 'Running',
        readyReplicas: 1,
        availableReplicas: 1,
        consecutiveFailures: 0,
      })
    }
    if (p === `/api/resources/agentdeployments/${NS}/support-bot` && method === 'GET') {
      return json(route, {
        apiVersion: 'agentorca.agentorca.io/v1alpha1',
        kind: 'AgentDeployment',
        metadata: { name: 'support-bot', namespace: NS, resourceVersion: '21' },
        spec: { agentRef: 'support-agent', replicas: 1 },
        ownership: { owner: 'ui', editable: true, handoff: { pending: false } },
      })
    }

    // Workflow detail + resource for AgentWorkflow matrix check
    if (p === `/api/workflows/${NS}/triage-flow` && method === 'GET') {
      return json(route, {
        name: 'triage-flow',
        namespace: NS,
        phase: 'Succeeded',
        steps: [{ name: 'screen', phase: 'Succeeded', output: 'Ready' }],
        totalSpendUSD: '0.0120',
      })
    }
    if (p === `/api/resources/agentworkflows/${NS}/triage-flow` && method === 'GET') {
      return json(route, {
        apiVersion: 'agentorca.agentorca.io/v1alpha1',
        kind: 'AgentWorkflow',
        metadata: { name: 'triage-flow', namespace: NS, resourceVersion: '31' },
        spec: { steps: [{ name: 'screen', agentRef: 'support-agent' }] },
        ownership: { owner: 'ui', editable: true, handoff: { pending: false } },
      })
    }

    // Schedules list for AgentSchedule matrix check
    if (p === '/api/schedules' && method === 'GET') {
      return json(route, [
        {
          name: 'morning-digest',
          namespace: NS,
          schedule: '0 8 * * 1-5',
          timeZone: 'UTC',
          concurrencyPolicy: 'Forbid',
          targetKind: 'agent',
          target: 'support-agent',
          state: 'active',
          suspended: false,
          lastResult: { status: 'succeeded', at: '2026-12-31T08:00:00Z' },
          spentTodayUSD: '0.00',
          spentMonthUSD: '0.42',
          consecutiveFailures: 0,
          active: [],
          recentSkips: [],
          ownership: { owner: 'ui', editable: true, handoff: { pending: false } },
        },
      ])
    }

    // Export / GitOps handoff
    if (p === `/api/resources/modelproviders/${NS}/glm-flash-ui/export` && method === 'POST') {
      state.providerHandoffPending = true
      state.providerHandoffExpires = '2027-01-01T12:00:00Z'
      return route.fulfill({
        status: 200,
        contentType: 'application/yaml',
        body: [
          'apiVersion: agentorca.agentorca.io/v1alpha1',
          'kind: ModelProvider',
          'metadata:',
          '  name: glm-flash-ui',
          `  namespace: ${NS}`,
          'spec:',
          '  protocol: chat',
          `  litellmModel: ${String(state.providerSpec.litellmModel ?? '')}`,
          `  baseURL: ${String(state.providerSpec.baseURL ?? '')}`,
          `  latencyProfile: ${String(state.providerSpec.latencyProfile ?? 'medium')}`,
          '',
        ].join('\n'),
      })
    }

    // Cancel handoff
    if (p === `/api/resources/modelproviders/${NS}/glm-flash-ui/handoff` && method === 'DELETE') {
      state.providerHandoffPending = false
      return json(route, { status: 'cancelled' })
    }

    // GET / PUT UI-owned ModelProvider
    if (p === `/api/resources/modelproviders/${NS}/glm-flash-ui`) {
      if (method === 'GET') {
        return json(route, buildUIProvider())
      }
      if (method === 'PUT') {
        const body = JSON.parse(req.postData() || '{}') as Record<string, unknown>
        state.lastPutBody = body
        const isDryRun = url.searchParams.get('dryRun') === 'true'
        if (isDryRun) {
          return json(route, { valid: true, errors: [], object: body })
        }
        if (state.nextPutMode === '422') {
          state.nextPutMode = 'ok'
          return json(route, {
            error: 'admission webhook rejected ModelProvider',
            errors: ['spec.litellmModel: must use <provider>/<model> format for protocol chat'],
          }, 422)
        }
        if (state.nextPutMode === '403') {
          state.nextPutMode = 'ok'
          return json(route, {
            error: 'this needs the admin role in your tenant',
          }, 403)
        }
        if (state.nextPutMode === '428') {
          state.nextPutMode = 'ok'
          return json(route, {
            error: 'metadata.resourceVersion is required on update',
          }, 428)
        }
        if (state.nextPutMode === '409') {
          state.nextPutMode = 'ok'
          state.providerRV += 3
          state.providerSpec = { ...state.providerSpec, latencyProfile: 'slow' }
          return json(route, {
            error: `ModelProvider ${NS}/glm-flash-ui changed since you read it`,
            currentResourceVersion: String(state.providerRV),
          }, 409)
        }
        state.providerRV += 1
        state.providerSpec = (body.spec ?? state.providerSpec) as Record<string, unknown>
        state.providerLastModBy = 'bob@example.com'
        return json(route, buildUIProvider())
      }
    }

    // GET Git-owned, Unknown-owner, and UI-RBAC-readonly ModelProviders
    if (p === `/api/resources/modelproviders/${NS}/claude-sonnet-git` && method === 'GET') {
      return json(route, buildGitProvider())
    }
    if (p === `/api/resources/modelproviders/${NS}/legacy-unknown` && method === 'GET') {
      return json(route, {
        apiVersion: 'agentorca.agentorca.io/v1alpha1',
        kind: 'ModelProvider',
        metadata: { name: 'legacy-unknown', namespace: NS, resourceVersion: '5' },
        spec: { protocol: 'chat', litellmModel: 'openai/gpt-4o-mini', latencyProfile: 'fast' },
        ownership: { owner: 'unknown', editable: false, handoff: { pending: false } },
      })
    }
    if (p === `/api/resources/modelproviders/${NS}/restricted-ui` && method === 'GET') {
      return json(route, {
        apiVersion: 'agentorca.agentorca.io/v1alpha1',
        kind: 'ModelProvider',
        metadata: { name: 'restricted-ui', namespace: NS, resourceVersion: '6', annotations: { 'agentorca.io/owner': 'ui' } },
        spec: { protocol: 'chat', litellmModel: 'openai/gpt-4o', latencyProfile: 'medium' },
        ownership: { owner: 'ui', editable: false, handoff: { pending: false } },
      })
    }

    // Default safe JSON responses for unrelated shell polling
    if (p.endsWith('/events') || p.includes('stream')) {
      return route.fulfill({ status: 200, contentType: 'text/event-stream', body: '' })
    }
    return json(route, [])
  })
}

export async function runFullResourceEditVerification(page: Page, prefix: string, isMobile: boolean) {
  const consoleErrors: string[] = []
  page.on('pageerror', (err) => consoleErrors.push(err.message))
  page.on('console', (msg) => {
    if (msg.type() === 'error') {
      const text = msg.text()
      // Ignore Chromium's built-in network log for the intentional 403/409/422/428 error tests.
      if (/status of (403|409|422|428)/.test(text)) return
      consoleErrors.push(text)
    }
  })

  await page.addInitScript(() => {
    try { localStorage.setItem('agentorca-theme', 'dark') } catch { /* ignore */ }
  })

  const state = createInitialMockState()
  await installResourceApiMocks(page, state)

  // 1. Open UI-managed ModelProvider detail view
  await page.goto(`/settings/providers/${NS}/glm-flash-ui`)
  await expect(page.getByRole('heading', { name: 'glm-flash-ui' })).toBeVisible()
  await expect(page.getByTestId('resource-ownership-bar')).toBeVisible()
  await expect(page.getByText('UI-managed', { exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Edit' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Export to Git' })).toBeVisible()
  await assertNoHorizontalOverflow(page, `${prefix}-ui-detail`)
  await saveShot(page, `${prefix}-01-ui-managed-detail.png`)

  // 2. Open Edit dialog, verify Form & YAML sync, trigger 422 validation error
  await page.getByRole('button', { name: 'Edit' }).click()
  const dialog = page.getByRole('dialog', { name: /Edit Model Provider: glm-flash-ui/ })
  await expect(dialog).toBeVisible()
  if (isMobile) await assertPhoneInputFontSize(page, `${prefix}-edit-dialog`)
  await assertNoHorizontalOverflow(page, `${prefix}-edit-dialog`)

  const wireInput = dialog.getByLabel(/Wire model override/)
  await wireInput.fill('glm-5-3-flash')
  await dialog.getByLabel('Latency profile').selectOption('medium')
  await saveShot(page, `${prefix}-02-edit-form.png`)

  // Trigger 422 validation error and verify edits stay intact
  state.nextPutMode = '422'
  await dialog.getByRole('button', { name: 'Save changes' }).click()
  await expect(dialog.getByText(/must use <provider>\/<model> format/)).toBeVisible()
  await expect(wireInput).toHaveValue('glm-5-3-flash')
  await saveShot(page, `${prefix}-03-validation-422-error.png`)

  // Trigger 403 Forbidden and 428 Precondition Required error states
  state.nextPutMode = '403'
  await dialog.getByRole('button', { name: 'Save changes' }).click()
  await expect(dialog.getByText(/Permission denied \(HTTP 403\)/)).toBeVisible()
  await saveShot(page, `${prefix}-03b-forbidden-403-error.png`)

  state.nextPutMode = '428'
  await dialog.getByRole('button', { name: 'Save changes' }).click()
  await expect(dialog.getByText(/Version check required before saving/)).toBeVisible()

  // 3. Trigger 409 conflict error, capture screenshot, then click Reload latest
  state.nextPutMode = '409'
  await dialog.getByRole('button', { name: 'Save changes' }).click()
  await expect(dialog.getByText(/This model provider changed since you opened it/)).toBeVisible()
  await expect(dialog.getByRole('button', { name: 'Reload latest' })).toBeVisible()
  await saveShot(page, `${prefix}-04-conflict-409-error.png`)

  await dialog.getByRole('button', { name: 'Reload latest' }).click()
  await expect(dialog.getByText(/Reloaded latest version \(v15\)/)).toBeVisible()

  // 4. Edit cleanly via Form, check YAML tab, then Save successfully
  await dialog.getByLabel('Latency profile').selectOption('fast')
  await dialog.getByLabel(/Wire model override/).fill('glm-5-3-flash')
  await dialog.getByRole('tab', { name: 'YAML' }).click()
  await expect(dialog.getByLabel(/Model Provider manifest/)).toContainText('model: glm-5-3-flash')
  await dialog.getByRole('button', { name: 'Save changes' }).click()

  await expect(dialog).toBeHidden()
  await expect(page.getByText(/Saved changes to glm-flash-ui/)).toBeVisible()
  await expect(page.getByText(/Last modified by bob@example\.com/)).toBeVisible()
  expect((state.lastPutBody?.metadata as Record<string, unknown>)?.resourceVersion).toBe('15')

  // 5. Export to Git (GitOps handoff) -> verify manifest modal -> pending handoff banner -> Cancel handoff
  await page.getByRole('button', { name: 'Export to Git' }).click()
  const exportDialog = page.getByRole('dialog', { name: 'Export to Git' })
  await expect(exportDialog).toBeVisible()
  await expect(exportDialog.getByLabel('Manifest')).toContainText('kind: ModelProvider')
  await assertNoHorizontalOverflow(page, `${prefix}-export-dialog`)
  await saveShot(page, `${prefix}-05-export-handoff-dialog.png`)

  await exportDialog.getByRole('button', { name: 'Done' }).click()
  await expect(page.getByTestId('resource-handoff-banner')).toBeVisible()
  await expect(page.getByText('Being handed over to Git.')).toBeVisible()
  await saveShot(page, `${prefix}-06-handoff-pending-banner.png`)

  await page.getByRole('button', { name: 'Cancel handoff' }).click()
  await expect(page.getByText(/Handoff to Git cancelled/)).toBeVisible()
  await expect(page.getByTestId('resource-handoff-banner')).toHaveCount(0)

  // 6. Navigate to GitOps-owned ModelProvider -> verify read-only indicator & no Edit/Export
  await page.goto(`/settings/providers/${NS}/claude-sonnet-git`)
  await expect(page.getByRole('heading', { name: 'claude-sonnet-git' })).toBeVisible()
  await expect(page.getByTestId('resource-readonly-banner')).toBeVisible()
  await expect(page.getByText(/Managed in Git by Argo CD \(homelab-apps\)/)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Edit' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Export to Git' })).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Copy YAML' })).toBeVisible()
  await assertNoHorizontalOverflow(page, `${prefix}-gitops-readonly`)
  await saveShot(page, `${prefix}-07-gitops-readonly.png`)

  // 7. Ownership matrix: unknown owner & UI-managed RBAC read-only
  await page.goto(`/settings/providers/${NS}/legacy-unknown`)
  await expect(page.getByText(/was not created in this UI and has no GitOps owner annotation/)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Edit' })).toHaveCount(0)
  await assertNoHorizontalOverflow(page, `${prefix}-unknown-readonly`)

  await page.goto(`/settings/providers/${NS}/restricted-ui`)
  await expect(page.getByText('UI-managed · Read-only')).toBeVisible()
  await expect(page.getByText(/requires the tenant admin role/)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Edit' })).toHaveCount(0)
  await assertNoHorizontalOverflow(page, `${prefix}-rbac-readonly`)

  // 8. Surface matrix: AgentDeployment, AgentWorkflow, AgentSchedule
  await page.goto(`/agents/published/${NS}/support-bot`)
  await expect(page.getByTestId('resource-ownership-bar')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Edit' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Export to Git' })).toBeVisible()
  await assertNoHorizontalOverflow(page, `${prefix}-deployment-surface`)

  await page.goto(`/workflows/${NS}/triage-flow`)
  await expect(page.getByTestId('resource-ownership-bar')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Edit' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Export to Git' })).toBeVisible()
  await assertNoHorizontalOverflow(page, `${prefix}-workflow-surface`)

  await page.goto('/operate/schedules')
  await expect(page.getByText('morning-digest')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Edit' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Export to Git' })).toBeVisible()
  await assertNoHorizontalOverflow(page, `${prefix}-schedules-surface`)

  expect(consoleErrors, `${prefix}: unexpected console/page errors`).toEqual([])
}

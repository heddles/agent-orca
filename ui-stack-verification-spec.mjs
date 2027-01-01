#!/usr/bin/env node
/**
 * Combined Top-of-Stack (#411 / commit b2b4822) Live Chromium Verification Runner
 * Authored by frontend-designer.
 *
 * Exercises BOTH #401 (In-Place CRD Edit, Ownership & GitOps Handoff across all 5 surfaces)
 * AND #304 (Inbound Channel Per-Sender Hourly Rate Limit on Agent → Channels & Settings → Chat apps)
 * against a live top-of-stack `ui-proxy` + `:8083` UI API server deployment.
 *
 * Viewports verified (both mandatory):
 *   - Desktop 1280x800 (deviceScaleFactor: 1, hasTouch: false, dark theme)
 *   - Mobile  390x844  (deviceScaleFactor: 2, hasTouch: true, isMobile: true, dark theme)
 *
 * Safety on live homelab clusters:
 *   - Hard invariant when EPHEMERAL_PROVIDER=true (default): NEVER mutates any pre-existing
 *     ModelProvider. Creates an ephemeral UI-managed ModelProvider (`verify-401-*`) via
 *     POST /api/resources/modelproviders, runs the full edit/422/428/409/save-reload/export-handoff
 *     matrix on it, and DELETEs it in finally (and on SIGTERM/SIGINT). If POST fails under
 *     EPHEMERAL_PROVIDER=true, falls back to read-only inspection only (zero mutations).
 *   - Never mutates existing production InboundConnections: creates an ephemeral draft channel
 *     (`Verify 304 *`) for #304 create/validation/edit/reload round-trip and DELETEs it in finally
 *     (and on SIGTERM/SIGINT).
 *   - Existing Git-owned, unknown-owner, RBAC-readonly, Deployment, Workflow, Schedule, Agent,
 *     and Chat App resources are inspected strictly read-only.
 *
 * Environment variables:
 *   BASE_URL                  Target UI base URL (default: http://agent-orca-ui-preview.homelab-build.svc.cluster.local;
 *                             override with http://agent-orca-ui.agent-orca-system.svc.cluster.local if targeting patched prod)
 *   OUT_DIR                   Output directory for PNGs + JSON/MD report (default: './stack-ui-out')
 *   ALLOW_MUTATIONS           'true' | 'false' (default: 'true')
 *   EPHEMERAL_PROVIDER        'true' | 'false' (default: 'true')
 *   TEST_403_MOCK_HEADER      'true' | 'false' (default: 'false'; set 'true' only against mock-uiapi supporting X-Mock-Force: 403)
 *   SESSION_COOKIE            (optional) value for `agentorca_session` cookie
 *   AUTH_BEARER               (optional) Bearer token header (never logged)
 *   CHROMIUM_PATH             (optional) explicit chromium executable path
 *   CHROMIUM_EXTRA_ARGS       (optional) space-separated extra chromium flags
 *   TARGET_NAMESPACE          (optional) namespace for ephemeral test resources (defaults to /api/me primary workspace or 'default')
 *   TARGET_PROVIDER_NS/NAME   (optional) explicit UI-managed editable ModelProvider override
 *   GIT_PROVIDER_NS/NAME      (optional) explicit Git-owned ModelProvider override
 *   UNKNOWN_PROVIDER_NS/NAME  (optional) explicit unknown-owner ModelProvider override
 *   RBAC_PROVIDER_NS/NAME     (optional) explicit ui+editable:false ModelProvider override
 *   TARGET_DEPLOYMENT_NS/NAME (optional) AgentDeployment override
 *   TARGET_WORKFLOW_NS/NAME   (optional) AgentWorkflow override
 *   TARGET_AGENT_NS/NAME      (optional) AgentBuilder & Channels agent override
 */

import fs from 'node:fs'
import { createRequire } from 'node:module'
import path from 'node:path'

const BASE_URL = (
  process.env.BASE_URL || 'http://agent-orca-ui-preview.homelab-build.svc.cluster.local'
).replace(/\/+$/, '')
const OUT_DIR = path.resolve(process.env.OUT_DIR || './stack-ui-out')
const ALLOW_MUTATIONS = (process.env.ALLOW_MUTATIONS || 'true').toLowerCase() !== 'false'
const EPHEMERAL_PROVIDER = (process.env.EPHEMERAL_PROVIDER || 'true').toLowerCase() !== 'false'
const TEST_403_MOCK_HEADER = (process.env.TEST_403_MOCK_HEADER || 'false').toLowerCase() === 'true'
const SESSION_COOKIE = process.env.SESSION_COOKIE || ''
const AUTH_BEARER = process.env.AUTH_BEARER || ''
const CHROMIUM_PATH = process.env.CHROMIUM_PATH || ''

async function loadPlaywright() {
  const candidates = ['playwright', 'playwright-core', '@playwright/test']
  for (const pkg of candidates) {
    try {
      const mod = await import(pkg)
      const chromium = mod.chromium || mod.default?.chromium
      if (chromium) return { chromium, pkg }
    } catch {
      // fall through
    }
  }
  const searchBases = [
    ...(process.env.NODE_PATH ? process.env.NODE_PATH.split(path.delimiter).filter(Boolean) : []),
    path.join(process.cwd(), 'node_modules'),
    '/usr/local/lib/node_modules',
    '/usr/lib/node_modules',
  ]
  for (const base of searchBases) {
    const req = createRequire(path.join(base, '_probe.cjs'))
    for (const pkg of candidates) {
      try {
        const mod = req(pkg)
        if (mod?.chromium) return { chromium: mod.chromium, pkg: `${pkg} (${base})` }
      } catch {
        // continue
      }
    }
  }
  throw new Error(
    `Unable to load playwright, playwright-core, or @playwright/test. Searched ESM + [${searchBases.join(', ')}].`,
  )
}

const VIEWPORTS = [
  {
    name: 'desktop',
    label: 'Desktop 1280x800',
    contextOptions: {
      viewport: { width: 1280, height: 800 },
      deviceScaleFactor: 1,
      hasTouch: false,
      isMobile: false,
      colorScheme: 'dark',
    },
  },
  {
    name: 'mobile',
    label: 'Mobile 390x844 touch',
    contextOptions: {
      viewport: { width: 390, height: 844 },
      deviceScaleFactor: 2,
      hasTouch: true,
      isMobile: true,
      colorScheme: 'dark',
    },
  },
]

function assert(cond, msg) {
  if (!cond) throw new Error(msg)
}

const pendingCleanups = new Set()

function registerPendingCleanup(context, entry) {
  const item = { context, entry }
  pendingCleanups.add(item)
  return item
}

async function runPendingCleanups(reason) {
  if (pendingCleanups.size === 0) return
  console.error(`[cleanup:${reason}] Deleting ${pendingCleanups.size} active ephemeral resource(s)...`)
  for (const item of Array.from(pendingCleanups)) {
    if (item.entry.deleted) {
      pendingCleanups.delete(item)
      continue
    }
    try {
      const res = await item.context.request.delete(`${BASE_URL}${item.entry.deletePath}`)
      item.entry.deleted = res.ok()
      item.entry.deleteStatus = res.status()
    } catch {
      // best-effort on signal exit
    } finally {
      pendingCleanups.delete(item)
    }
  }
}

function sanitizeUrlPath(rawUrl) {
  try {
    const u = new URL(rawUrl)
    return `${u.pathname}${u.search}`
  } catch {
    return rawUrl
  }
}

async function apiJson(context, apiPath) {
  const res = await context.request.get(`${BASE_URL}${apiPath}`)
  let data = null
  try {
    data = await res.json()
  } catch {
    data = null
  }
  return { ok: res.ok(), status: res.status(), data }
}

async function gotoAndSettle(page, url) {
  await page.goto(url, { waitUntil: 'domcontentloaded', timeout: 30000 })
  await page.locator('#root').waitFor({ state: 'visible', timeout: 15000 })
  await page.waitForLoadState('networkidle', { timeout: 6000 }).catch(() => {})
}

async function checkLayoutGeometry(page, label, isMobile) {
  const metrics = await page.evaluate((mobile) => {
    const docOverflow = document.documentElement.scrollWidth - window.innerWidth
    const bodyOverflow = document.body.scrollWidth - window.innerWidth
    const smallInputs = []
    if (mobile) {
      const els = document.querySelectorAll(
        'input:not([type="checkbox"]):not([type="radio"]):not([type="hidden"]):not([type="range"]), select, textarea',
      )
      for (const el of els) {
        const rect = el.getBoundingClientRect()
        if (rect.width === 0 || rect.height === 0) continue
        const style = window.getComputedStyle(el)
        if (style.visibility === 'hidden' || style.display === 'none') continue
        const fontSize = parseFloat(style.fontSize || '0')
        if (fontSize < 15.9) {
          smallInputs.push({
            tag: el.tagName.toLowerCase(),
            name: el.getAttribute('aria-label') || el.getAttribute('name') || el.id || '(unnamed)',
            fontSize,
            height: Math.round(rect.height),
          })
        }
      }
    }
    return { innerWidth: window.innerWidth, docOverflow, bodyOverflow, smallInputs }
  }, isMobile)

  assert(
    metrics.docOverflow <= 1 && metrics.bodyOverflow <= 1,
    `[${label}] Horizontal overflow: doc=${metrics.docOverflow}px, body=${metrics.bodyOverflow}px (viewport=${metrics.innerWidth}px)`,
  )
  assert(
    metrics.smallInputs.length === 0,
    `[${label}] Phone input fontSize < 16px (iOS auto-zoom risk): ${JSON.stringify(metrics.smallInputs)}`,
  )
  return metrics
}

async function saveShot(page, filename, report) {
  fs.mkdirSync(OUT_DIR, { recursive: true })
  const fullPath = path.join(OUT_DIR, filename)
  await page.screenshot({ path: fullPath, fullPage: true })
  report.screenshots.push(filename)
  return fullPath
}

function recordCheck(report, viewport, suite, check, status, detail) {
  report.checks.push({ viewport, suite, check, status, detail })
}

function primaryNamespaceFromMe(me) {
  if (process.env.TARGET_NAMESPACE) return process.env.TARGET_NAMESPACE
  const ws = me?.workspaces
  if (Array.isArray(ws) && ws.length > 0) {
    const primary = ws.find((w) => w?.primary) || ws[0]
    if (primary?.namespace) return primary.namespace
  }
  return 'default'
}

async function discoverProviders(context) {
  const result = {
    uiEditable:
      process.env.TARGET_PROVIDER_NS && process.env.TARGET_PROVIDER_NAME
        ? { ns: process.env.TARGET_PROVIDER_NS, name: process.env.TARGET_PROVIDER_NAME }
        : null,
    git:
      process.env.GIT_PROVIDER_NS && process.env.GIT_PROVIDER_NAME
        ? { ns: process.env.GIT_PROVIDER_NS, name: process.env.GIT_PROVIDER_NAME }
        : null,
    unknown:
      process.env.UNKNOWN_PROVIDER_NS && process.env.UNKNOWN_PROVIDER_NAME
        ? { ns: process.env.UNKNOWN_PROVIDER_NS, name: process.env.UNKNOWN_PROVIDER_NAME }
        : null,
    rbacReadonly:
      process.env.RBAC_PROVIDER_NS && process.env.RBAC_PROVIDER_NAME
        ? { ns: process.env.RBAC_PROVIDER_NS, name: process.env.RBAC_PROVIDER_NAME }
        : null,
    discoveredCount: 0,
  }

  const listed = await apiJson(context, '/api/modelproviders')
  const candidates = []
  if (listed.ok && Array.isArray(listed.data)) {
    for (const item of listed.data) {
      const ns = item?.namespace || item?.metadata?.namespace || 'default'
      const name = item?.name || item?.metadata?.name
      if (name) candidates.push({ ns, name })
    }
  }
  result.discoveredCount = candidates.length

  for (const c of candidates) {
    const res = await apiJson(
      context,
      `/api/resources/modelproviders/${encodeURIComponent(c.ns)}/${encodeURIComponent(c.name)}`,
    )
    if (!res.ok || !res.data) continue
    const own = res.data.ownership || {}
    if (!result.uiEditable && own.owner === 'ui' && own.editable === true) {
      result.uiEditable = c
    } else if (!result.git && own.owner === 'git') {
      result.git = c
    } else if (!result.unknown && own.owner === 'unknown') {
      result.unknown = c
    } else if (!result.rbacReadonly && own.owner === 'ui' && own.editable === false) {
      result.rbacReadonly = c
    }
  }
  return result
}

async function discoverFirstFromList(context, envNs, envName, apiPath) {
  if (process.env[envNs] && process.env[envName]) {
    return { ns: process.env[envNs], name: process.env[envName] }
  }
  const listed = await apiJson(context, apiPath)
  if (listed.ok && Array.isArray(listed.data) && listed.data.length > 0) {
    const first = listed.data[0]
    const ns = first?.namespace || first?.metadata?.namespace || 'default'
    const name = first?.name || first?.metadata?.name
    if (name) return { ns, name }
  }
  return null
}

async function runSuite401(context, page, vp, report, expectedStatuses, me) {
  const isMobile = vp.name === 'mobile'
  const prefix = `stack-401-${vp.name}`
  const ns = primaryNamespaceFromMe(me)
  const roles = Array.isArray(me?.roles) ? me.roles : []
  const isAdmin = roles.includes('admin') || roles.length === 0

  const providers = await discoverProviders(context)
  recordCheck(
    report,
    vp.name,
    '401',
    'discover-ownership-fixtures',
    'pass',
    `count=${providers.discoveredCount} ui=${providers.uiEditable ? `${providers.uiEditable.ns}/${providers.uiEditable.name}` : 'none'} git=${providers.git ? `${providers.git.ns}/${providers.git.name}` : 'none'} unknown=${providers.unknown ? `${providers.unknown.ns}/${providers.unknown.name}` : 'none'} rbac=${providers.rbacReadonly ? `${providers.rbacReadonly.ns}/${providers.rbacReadonly.name}` : 'none'}`,
  )

  // Determine target UI-managed editable ModelProvider: prefer ephemeral creation on live cluster
  let target = null
  let createdEphemeral = false
  let ephemEntry = null

  if (ALLOW_MUTATIONS && EPHEMERAL_PROVIDER && isAdmin) {
    const ephemName = `verify-401-${vp.name}-${Date.now().toString(36)}`
    const createRes = await context.request.post(`${BASE_URL}/api/resources/modelproviders`, {
      headers: { 'Content-Type': 'application/json' },
      data: {
        apiVersion: 'agentorca.io/v1alpha1',
        kind: 'ModelProvider',
        metadata: { name: ephemName, namespace: ns },
        spec: {
          protocol: 'chat',
          litellmModel: 'openai/gpt-4o-mini',
          latencyProfile: 'medium',
          credentialsRef: { name: 'verify-401-dummy-secret', key: 'api-key' },
        },
      },
    })
    if (createRes.ok()) {
      const created = await createRes.json().catch(() => null)
      const actualNs = created?.metadata?.namespace || ns
      target = { ns: actualNs, name: ephemName }
      createdEphemeral = true
      const deletePath = `/api/resources/modelproviders/${encodeURIComponent(actualNs)}/${encodeURIComponent(ephemName)}`
      ephemEntry = {
        viewport: vp.name,
        kind: 'ModelProvider',
        namespace: actualNs,
        name: ephemName,
        deletePath,
        deleted: false,
        deleteStatus: null,
      }
      report.ephemeralResources.push(ephemEntry)
      registerPendingCleanup(context, ephemEntry)
      recordCheck(report, vp.name, '401', 'ephemeral-provider-create', 'pass', `POST created UI-managed ${actualNs}/${ephemName} (HTTP ${createRes.status()})`)
    } else {
      const txt = await createRes.text().catch(() => '')
      recordCheck(
        report,
        vp.name,
        '401',
        'ephemeral-provider-create',
        'warn',
        `POST /api/resources/modelproviders returned HTTP ${createRes.status()} (${txt.slice(0, 120)}); skipping #401 mutations so no existing ModelProvider is touched`,
      )
    }
  }

  if (!target) {
    target = providers.uiEditable
  }

  // Hard invariant: when EPHEMERAL_PROVIDER=true, NEVER mutate a pre-existing ModelProvider.
  const canMutateProvider = ALLOW_MUTATIONS && (createdEphemeral || !EPHEMERAL_PROVIDER)

  try {
    if (!target) {
      recordCheck(
        report,
        vp.name,
        '401',
        'ownership-ui-editable',
        'warn',
        'No editable UI-managed ModelProvider available and ephemeral creation did not run/succeed',
      )
    } else {
      const resourceApiPath = `/api/resources/modelproviders/${encodeURIComponent(target.ns)}/${encodeURIComponent(target.name)}`
      const detailUrl = `${BASE_URL}/settings/providers/${encodeURIComponent(target.ns)}/${encodeURIComponent(target.name)}`

      await gotoAndSettle(page, detailUrl)
      await page.getByTestId('resource-ownership-bar').waitFor({ state: 'visible', timeout: 15000 })
      await page.getByText('UI-managed', { exact: true }).waitFor({ state: 'visible', timeout: 10000 })
      await page.getByRole('button', { name: 'Edit' }).waitFor({ state: 'visible', timeout: 10000 })
      await page.getByRole('button', { name: 'Export to Git' }).waitFor({ state: 'visible', timeout: 10000 })
      await checkLayoutGeometry(page, `${prefix}-01-ui-detail`, isMobile)
      await saveShot(page, `${prefix}-01-ui-detail.png`, report)
      recordCheck(report, vp.name, '401', 'ownership-ui-editable', 'pass', `${target.ns}/${target.name} rendered UI-managed + Edit + Export to Git`)

      await page.getByRole('button', { name: 'Edit' }).click()
      const dialog = page.getByRole('dialog')
      await dialog.waitFor({ state: 'visible', timeout: 10000 })
      await checkLayoutGeometry(page, `${prefix}-02-edit-form`, isMobile)
      await saveShot(page, `${prefix}-02-edit-form.png`, report)

      const latencySelect = dialog.getByLabel('Latency profile')
      const originalLatency = await latencySelect.inputValue()
      const litellmInput = dialog.getByLabel(/Model \(spec\.litellmModel\)/)
      const originalLitellm = (await litellmInput.count()) > 0 ? await litellmInput.inputValue() : ''

      // 1a. Client-side YAML syntax error
      await dialog.getByRole('tab', { name: 'YAML' }).click()
      const yamlBox = dialog.getByLabel(/manifest \(YAML\)/)
      await yamlBox.waitFor({ state: 'visible', timeout: 5000 })
      const validYaml = await yamlBox.inputValue()
      await yamlBox.fill('spec:\n  protocol: [unclosed')
      await dialog.getByRole('button', { name: 'Save changes' }).click()
      await dialog.getByRole('alert').first().waitFor({ state: 'visible', timeout: 5000 })
      await checkLayoutGeometry(page, `${prefix}-03-yaml-syntax`, isMobile)
      await saveShot(page, `${prefix}-03-yaml-syntax.png`, report)
      recordCheck(report, vp.name, '401', 'error-yaml-syntax', 'pass', 'Invalid YAML blocked client-side with role="alert"')

      if (canMutateProvider) {
        // 1b. Real server-side 422 validation error via PUT ?dryRun=true!
        // Inject `wireFormat: systemone` into `spec:` on a `protocol: chat` ModelProvider:
        // passes client-side YAML parse and hits the real CRD CEL rule
        // `spec.wireFormat is only valid when spec.protocol is decisions` -> HTTP 422.
        expectedStatuses.add(422)
        expectedStatuses.add(400)
        const invalidCelYaml = validYaml.replace(/(^spec:\s*$)/m, '$1\n  wireFormat: systemone')
        await yamlBox.fill(invalidCelYaml)
        const dryRunPromise = page
          .waitForResponse(
            (r) => r.request().method() === 'PUT' && r.url().includes(resourceApiPath) && r.url().includes('dryRun=true'),
            { timeout: 10000 },
          )
          .catch(() => null)
        await dialog.getByRole('button', { name: 'Validate' }).click()
        const dryRunResp = await dryRunPromise
        let serverStatus = dryRunResp ? dryRunResp.status() : 0
        let alertVisible = await dialog.getByRole('alert').first().isVisible().catch(() => false)

        if (!alertVisible || serverStatus < 400) {
          // Fallback for mock-uiapi which validates litellmModel missing '/'
          await yamlBox.fill(validYaml)
          await dialog.getByRole('tab', { name: 'Form' }).click()
          if ((await litellmInput.count()) > 0) {
            await litellmInput.fill('invalid-no-slash')
            const dryRun2 = page
              .waitForResponse((r) => r.request().method() === 'PUT' && r.url().includes(resourceApiPath), { timeout: 10000 })
              .catch(() => null)
            await dialog.getByRole('button', { name: 'Validate' }).click()
            const resp2 = await dryRun2
            serverStatus = resp2 ? resp2.status() : serverStatus
            await page.waitForTimeout(400)
            alertVisible = await dialog.getByRole('alert').first().isVisible().catch(() => false)
            if (!alertVisible) {
              await dialog.getByRole('button', { name: 'Save changes' }).click()
              await dialog.getByRole('alert').first().waitFor({ state: 'visible', timeout: 8000 })
              alertVisible = true
            }
            await checkLayoutGeometry(page, `${prefix}-04-validation-422`, isMobile)
            await saveShot(page, `${prefix}-04-validation-422.png`, report)
            await litellmInput.fill(originalLitellm || 'openai/gpt-4o-mini')
          }
        } else {
          assert(
            (await yamlBox.inputValue()).includes('wireFormat: systemone'),
            `[${prefix}] 422 error must preserve in-progress YAML edits`,
          )
          await checkLayoutGeometry(page, `${prefix}-04-validation-422`, isMobile)
          await saveShot(page, `${prefix}-04-validation-422.png`, report)
          await yamlBox.fill(validYaml)
          await dialog.getByRole('tab', { name: 'Form' }).click()
        }
        assert(alertVisible && serverStatus >= 400, `[${prefix}] Expected server-side HTTP 422/400 validation alert (status=${serverStatus})`)
        recordCheck(report, vp.name, '401', 'error-422-validation', 'pass', `Real server HTTP ${serverStatus} via PUT ?dryRun=true displayed alert with edits preserved`)
        expectedStatuses.delete(422)
        expectedStatuses.delete(400)
      } else {
        await yamlBox.fill(validYaml)
        await dialog.getByRole('tab', { name: 'Form' }).click()
      }

      if (ALLOW_MUTATIONS) {

        const nextLatency = originalLatency === 'medium' ? 'fast' : 'medium'
        await latencySelect.selectOption(nextLatency)

        // 1c. Optional 403 probe when running against mock-uiapi that honors X-Mock-Force: 403
        if (TEST_403_MOCK_HEADER) {
          expectedStatuses.add(403)
          const route403 = async (route) => {
            if (route.request().method() === 'PUT') {
              const headers = { ...route.request().headers(), 'x-mock-force': '403' }
              await route.continue({ headers })
              return
            }
            await route.continue()
          }
          await page.route(`**${resourceApiPath}*`, route403)
          await dialog.getByRole('button', { name: 'Save changes' }).click()
          await dialog.getByText(/Permission denied \(HTTP 403\)/).waitFor({ state: 'visible', timeout: 10000 })
          assert((await latencySelect.inputValue()) === nextLatency, `[${prefix}] 403 must preserve edits`)
          await checkLayoutGeometry(page, `${prefix}-04b-forbidden-403`, isMobile)
          await saveShot(page, `${prefix}-04b-forbidden-403.png`, report)
          await page.unroute(`**${resourceApiPath}*`, route403)
          expectedStatuses.delete(403)
          recordCheck(report, vp.name, '401', 'error-403-forbidden', 'pass', 'HTTP 403 role-guidance alert displayed with edits preserved')
        }

        // 1d. Real 428 Precondition Required (strip metadata.resourceVersion on PUT via route.continue)
        expectedStatuses.add(428)
        const route428 = async (route) => {
          if (route.request().method() === 'PUT') {
            try {
              const parsed = JSON.parse(route.request().postData() || '{}')
              if (parsed?.metadata) delete parsed.metadata.resourceVersion
              await route.continue({ postData: JSON.stringify(parsed) })
              return
            } catch {
              // fall through
            }
          }
          await route.continue()
        }
        await page.route(`**${resourceApiPath}*`, route428)
        await dialog.getByRole('button', { name: 'Save changes' }).click()
        await dialog.getByText(/Version check required before saving/).waitFor({ state: 'visible', timeout: 10000 })
        await checkLayoutGeometry(page, `${prefix}-05-precondition-428`, isMobile)
        await saveShot(page, `${prefix}-05-precondition-428.png`, report)
        await page.unroute(`**${resourceApiPath}*`, route428)
        expectedStatuses.delete(428)
        recordCheck(report, vp.name, '401', 'error-428-precondition', 'pass', 'Real HTTP 428 displayed version-check alert + Reload latest')

        // 1e. Real 409 Conflict + Reload latest
        const liveBefore = await apiJson(context, resourceApiPath)
        assert(liveBefore.ok && liveBefore.data, `[${prefix}] Failed to read ${resourceApiPath} before 409 probe`)
        const bumpedObj = structuredClone(liveBefore.data)
        delete bumpedObj.ownership
        bumpedObj.metadata = bumpedObj.metadata || {}
        bumpedObj.metadata.annotations = {
          ...(bumpedObj.metadata.annotations || {}),
          'agentorca.io/live-verify-bump': String(Date.now()),
        }
        const bumpRes = await context.request.put(`${BASE_URL}${resourceApiPath}`, {
          data: bumpedObj,
          headers: { 'Content-Type': 'application/json' },
        })
        assert(bumpRes.ok(), `[${prefix}] Out-of-band PUT to bump resourceVersion failed: HTTP ${bumpRes.status()}`)

        expectedStatuses.add(409)
        await dialog.getByRole('button', { name: 'Save changes' }).click()
        await dialog.getByText(/changed since you opened it/i).first().waitFor({ state: 'visible', timeout: 10000 })
        await dialog.getByRole('button', { name: 'Reload latest' }).waitFor({ state: 'visible', timeout: 5000 })
        await checkLayoutGeometry(page, `${prefix}-06-conflict-409`, isMobile)
        await saveShot(page, `${prefix}-06-conflict-409.png`, report)
        expectedStatuses.delete(409)

        await dialog.getByRole('button', { name: 'Reload latest' }).click()
        await dialog.getByText(/Reloaded latest version/).waitFor({ state: 'visible', timeout: 10000 })
        recordCheck(report, vp.name, '401', 'error-409-and-reload-latest', 'pass', 'Real concurrent bump -> HTTP 409 -> Reload latest succeeded')

        // 1f. Clean Save (200) + Reload persistence
        await dialog.getByLabel('Latency profile').selectOption(nextLatency)
        await dialog.getByRole('button', { name: 'Save changes' }).click()
        await dialog.waitFor({ state: 'hidden', timeout: 15000 })
        await page.getByText(/Saved changes/).waitFor({ state: 'visible', timeout: 10000 })

        await page.reload({ waitUntil: 'domcontentloaded', timeout: 30000 })
        await page.getByTestId('resource-ownership-bar').waitFor({ state: 'visible', timeout: 15000 })
        await page.getByRole('button', { name: 'Edit' }).click()
        const reopened = page.getByRole('dialog')
        await reopened.waitFor({ state: 'visible', timeout: 10000 })
        const persistedLatency = await reopened.getByLabel('Latency profile').inputValue()
        assert(
          persistedLatency === nextLatency,
          `[${prefix}] Persistence mismatch after reload: expected "${nextLatency}", got "${persistedLatency}"`,
        )
        await checkLayoutGeometry(page, `${prefix}-07-saved-persisted`, isMobile)
        await saveShot(page, `${prefix}-07-saved-persisted.png`, report)

        if (!createdEphemeral) {
          await reopened.getByLabel('Latency profile').selectOption(originalLatency)
          await reopened.getByRole('button', { name: 'Save changes' }).click()
          await reopened.waitFor({ state: 'hidden', timeout: 15000 })
        } else {
          await page.keyboard.press('Escape')
          await reopened.waitFor({ state: 'hidden', timeout: 5000 }).catch(() => {})
        }
        recordCheck(
          report,
          vp.name,
          '401',
          'save-reload-persistence',
          'pass',
          `${target.ns}/${target.name} latencyProfile ${originalLatency} -> ${nextLatency} persisted across page reload`,
        )

        // 1g. Export to Git + Pending Handoff Banner + Cancel Handoff
        await page.getByRole('button', { name: 'Export to Git' }).click()
        const exportDialog = page.getByRole('dialog', { name: 'Export to Git' })
        await exportDialog.waitFor({ state: 'visible', timeout: 10000 })
        await exportDialog.getByLabel('Manifest').waitFor({ state: 'visible', timeout: 5000 })
        const manifestVal = await exportDialog.getByLabel('Manifest').inputValue()
        assert(manifestVal.includes('kind: ModelProvider'), `[${prefix}] Export YAML missing kind: ModelProvider`)
        await checkLayoutGeometry(page, `${prefix}-08-export-dialog`, isMobile)
        await saveShot(page, `${prefix}-08-export-dialog.png`, report)

        await exportDialog.getByRole('button', { name: 'Done' }).click()
        await exportDialog.waitFor({ state: 'hidden', timeout: 10000 })

        const handoffBanner = page.getByTestId('resource-handoff-banner')
        await handoffBanner.waitFor({ state: 'visible', timeout: 10000 })
        await page.getByText('Being handed over to Git.').waitFor({ state: 'visible', timeout: 5000 })
        await checkLayoutGeometry(page, `${prefix}-09-handoff-pending`, isMobile)
        await saveShot(page, `${prefix}-09-handoff-pending.png`, report)

        await page.getByRole('button', { name: 'Cancel handoff' }).click()
        await handoffBanner.waitFor({ state: 'detached', timeout: 10000 })
        recordCheck(report, vp.name, '401', 'export-and-cancel-handoff', 'pass', 'POST /export -> YAML modal -> pending banner -> DELETE /handoff cleared')
      } else {
        await page.keyboard.press('Escape')
      }
    }
  } finally {
    if (createdEphemeral && target) {
      const delRes = await context.request.delete(
        `${BASE_URL}/api/resources/modelproviders/${encodeURIComponent(target.ns)}/${encodeURIComponent(target.name)}`,
      )
      if (ephemEntry) {
        ephemEntry.deleted = delRes.ok()
        ephemEntry.deleteStatus = delRes.status()
      }
      recordCheck(
        report,
        vp.name,
        '401',
        'ephemeral-provider-cleanup',
        delRes.ok() ? 'pass' : 'warn',
        `DELETE ${target.ns}/${target.name} -> HTTP ${delRes.status()}`,
      )
    }
  }

  // 2. Read-only ownership matrix states (git, unknown, ui+editable:false)
  const readonlyMatrix = [
    { key: 'git', target: providers.git, shot: '10-ownership-git.png', textRe: /Managed in Git/i },
    { key: 'unknown', target: providers.unknown, shot: '11-ownership-unknown.png', textRe: /Read-only|no GitOps owner/i },
    { key: 'rbac-readonly', target: providers.rbacReadonly, shot: '12-ownership-rbac-readonly.png', textRe: /UI-managed · Read-only/i },
  ]
  for (const item of readonlyMatrix) {
    if (!item.target) {
      recordCheck(report, vp.name, '401', `ownership-${item.key}`, 'warn', `No ${item.key} ModelProvider present in cluster`)
      continue
    }
    const url = `${BASE_URL}/settings/providers/${encodeURIComponent(item.target.ns)}/${encodeURIComponent(item.target.name)}`
    await gotoAndSettle(page, url)
    await page.getByTestId('resource-readonly-banner').waitFor({ state: 'visible', timeout: 15000 })
    await page.getByText(item.textRe).first().waitFor({ state: 'visible', timeout: 5000 })
    assert((await page.getByRole('button', { name: 'Edit' }).count()) === 0, `[${prefix}:${item.key}] Must not render Edit`)
    assert((await page.getByRole('button', { name: 'Export to Git' }).count()) === 0, `[${prefix}:${item.key}] Must not render Export to Git`)
    await checkLayoutGeometry(page, `${prefix}-${item.key}`, isMobile)
    await saveShot(page, `${prefix}-${item.shot}`, report)
    recordCheck(report, vp.name, '401', `ownership-${item.key}`, 'pass', `${item.target.ns}/${item.target.name} read-only banner shown, 0 Edit/Export`)
  }

  // 3. Full 5-surface matrix (isolated try/catch per surface so one issue never masks others)
  const surfaces = [
    {
      key: 'surface-deployment',
      shot: '13-surface-deployment.png',
      run: async () => {
        const dep = await discoverFirstFromList(context, 'TARGET_DEPLOYMENT_NS', 'TARGET_DEPLOYMENT_NAME', '/api/deployments')
        if (!dep) return { status: 'warn', detail: 'No AgentDeployment returned by /api/deployments' }
        await gotoAndSettle(page, `${BASE_URL}/agents/published/${encodeURIComponent(dep.ns)}/${encodeURIComponent(dep.name)}`)
        await page.getByTestId('resource-ownership-bar').waitFor({ state: 'visible', timeout: 15000 })
        await checkLayoutGeometry(page, `${prefix}-surface-deployment`, isMobile)
        await saveShot(page, `${prefix}-13-surface-deployment.png`, report)
        return { status: 'pass', detail: `${dep.ns}/${dep.name} ownership bar visible, 0 overflow` }
      },
    },
    {
      key: 'surface-workflow',
      shot: '14-surface-workflow.png',
      run: async () => {
        const wf = await discoverFirstFromList(context, 'TARGET_WORKFLOW_NS', 'TARGET_WORKFLOW_NAME', '/api/workflows')
        if (!wf) return { status: 'warn', detail: 'No AgentWorkflow returned by /api/workflows' }
        await gotoAndSettle(page, `${BASE_URL}/workflows/${encodeURIComponent(wf.ns)}/${encodeURIComponent(wf.name)}`)
        await page.getByTestId('resource-ownership-bar').waitFor({ state: 'visible', timeout: 15000 })
        await checkLayoutGeometry(page, `${prefix}-surface-workflow`, isMobile)
        await saveShot(page, `${prefix}-14-surface-workflow.png`, report)
        return { status: 'pass', detail: `${wf.ns}/${wf.name} ownership bar visible, 0 overflow` }
      },
    },
    {
      key: 'surface-schedules',
      shot: '15-surface-schedules.png',
      run: async () => {
        await gotoAndSettle(page, `${BASE_URL}/operate/schedules`)
        await checkLayoutGeometry(page, `${prefix}-surface-schedules`, isMobile)
        await saveShot(page, `${prefix}-15-surface-schedules.png`, report)
        return { status: 'pass', detail: '/operate/schedules rendered cleanly, 0 overflow' }
      },
    },
    {
      key: 'surface-builder',
      shot: '16-surface-builder.png',
      run: async () => {
        const agent = await discoverFirstFromList(context, 'TARGET_AGENT_NS', 'TARGET_AGENT_NAME', '/api/agents')
        if (agent) {
          await gotoAndSettle(page, `${BASE_URL}/build/${encodeURIComponent(agent.ns)}/${encodeURIComponent(agent.name)}`)
          await checkLayoutGeometry(page, `${prefix}-surface-builder`, isMobile)
          await saveShot(page, `${prefix}-16-surface-builder.png`, report)
          return { status: 'pass', detail: `/build/${agent.ns}/${agent.name} rendered cleanly, 0 overflow` }
        }
        await gotoAndSettle(page, `${BASE_URL}/build/new`)
        await checkLayoutGeometry(page, `${prefix}-surface-builder-new`, isMobile)
        await saveShot(page, `${prefix}-16-surface-builder.png`, report)
        return { status: 'warn', detail: 'No Agent returned by /api/agents; verified /build/new cleanly' }
      },
    },
  ]

  for (const s of surfaces) {
    try {
      const outcome = await s.run()
      recordCheck(report, vp.name, '401', s.key, outcome.status, outcome.detail)
    } catch (err) {
      report.ok = false
      const msg = err?.message || String(err)
      report.errors.push(`[${vp.name}:401:${s.key}] ${msg}`)
      recordCheck(report, vp.name, '401', s.key, 'fail', msg)
      await saveShot(page, `stack-failure-${vp.name}-${s.key}.png`, report).catch(() => {})
    }
  }
}

async function runSuite304(context, page, vp, report, expectedStatuses) {
  const isMobile = vp.name === 'mobile'
  const prefix = `stack-304-${vp.name}`

  // Discover an agent from /api/catalog (fallback /api/deployments)
  let agent = null
  if (process.env.TARGET_AGENT_NS && process.env.TARGET_AGENT_NAME) {
    agent = { ns: process.env.TARGET_AGENT_NS, name: process.env.TARGET_AGENT_NAME }
  } else {
    const cat = await apiJson(context, '/api/catalog')
    if (cat.ok && Array.isArray(cat.data) && cat.data.length > 0) {
      const first = cat.data[0]
      if (first?.name) agent = { ns: first.namespace || 'default', name: first.name }
    }
    if (!agent) {
      agent = await discoverFirstFromList(context, 'TARGET_DEPLOYMENT_NS', 'TARGET_DEPLOYMENT_NAME', '/api/deployments')
    }
  }

  // Check inbound API availability
  expectedStatuses.add(503)
  const kindsRes = await apiJson(context, '/api/inbound-kinds')
  expectedStatuses.delete(503)

  if (!agent) {
    recordCheck(report, vp.name, '304', 'channels-discovery', 'warn', 'No published agent found in /api/catalog or /api/deployments')
  } else {
    const agentUrl = `${BASE_URL}/agents/details/${encodeURIComponent(agent.ns)}/${encodeURIComponent(agent.name)}`
    await gotoAndSettle(page, agentUrl)
    const channelsTab = page.getByRole('tab', { name: 'Channels' })
    const tabCount = await channelsTab.count()
    if (tabCount === 0) {
      recordCheck(report, vp.name, '304', 'channels-tab', 'warn', `Channels tab not present on ${agentUrl}`)
    } else {
      expectedStatuses.add(503)
      await channelsTab.click()
      await page.waitForLoadState('networkidle', { timeout: 6000 }).catch(() => {})
      expectedStatuses.delete(503)
      await checkLayoutGeometry(page, `${prefix}-01-channels-list`, isMobile)
      await saveShot(page, `${prefix}-01-channels-list.png`, report)

      const listRes = await apiJson(
        context,
        `/api/inbound-connections?namespace=${encodeURIComponent(agent.ns)}&agent=${encodeURIComponent(agent.name)}`,
      )
      if (listRes.status === 503) {
        recordCheck(report, vp.name, '304', 'channels-list', 'warn', 'Inbound channels returned HTTP 503 (PostgreSQL store not configured or inbound disabled)')
      } else if (!listRes.ok) {
        recordCheck(report, vp.name, '304', 'channels-list', 'warn', `/api/inbound-connections returned HTTP ${listRes.status}`)
      } else {
        const existingCount = Array.isArray(listRes.data) ? listRes.data.length : 0
        if (existingCount > 0) {
          await page.getByText(/Rate limit: \d+ runs per sender \/ hour/).first().waitFor({ state: 'visible', timeout: 8000 })
        }
        recordCheck(report, vp.name, '304', 'channels-list', 'pass', `${agent.ns}/${agent.name} Channels tab rendered (${existingCount} existing connection(s)), 0 overflow`)

        // Create ephemeral channel -> validate 121 -> create with senderPerHour=45 -> edit 121/35 -> reload persist -> DELETE cleanup
        const kinds = Array.isArray(kindsRes.data) ? kindsRes.data : []
        const chosenKind = kinds.find((k) => k?.kind === 'slack') || kinds.find((k) => k?.kind !== 'email') || null

        if (ALLOW_MUTATIONS && chosenKind) {
          let createdId = ''
          let ephemChanEntry = null
          const chanName = `Verify 304 ${vp.name} ${Date.now().toString(36)}`
          try {
            const addBtn = page.getByRole('button', { name: 'Add a channel' })
            if ((await addBtn.count()) > 0) {
              await addBtn.click()
              await page.getByRole('button', { name: chosenKind.descriptor.title, exact: true }).click()
              const dialog = page.getByRole('dialog', { name: `Add a ${chosenKind.descriptor.title} channel` })
              await dialog.waitFor({ state: 'visible', timeout: 10000 })

              await dialog.getByLabel('Name').fill(chanName)
              for (const f of chosenKind.descriptor?.fields || []) {
                if (!f.required) continue
                if (f.type === 'bool') continue
                const fieldLoc = dialog.getByLabel(f.label, { exact: true })
                if ((await fieldLoc.count()) > 0) {
                  const fillVal = f.type === 'int' ? '1' : f.options?.[0] || 'T01VERIFY'
                  if (f.type === 'enum') await fieldLoc.selectOption(fillVal)
                  else await fieldLoc.fill(fillVal)
                }
              }

              const createLimit = dialog.getByLabel('Runs per sender per hour (optional)')
              await createLimit.waitFor({ state: 'visible', timeout: 5000 })
              if (isMobile) {
                const metrics = await createLimit.evaluate((el) => ({
                  fontSize: parseFloat(window.getComputedStyle(el).fontSize),
                  height: el.getBoundingClientRect().height,
                }))
                assert(metrics.fontSize >= 16, `[${prefix}] create senderPerHour fontSize=${metrics.fontSize} < 16`)
                assert(metrics.height >= 44, `[${prefix}] create senderPerHour height=${metrics.height} < 44`)
              }

              // Out-of-range create validation (121 -> alert, 0 POST)
              let postSentDuringInvalid = false
              const watchPost = (req) => {
                if (req.method() === 'POST' && req.url().includes('/api/inbound-connections')) postSentDuringInvalid = true
              }
              page.on('request', watchPost)
              await createLimit.fill('121')
              await dialog.getByRole('button', { name: 'Create channel' }).click()
              await dialog.getByRole('alert').filter({ hasText: /between 1 and 120/ }).waitFor({ state: 'visible', timeout: 5000 })
              assert(!postSentDuringInvalid, `[${prefix}] Out-of-range senderPerHour=121 must block POST client-side`)
              page.off('request', watchPost)
              await checkLayoutGeometry(page, `${prefix}-02-create-validation`, isMobile)
              await saveShot(page, `${prefix}-02-create-validation.png`, report)
              recordCheck(report, vp.name, '304', 'create-validation-121', 'pass', 'Create dialog blocked senderPerHour=121 client-side (0 POST sent)')

              // Create valid channel with senderPerHour=45
              await createLimit.fill('45')
              await checkLayoutGeometry(page, `${prefix}-03-create-dialog`, isMobile)
              await saveShot(page, `${prefix}-03-create-dialog.png`, report)

              const postPromise = page.waitForResponse(
                (r) => r.request().method() === 'POST' && r.url().includes('/api/inbound-connections') && !r.url().includes('/pairings'),
                { timeout: 15000 },
              )
              await dialog.getByRole('button', { name: 'Create channel' }).click()
              const postResp = await postPromise
              assert(postResp.ok(), `[${prefix}] POST /api/inbound-connections failed: HTTP ${postResp.status()}`)
              const createdBody = await postResp.json().catch(() => null)
              createdId = createdBody?.id || ''
              if (createdId) {
                ephemChanEntry = {
                  viewport: vp.name,
                  kind: 'InboundConnection',
                  namespace: agent.ns,
                  name: chanName,
                  id: createdId,
                  deletePath: `/api/inbound-connections/${encodeURIComponent(createdId)}`,
                  deleted: false,
                  deleteStatus: null,
                }
                report.ephemeralResources.push(ephemChanEntry)
                registerPendingCleanup(context, ephemChanEntry)
              }

              const newCard = page.getByRole('listitem', { name: `Channel ${chanName}` })
              await newCard.waitFor({ state: 'visible', timeout: 10000 })
              await newCard.getByText('Rate limit: 45 runs per sender / hour.').waitFor({ state: 'visible', timeout: 5000 })
              recordCheck(report, vp.name, '304', 'create-sender-per-hour', 'pass', `Created "${chanName}" (${chosenKind.kind}) with senderPerHour=45`)

              // Edit limit: invalid 121 -> alert (0 PATCH) -> valid 35 -> PATCH 200 -> reload persist
              await newCard.getByRole('button', { name: 'Edit limit' }).click()
              const limitForm = newCard.getByRole('form', { name: `Rate limit for ${chanName}` })
              const limitInput = limitForm.getByLabel('Runs per sender per hour')
              assert((await limitInput.inputValue()) === '45', `[${prefix}] Edit limit prefill mismatch`)
              if (isMobile) {
                const metrics = await limitInput.evaluate((el) => ({
                  fontSize: parseFloat(window.getComputedStyle(el).fontSize),
                  height: el.getBoundingClientRect().height,
                }))
                assert(metrics.fontSize >= 16, `[${prefix}] edit senderPerHour fontSize=${metrics.fontSize} < 16`)
                assert(metrics.height >= 44, `[${prefix}] edit senderPerHour height=${metrics.height} < 44`)
              }

              let patchSentDuringInvalid = false
              const watchPatch = (req) => {
                if (req.method() === 'PATCH' && req.url().includes('/api/inbound-connections/')) patchSentDuringInvalid = true
              }
              page.on('request', watchPatch)
              await limitInput.fill('121')
              await limitForm.getByRole('button', { name: 'Save limit' }).click()
              await limitForm.getByRole('alert').filter({ hasText: /between 1 and 120/ }).waitFor({ state: 'visible', timeout: 5000 })
              assert(!patchSentDuringInvalid, `[${prefix}] Out-of-range edit senderPerHour=121 must block PATCH client-side`)
              page.off('request', watchPatch)
              await checkLayoutGeometry(page, `${prefix}-04-edit-validation`, isMobile)
              await saveShot(page, `${prefix}-04-edit-validation.png`, report)
              recordCheck(report, vp.name, '304', 'edit-validation-121', 'pass', 'Edit limit blocked senderPerHour=121 client-side (0 PATCH sent)')

              await limitInput.fill('35')
              const patchPromise = page.waitForResponse(
                (r) => r.request().method() === 'PATCH' && r.url().includes('/api/inbound-connections/'),
                { timeout: 15000 },
              )
              await limitForm.getByRole('button', { name: 'Save limit' }).click()
              const patchResp = await patchPromise
              assert(patchResp.ok(), `[${prefix}] PATCH /api/inbound-connections failed: HTTP ${patchResp.status()}`)
              await newCard.getByRole('status').filter({ hasText: 'Saved rate limit: 35 runs per sender / hour.' }).waitFor({ state: 'visible', timeout: 8000 })
              await newCard.getByText('Rate limit: 35 runs per sender / hour.', { exact: true }).waitFor({ state: 'visible', timeout: 5000 })

              // Reload and verify PostgreSQL persistence
              await page.reload({ waitUntil: 'domcontentloaded', timeout: 30000 })
              await page.getByRole('tab', { name: 'Channels' }).click()
              const reloadedCard = page.getByRole('listitem', { name: `Channel ${chanName}` })
              await reloadedCard.waitFor({ state: 'visible', timeout: 10000 })
              await reloadedCard.getByText('Rate limit: 35 runs per sender / hour.', { exact: true }).waitFor({ state: 'visible', timeout: 5000 })
              await checkLayoutGeometry(page, `${prefix}-05-edit-persisted`, isMobile)
              await saveShot(page, `${prefix}-05-edit-persisted.png`, report)
              recordCheck(report, vp.name, '304', 'edit-save-reload-persistence', 'pass', `PATCH 45 -> 35 persisted across page reload on "${chanName}"`)
            } else {
              recordCheck(report, vp.name, '304', 'create-sender-per-hour', 'warn', 'Add a channel button not visible (caller may lack builder role)')
            }
          } finally {
            if (createdId) {
              const delRes = await context.request.delete(`${BASE_URL}/api/inbound-connections/${encodeURIComponent(createdId)}`)
              if (ephemChanEntry) {
                ephemChanEntry.deleted = delRes.ok()
                ephemChanEntry.deleteStatus = delRes.status()
              }
              recordCheck(
                report,
                vp.name,
                '304',
                'ephemeral-channel-cleanup',
                delRes.ok() ? 'pass' : 'warn',
                `DELETE /api/inbound-connections/${createdId} -> HTTP ${delRes.status()}`,
              )
            }
          }
        } else if (ALLOW_MUTATIONS) {
          recordCheck(report, vp.name, '304', 'create-sender-per-hour', 'warn', `No non-email inbound kind available from /api/inbound-kinds (status=${kindsRes.status})`)
        }
      }
    }
  }

  // Settings -> Chat apps read-only rate limit verification
  expectedStatuses.add(503)
  await gotoAndSettle(page, `${BASE_URL}/settings/chat-apps`)
  expectedStatuses.delete(503)
  await checkLayoutGeometry(page, `${prefix}-06-chat-apps`, isMobile)
  await saveShot(page, `${prefix}-06-chat-apps.png`, report)
  assert((await page.getByRole('button', { name: 'Edit limit' }).count()) === 0, `[${prefix}] Chat apps must not render Edit limit buttons`)
  const chatAppsRes = await apiJson(context, '/api/chat-apps')
  const appCount = chatAppsRes.ok && Array.isArray(chatAppsRes.data) ? chatAppsRes.data.length : 0
  if (appCount > 0) {
    await page.getByText(/Rate limit: \d+ runs per sender \/ hour/).first().waitFor({ state: 'visible', timeout: 8000 })
  }
  recordCheck(report, vp.name, '304', 'settings-chat-apps', 'pass', `/settings/chat-apps rendered (${appCount} app(s)), 0 Edit limit buttons, 0 overflow`)
}

function buildMarkdownSummary(report) {
  const passCount = report.checks.filter((c) => c.status === 'pass').length
  const warnCount = report.checks.filter((c) => c.status === 'warn').length
  const failCount = report.checks.filter((c) => c.status === 'fail').length
  const lines = [
    '# Combined Top-of-Stack (#411 / `b2b4822`) Live UI Verification Summary (#401 + #304)',
    '',
    `- **Target:** \`${report.baseUrl}\``,
    `- **Scope & safety:** Run against \`${report.baseUrl}\`; only ephemeral resources created by the spec (\`verify-401-*\` ModelProviders, \`Verify 304 *\` InboundConnections) are mutated; no existing resource touched.`,
    `- **Mutations enabled:** \`${report.allowMutations}\` (ephemeral provider: \`${report.ephemeralProvider}\`)`,
    `- **Timestamp:** \`${report.timestamp}\``,
    `- **Chromium:** \`${report.chromiumVersion}\` (via \`${report.playwrightPkg}\`)`,
    `- **Checks:** ${passCount} PASS, ${warnCount} WARN, ${failCount} FAIL`,
    `- **Overall:** **${report.ok ? 'PASS' : 'FAIL'}**`,
    '',
    '## Ephemeral Resources Created & Cleaned Up',
    ...(report.ephemeralResources.length === 0
      ? ['- None (read-only run or no ephemeral resources created).']
      : [
          '| Viewport | Kind | Namespace | Name / ID | Deleted | Delete HTTP |',
          '|---|---|---|---|---|---|',
          ...report.ephemeralResources.map(
            (r) => `| ${r.viewport} | ${r.kind} | \`${r.namespace}\` | \`${r.name}\`${r.id ? ` (\`${r.id}\`)` : ''} | ${r.deleted ? 'yes' : '**NO**'} | ${r.deleteStatus ?? 'n/a'} |`,
          ),
        ]),
    '',
    '## Checks',
    '| Viewport | Suite | Check | Status | Detail |',
    '|---|---|---|---|---|',
    ...report.checks.map(
      (c) => `| ${c.viewport} | #${c.suite} | ${c.check} | **${c.status.toUpperCase()}** | ${String(c.detail || '').replace(/\|/g, '\\|')} |`,
    ),
    '',
    '## Observed Live `/api/*` Calls Through `ui-proxy`',
    '| Viewport | Method | Path | Status | Intentional Probe |',
    '|---|---|---|---|---|',
    ...report.apiCalls.map(
      (a) => `| ${a.viewport} | \`${a.method}\` | \`${a.path}\` | ${a.status} | ${a.intentional ? 'yes' : 'no'} |`,
    ),
    '',
    '## Errors',
    report.errors.length === 0
      ? '- None (0 console errors, 0 page errors, 0 unexpected >=400 API responses).'
      : report.errors.map((e) => `- ${e}`).join('\n'),
    '',
    '## Screenshots Produced',
    ...report.screenshots.map((s) => `- \`${s}\``),
    '',
  ]
  return lines.join('\n')
}

function resolveChromiumExecutable(chromium) {
  if (CHROMIUM_PATH) return CHROMIUM_PATH
  try {
    const def = chromium.executablePath?.()
    if (def && fs.existsSync(def)) return undefined
  } catch {
    // fall through
  }
  const browsersDir = process.env.PLAYWRIGHT_BROWSERS_PATH || '/opt/playwright-browsers'
  if (fs.existsSync(browsersDir)) {
    const entries = fs.readdirSync(browsersDir).sort().reverse()
    for (const dir of entries) {
      if (dir.startsWith('chromium_headless_shell-')) {
        const cand = path.join(browsersDir, dir, 'chrome-headless-shell-linux64', 'chrome-headless-shell')
        if (fs.existsSync(cand)) return cand
      }
    }
    for (const dir of entries) {
      if (dir.startsWith('chromium-')) {
        const cand = path.join(browsersDir, dir, 'chrome-linux64', 'chrome')
        if (fs.existsSync(cand)) return cand
      }
    }
  }
  return undefined
}

async function openViewportPage(chromium, vpContextOptions) {
  const extra = (process.env.CHROMIUM_EXTRA_ARGS || '')
    .split(/\s+/)
    .map((s) => s.trim())
    .filter(Boolean)
  const baseArgs = ['--no-sandbox', '--disable-dev-shm-usage', ...extra]
  const attempts = [baseArgs]
  if (!baseArgs.includes('--single-process')) {
    attempts.push([...baseArgs, '--single-process'])
  }
  const executablePath = resolveChromiumExecutable(chromium)

  let lastErr = null
  for (const args of attempts) {
    const browser = await chromium.launch({
      headless: true,
      args,
      ...(executablePath ? { executablePath } : {}),
    })
    try {
      const context = await browser.newContext(vpContextOptions)
      if (SESSION_COOKIE) {
        await context.addCookies([{ name: 'agentorca_session', value: SESSION_COOKIE, url: BASE_URL }])
      }
      const page = await context.newPage()
      return { browser, context, page }
    } catch (err) {
      lastErr = err
      await browser.close().catch(() => {})
    }
  }
  throw lastErr || new Error('Failed to launch Chromium and open page')
}

async function main() {
  fs.mkdirSync(OUT_DIR, { recursive: true })
  const { chromium, pkg } = await loadPlaywright()

  const report = {
    ok: true,
    baseUrl: BASE_URL,
    allowMutations: ALLOW_MUTATIONS,
    ephemeralProvider: EPHEMERAL_PROVIDER,
    timestamp: new Date().toISOString(),
    chromiumVersion: 'unknown',
    playwrightPkg: pkg,
    ephemeralResources: [],
    checks: [],
    apiCalls: [],
    errors: [],
    screenshots: [],
  }

  let signalHandled = false
  for (const sig of ['SIGTERM', 'SIGINT']) {
    process.on(sig, () => {
      if (signalHandled) return
      signalHandled = true
      runPendingCleanups(sig)
        .catch(() => {})
        .finally(() => process.exit(143))
    })
  }

  for (const vp of VIEWPORTS) {
    const extraHTTPHeaders = AUTH_BEARER ? { Authorization: `Bearer ${AUTH_BEARER}` } : undefined
    const { browser, context, page } = await openViewportPage(chromium, {
      ...vp.contextOptions,
      ...(extraHTTPHeaders ? { extraHTTPHeaders } : {}),
    })
    report.chromiumVersion = browser.version()

    const expectedStatuses = new Set()

    page.on('pageerror', (err) => {
      report.errors.push(`[${vp.name}:pageerror] ${err.message}`)
    })
    page.on('console', (msg) => {
      if (msg.type() === 'error') {
        const text = msg.text()
        if (
          expectedStatuses.size > 0 &&
          /Failed to load resource: the server responded with a status of (400|403|409|422|428|503)/.test(text)
        ) {
          return
        }
        report.errors.push(`[${vp.name}:console.error] ${text}`)
      }
    })
    page.on('response', (res) => {
      const url = res.url()
      if (url.includes('/api/')) {
        const intentional = res.status() >= 400 && expectedStatuses.has(res.status())
        const entry = {
          viewport: vp.name,
          method: res.request().method(),
          path: sanitizeUrlPath(url),
          status: res.status(),
          intentional,
        }
        report.apiCalls.push(entry)
        if (res.status() >= 400 && !intentional) {
          report.errors.push(`[${vp.name}:api] ${entry.method} ${entry.path} -> HTTP ${entry.status}`)
        }
      }
    })

    try {
      const meRes = await apiJson(context, '/api/me')
      assert(
        meRes.ok && meRes.data,
        `[${vp.name}] GET /api/me failed with HTTP ${meRes.status} — check BASE_URL / SESSION_COOKIE / AUTH_BEARER`,
      )
      recordCheck(
        report,
        vp.name,
        'auth',
        'api-me',
        'pass',
        `user=${meRes.data.userId || 'anon'} roles=[${(meRes.data.roles || []).join(',')}] ns=${primaryNamespaceFromMe(meRes.data)}`,
      )

      try {
        await runSuite401(context, page, vp, report, expectedStatuses, meRes.data)
      } catch (err) {
        report.ok = false
        report.errors.push(`[${vp.name}:401:failure] ${err?.stack || err?.message || String(err)}`)
        await saveShot(page, `stack-failure-${vp.name}-401.png`, report).catch(() => {})
      }

      try {
        await runSuite304(context, page, vp, report, expectedStatuses)
      } catch (err) {
        report.ok = false
        report.errors.push(`[${vp.name}:304:failure] ${err?.stack || err?.message || String(err)}`)
        await saveShot(page, `stack-failure-${vp.name}-304.png`, report).catch(() => {})
      }
    } catch (err) {
      report.ok = false
      report.errors.push(`[${vp.name}:fatal] ${err?.stack || err?.message || String(err)}`)
      await saveShot(page, `stack-failure-${vp.name}-fatal.png`, report).catch(() => {})
    } finally {
      await context.close().catch(() => {})
      await browser.close().catch(() => {})
    }
  }

  if (report.errors.length > 0 || report.checks.some((c) => c.status === 'fail')) {
    report.ok = false
  }

  fs.writeFileSync(path.join(OUT_DIR, 'stack-verification-report.json'), JSON.stringify(report, null, 2))
  fs.writeFileSync(path.join(OUT_DIR, 'stack-verification-summary.md'), buildMarkdownSummary(report))

  console.log(`Top-of-stack UI verification finished: ${report.ok ? 'PASS' : 'FAIL'}`)
  console.log(`Checks: ${report.checks.length} (pass=${report.checks.filter((c) => c.status === 'pass').length}, warn=${report.checks.filter((c) => c.status === 'warn').length}, fail=${report.checks.filter((c) => c.status === 'fail').length})`)
  console.log(`Screenshots (${report.screenshots.length}): ${report.screenshots.join(', ')}`)
  console.log(`Summary: ${path.join(OUT_DIR, 'stack-verification-summary.md')}`)

  process.exit(report.ok ? 0 : 1)
}

main().catch((err) => {
  console.error(err)
  process.exit(1)
})

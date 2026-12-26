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

async function assertPhoneShellMetrics(page: Page) {
  const metrics = await page.evaluate(() => {
    const doc = document.documentElement
    const main = document.querySelector('main')
    const mainRect = main ? main.getBoundingClientRect() : { width: 0, left: 0 }
    const bodyStyle = getComputedStyle(document.body)
    return {
      innerWidth: window.innerWidth,
      scrollWidth: doc.scrollWidth,
      mainWidth: mainRect.width,
      mainLeft: mainRect.left,
      bodyMarginTop: bodyStyle.marginTop,
      bodyMarginLeft: bodyStyle.marginLeft,
    }
  })
  expect(metrics.bodyMarginTop).toBe('0px')
  expect(metrics.bodyMarginLeft).toBe('0px')
  expect(metrics.scrollWidth, 'page should not overflow horizontally').toBeLessThanOrEqual(metrics.innerWidth)
  expect(metrics.mainWidth, '<main> should span phone viewport').toBeGreaterThanOrEqual(360)
}

test.describe('Mobile Shell (390x844 touch)', () => {
  test('renders dark and light home shell with full-width main, transparent logo, and >=44px controls', async ({ page }) => {
    await page.addInitScript(() => {
      try { localStorage.setItem('agentorca-theme', 'dark') } catch { /* ignore */ }
    })
    await page.goto('/')
    await expect(page.locator('#root')).toBeVisible()
    await expect(page.getByRole('button', { name: 'Open navigation' })).toBeVisible()

    // Desktop sidebar is hidden on phone
    await expect(page.getByRole('navigation', { name: 'Main' })).toHaveCount(0)

    await assertPhoneShellMetrics(page)

    // Verify topbar chrome targets >= 44x44
    for (const name of ['Open navigation', 'Switch to light theme', 'Account menu']) {
      const box = await page.getByRole('button', { name }).boundingBox()
      expect(box, `${name} button should have bounding box`).not.toBeNull()
      expect(box!.width).toBeGreaterThanOrEqual(44)
      expect(box!.height).toBeGreaterThanOrEqual(44)
    }

    // Verify bottom tab bar has 5 items, each >= 44px tall
    const bottomNav = page.getByRole('navigation', { name: 'Primary' })
    await expect(bottomNav).toBeVisible()
    for (const label of ['Home', 'Agents', 'Runs', 'Boards', 'Approvals']) {
      const link = bottomNav.getByRole('link', { name: new RegExp(`^${label}`) })
      await expect(link).toBeVisible()
      const box = await link.boundingBox()
      expect(box, `bottom tab ${label}`).not.toBeNull()
      expect(box!.height).toBeGreaterThanOrEqual(44)
    }

    // Dark-mode logo loads cleanly
    const logo = page.locator('header img[alt="agent-orca logo"]')
    await expect(logo).toBeVisible()
    const darkSrc = await logo.getAttribute('src')
    const darkNaturalWidth = await logo.evaluate((img: HTMLImageElement) => img.naturalWidth)
    expect(darkNaturalWidth).toBeGreaterThan(0)

    await saveShot(page, '01-home-dark-390x844.png')

    // Toggle to light theme and verify logo switches and zero overflow persists
    await page.getByRole('button', { name: 'Switch to light theme' }).tap()
    await expect(page.locator('html')).toHaveClass(/light/)
    const lightSrc = await logo.getAttribute('src')
    expect(lightSrc).not.toBe(darkSrc)
    await assertPhoneShellMetrics(page)

    await saveShot(page, '02-home-light-390x844.png')
  })

  test('slide-over navigation drawer opens, exposes all groups + workspace switcher, and closes', async ({ page }) => {
    await page.addInitScript(() => {
      try { localStorage.setItem('agentorca-theme', 'dark') } catch { /* ignore */ }
    })
    await page.goto('/')
    const menuBtn = page.getByRole('button', { name: 'Open navigation' })
    await menuBtn.tap()

    const drawer = page.getByRole('dialog', { name: 'Navigation' })
    await expect(drawer).toBeVisible()

    // Workspace switcher lives inside the drawer on phone and has >=16px font size
    const switcher = drawer.getByRole('combobox', { name: 'Workspace' })
    await expect(switcher).toBeVisible()
    const switcherFontSize = await switcher.evaluate((el) => parseFloat(getComputedStyle(el).fontSize))
    expect(switcherFontSize).toBeGreaterThanOrEqual(16)

    // Verify all 3 groups' destinations are present and >=44px tall
    for (const label of ['Home', 'Workflows', 'Build', 'Operate', 'Settings']) {
      const link = drawer.getByRole('link', { name: new RegExp(`^${label}`) })
      await expect(link).toBeVisible()
      const box = await link.boundingBox()
      expect(box, `drawer link ${label}`).not.toBeNull()
      expect(box!.height).toBeGreaterThanOrEqual(44)
    }

    await saveShot(page, '03-drawer-open-390x844.png')

    // Escape closes the drawer
    await page.keyboard.press('Escape')
    await expect(drawer).toHaveCount(0)

    // Re-open and navigate to Operate; drawer closes automatically on navigation
    await menuBtn.tap()
    await expect(drawer).toBeVisible()
    await drawer.getByRole('link', { name: 'Operate' }).tap()
    await expect(page).toHaveURL(/\/operate\/fleet$/)
    await expect(drawer).toHaveCount(0)
  })

  test('SubNav scrolls horizontally so all Operate and Settings tabs are reachable', async ({ page }) => {
    await page.addInitScript(() => {
      try { localStorage.setItem('agentorca-theme', 'dark') } catch { /* ignore */ }
    })
    await page.goto('/operate/fleet')
    const operateNav = page.getByRole('navigation', { name: 'Operate' })
    await expect(operateNav).toBeVisible()
    await assertPhoneShellMetrics(page)
    await saveShot(page, '04-operate-subnav-390x844.png')

    const statusTab = operateNav.getByRole('link', { name: 'System status' })
    await statusTab.scrollIntoViewIfNeeded()
    const statusBox = await statusTab.boundingBox()
    expect(statusBox).not.toBeNull()
    expect(statusBox!.height).toBeGreaterThanOrEqual(44)
    await statusTab.tap()
    await expect(page).toHaveURL(/\/operate\/status$/)

    // Settings SubNav also reaches its rightmost tab cleanly
    await page.goto('/settings/providers')
    const settingsNav = page.getByRole('navigation', { name: 'Settings' })
    await expect(settingsNav).toBeVisible()
    const eventSourcesTab = settingsNav.getByRole('link', { name: 'Event sources' })
    await eventSourcesTab.scrollIntoViewIfNeeded()
    await expect(eventSourcesTab).toBeVisible()
    await assertPhoneShellMetrics(page)
  })

  test('MasterDetail drills down from full-width list to detail with sticky Back bar', async ({ page }) => {
    await page.addInitScript(() => {
      try { localStorage.setItem('agentorca-theme', 'dark') } catch { /* ignore */ }
    })

    // Provide a deterministic provider so drill-down is exercised even against an empty cluster.
    await page.route('**/api/modelproviders**', async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify([
          {
            name: 'demo-anthropic',
            namespace: 'default',
            litellmModel: 'anthropic/claude-sonnet-4',
            latencyProfile: 'balanced',
            capabilities: ['tool_calling', 'streaming'],
            contextWindow: 200000,
            ready: true,
          },
        ]),
      })
    })
    await page.route('**/api/resources/modelproviders/default/demo-anthropic**', async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          apiVersion: 'agentorca.io/v1alpha1',
          kind: 'ModelProvider',
          metadata: { name: 'demo-anthropic', namespace: 'default' },
          spec: { type: 'anthropic' },
          status: { ready: true },
        }),
      })
    })

    await page.goto('/settings/providers')
    const listAside = page.locator('aside[aria-label="Providers"]')
    await expect(listAside).toBeVisible()
    const asideBox = await listAside.boundingBox()
    expect(asideBox).not.toBeNull()
    expect(asideBox!.width).toBeGreaterThanOrEqual(360)

    const item = listAside.getByText('demo-anthropic').first()
    await expect(item).toBeVisible({ timeout: 10_000 })
    const filterInput = listAside.locator('input').first()
    if (await filterInput.isVisible()) {
      const fontSize = await filterInput.evaluate((el) => parseFloat(getComputedStyle(el).fontSize))
      expect(fontSize).toBeGreaterThanOrEqual(16)
    }
    await saveShot(page, '05-settings-list-390x844.png')

    // Drill down to detail view
    await item.tap()
    await expect(page).toHaveURL(/\/settings\/providers\/default\/demo-anthropic$/)
    await expect(listAside).toHaveCount(0)

    const backLink = page.getByRole('link', { name: /Back to Providers/i })
    await expect(backLink).toBeVisible()
    const backBox = await backLink.boundingBox()
    expect(backBox).not.toBeNull()
    expect(backBox!.height).toBeGreaterThanOrEqual(44)
    await assertPhoneShellMetrics(page)
    await saveShot(page, '06-settings-detail-390x844.png')

    // Return to list
    await backLink.tap()
    await expect(page).toHaveURL(/\/settings\/providers$/)
    await expect(listAside).toBeVisible()
  })

  test('bottom tab bar navigates primary routes, enforces >=16px inputs, and auto-hides on composer routes', async ({ page }) => {
    await page.addInitScript(() => {
      try { localStorage.setItem('agentorca-theme', 'dark') } catch { /* ignore */ }
    })
    await page.goto('/')
    const bottomNav = page.getByRole('navigation', { name: 'Primary' })

    await bottomNav.getByRole('link', { name: 'Agents' }).tap()
    await expect(page).toHaveURL(/\/agents$/)
    await assertPhoneShellMetrics(page)

    // Every visible text/search/select input on /agents must be >=16px (no iOS zoom)
    const inputSizes = await page.evaluate(() => {
      const els = Array.from(document.querySelectorAll('input, select, textarea')) as HTMLElement[]
      return els
        .filter((el) => {
          const r = el.getBoundingClientRect()
          return r.width > 0 && r.height > 0 && !['checkbox', 'radio'].includes((el as HTMLInputElement).type)
        })
        .map((el) => parseFloat(getComputedStyle(el).fontSize))
    })
    for (const sz of inputSizes) {
      expect(sz).toBeGreaterThanOrEqual(16)
    }
    await saveShot(page, '07-agents-390x844.png')

    // Boards index keeps bottom nav visible
    await bottomNav.getByRole('link', { name: 'Boards' }).tap()
    await expect(page).toHaveURL(/\/boards$/)
    await expect(bottomNav).toBeVisible()

    // Composer detail routes auto-hide the bottom tab bar
    await page.goto('/boards/default/demo-board')
    await expect(page.getByRole('navigation', { name: 'Primary' })).toHaveCount(0)

    await page.goto('/agents/details/default/demo-agent?tab=chat')
    await expect(page.getByRole('navigation', { name: 'Primary' })).toHaveCount(0)

    await page.goto('/agents/published/default/demo-agent')
    await expect(page.getByRole('navigation', { name: 'Primary' })).toHaveCount(0)

    // Returning to Approvals restores bottom tab bar
    await page.goto('/approvals')
    await expect(page.getByRole('navigation', { name: 'Primary' })).toBeVisible()
  })
})

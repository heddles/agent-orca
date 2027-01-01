import { test } from '@playwright/test'
import { runFullResourceEditVerification } from './resource-edit-401-helpers'

test.use({
  viewport: { width: 1280, height: 800 },
  ...(process.env.CHROMIUM_PATH
    ? {
        launchOptions: {
          executablePath: process.env.CHROMIUM_PATH,
          args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-gpu', '--no-zygote', '--disable-seccomp-filter-sandbox'],
        },
      }
    : {}),
})

test.describe('Resource in-place editing & GitOps handoff (#401) — Desktop', () => {
  test('verifies edit/save, 422 validation, 409 conflict/reload, export/handoff, and GitOps read-only indicator', async ({ page }) => {
    await runFullResourceEditVerification(page, 'desktop', false)
  })
})

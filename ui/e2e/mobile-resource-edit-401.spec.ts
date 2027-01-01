import { test } from '@playwright/test'
import { runFullResourceEditVerification } from './resource-edit-401-helpers'

if (process.env.CHROMIUM_PATH) {
  test.use({
    launchOptions: {
      executablePath: process.env.CHROMIUM_PATH,
      args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-gpu', '--no-zygote', '--disable-seccomp-filter-sandbox'],
    },
  })
}

test.describe('Resource in-place editing & GitOps handoff (#401) — Mobile 390x844', () => {
  test('verifies edit/save, 422 validation, 409 conflict/reload, export/handoff, and GitOps read-only indicator on phone', async ({ page }) => {
    await runFullResourceEditVerification(page, 'mobile', true)
  })
})

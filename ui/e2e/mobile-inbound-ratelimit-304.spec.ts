import { test } from '@playwright/test'
import { runInboundRateLimitFlow } from './inbound-ratelimit-304-helpers'

const SANDBOX_CHROMIUM_ARGS = ['--no-sandbox', '--disable-dev-shm-usage', '--disable-gpu', '--no-zygote', '--disable-seccomp-filter-sandbox']

if (process.env.CHROMIUM_PATH) {
  test.use({
    launchOptions: { executablePath: process.env.CHROMIUM_PATH, args: SANDBOX_CHROMIUM_ARGS },
  })
}

test('inbound senderPerHour rate limit UI on mobile 390x844 (#304)', async ({ page }) => {
  await runInboundRateLimitFlow(page, 'mobile')
})

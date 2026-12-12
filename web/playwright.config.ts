import { defineConfig, devices } from '@playwright/test';

// test/webui/run.sh starts the server and the stub issuer and sets
// BASE_URL and ISSUER_URL; the AP environment's driver points them at its
// own server.
export default defineConfig({
  testDir: './e2e',
  fullyParallel: false,
  workers: 1,
  forbidOnly: !!process.env.CI,
  retries: 0,
  reporter: [['list']],
  timeout: 60_000,
  use: {
    baseURL: process.env.BASE_URL,
    trace: 'retain-on-failure',
  },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'] } }],
});

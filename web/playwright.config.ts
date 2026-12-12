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
  // PLAYWRIGHT_BROWSERS (default chromium) picks the browsers, comma
  // separated: chromium, webkit, firefox. The demo's test runs chromium
  // and webkit.
  projects: (process.env.PLAYWRIGHT_BROWSERS || 'chromium').split(',').map((name) => {
    const device = ({ chromium: 'Desktop Chrome', webkit: 'Desktop Safari', firefox: 'Desktop Firefox' } as Record<string, string>)[name];
    if (!device) throw new Error(`PLAYWRIGHT_BROWSERS: unknown browser ${name}`);
    return { name, use: { ...devices[device] } };
  }),
});

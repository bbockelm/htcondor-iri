import { expect, test } from '@playwright/test';

import { alice, escapeRE, login, setup, shot, watch } from './common';
import { adminSkip, mayLackDefault, runDefaults } from './tryit';

// The API reference's try-it-out against a real deployment: every
// operation of the web interface's document, sent with its defaults as
// the logged-in user, answers a documented 2xx (or the status listed in
// tryit.ts's `otherwise`, with its reason), and every filesystem task it
// starts completes. test/webui/ap-env.sh runs it on the AP environment;
// with DEMO_PASSWORD set it logs in to `htcondor-iri demo` instead.

test.describe.configure({ timeout: 300_000 });
test.beforeAll(() => {
  if (!process.env.DEMO_PASSWORD) setup();
});

async function signIn(page: import('@playwright/test').Page, who: string) {
  if (!process.env.DEMO_PASSWORD) return login(page, alice);
  await page.goto('/');
  await page.locator('#login').click();
  await expect(page).toHaveURL(new RegExp('^' + escapeRE(process.env.BASE_URL!) + '/idp/authorize\\?'));
  await page.locator('#user-' + who).check();
  await page.locator('#password').fill(process.env.DEMO_PASSWORD);
  await page.locator('#sign-in').click();
  await expect(page.locator('#whoami')).toHaveText(who);
}

test('every operation answers its default try-it-out request as the logged-in user', async ({ page }) => {
  const problems = watch(page);
  await signIn(page, 'alice');
  await page.goto('/api-reference');
  await expect(page.locator('#try-as')).toContainText('alice');
  await expect(page.locator('#swagger .opblock').first()).toBeVisible({ timeout: 30_000 });
  await shot(page, 'tryit-01-reference');

  // Swagger UI itself, authorized with the session token: try whoami.
  const op = page.locator('#swagger .opblock', { hasText: '/api/v2/account/whoami' });
  await op.locator('.opblock-summary').click();
  await expect(page.locator('#swagger .auth-wrapper button.authorize')).toHaveClass(/locked/);
  await op.locator('button.try-out__btn').click();
  await op.locator('button.execute').click();
  const live = op.locator('.live-responses-table tbody td.response-col_status').first();
  await expect(live).toHaveText('200', { timeout: 20_000 });
  await expect(op.locator('.live-responses-table')).toContainText('alice');
  await shot(page, 'tryit-02-whoami');

  const results = await runDefaults(page.request);
  console.log(results.map((r) => `${r.status || '-'} ${r.op} ${r.task ?? ''} ${r.skipped ?? ''}`).join('\n'));
  expect(results.length).toBeGreaterThan(20);
  for (const r of results) {
    if (r.skipped === adminSkip) {
      expect(r.url, r.op).toContain('/x-htcondor/admin/');
      continue;
    }
    if (r.skipped) {
      const param = r.skipped.replace('no default ', '');
      expect(Object.keys(mayLackDefault), `${r.op}: ${r.skipped}`).toContain(param);
      continue;
    }
    expect(r.expected, `${r.op} ${r.method.toUpperCase()} ${r.url}`).toContain(r.status);
    if (r.task) expect(r.task, `${r.op}'s task`).toBe('completed');
  }
  expect(results.filter((r) => !r.skipped).length).toBeGreaterThan(20);
  expect(problems).toEqual([]);
});

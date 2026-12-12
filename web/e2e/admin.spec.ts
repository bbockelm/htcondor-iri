import { expect, test, type APIRequestContext, type Page } from '@playwright/test';

import { alice, expectActivity, failedFetch, login, mintToken, ops, setup, shot, watch } from './common';

// The admin actions in a real browser: the service mode, incidents,
// events and resource status, each a call to the API with the session
// token (web/app/admin/status). test/webui/run.sh runs this file in both
// of its runs; the fixture run has a compute resource and a fake compute
// backend, the serve run has neither.

test.beforeAll(setup);

const servicePath = '/api/v2/x-htcondor/service';
const modePath = '/api/v2/x-htcondor/admin/mode';
// The controls on the page before any incident or override exists.
const formControls = ['mode.set', 'incident.open', 'event.add'];

/** Sets the mode through the API as the logged-in session of request. */
async function setMode(request: APIRequestContext, mode: string) {
  const tok = await mintToken(request);
  const r = await request.put(modePath, { headers: { Authorization: 'Bearer ' + tok }, data: { mode } });
  expect(r.status(), await r.text()).toBe(200);
}

async function toStatusPage(page: Page) {
  await page.goto('/admin/status');
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Service status and incidents');
}

test.describe('admin actions', () => {
  test('an administrator puts the service in read-only; users see the banner and the API refuses changes', async ({ page, browser }) => {
    const problems = watch(page);
    await login(page, ops);
    await page.goto('/admin');
    await page.locator('#manage-status').click();
    await expect(page).toHaveURL(/\/admin\/status$/);
    await expect(page.locator('#current-mode')).toHaveText('normal');
    // Every operation has its control.
    for (const op of formControls) {
      await expect(page.locator(`[data-admin-op="${op}"]`).first(), op).toBeAttached();
    }

    await page.locator('#mode-select').selectOption('read-only');
    await page.locator('#mode-message').fill('Moving the spool');
    await page.locator('#mode-set').click();
    // A confirmation first; cancelling changes nothing.
    await expect(page.locator('#confirm')).toBeVisible();
    await expect(page.locator('#confirm-text')).toContainText('read-only');
    await shot(page, '30-admin-mode-confirm');
    await page.locator('#confirm-no').click();
    await expect(page.locator('#confirm')).toBeHidden();
    await expect(page.locator('#current-mode')).toHaveText('normal');
    await page.locator('#mode-set').click();
    await page.locator('#confirm-yes').click();
    await expect(page.locator('#admin-result')).toHaveText('The service is now read-only.');
    await expect(page.locator('#current-mode')).toHaveText('read-only');
    await expect(page.locator('#service-banner')).toContainText('read-only');
    await expect(page.locator('#service-message')).toHaveText(' Moving the spool');
    await shot(page, '31-admin-read-only');

    // Another user, in another browser: the banner, and the API refuses
    // a change with 503 and Retry-After while reads work.
    const ctx = await browser.newContext();
    const user = await ctx.newPage();
    const userProblems = watch(user);
    await login(user, alice);
    await expect(user.locator('#service-banner')).toContainText('Moving the spool');
    await shot(user, '32-user-banner');
    const tok = await mintToken(user.request);
    const auth = { Authorization: 'Bearer ' + tok };
    expect((await user.request.get('/api/v2/account/whoami', { headers: auth })).status()).toBe(200);
    if (expectActivity) {
      const r = await user.request.post('/api/v2/compute/job/' + (await computeID(user.request, auth)), {
        headers: auth,
        data: { executable: '/bin/true' },
      });
      expect(r.status()).toBe(503);
      expect(Number(r.headers()['retry-after'])).toBeGreaterThan(0);
      expect((await r.json()).detail).toContain('read-only: Moving the spool');
    }
    // Logged out, the banner shows too.
    const anon = await browser.newPage();
    await anon.goto('/');
    await expect(anon.locator('#service-banner')).toContainText('read-only');
    await anon.close();

    // Resume.
    await page.locator('#mode-select').selectOption('normal');
    await page.locator('#mode-set').click();
    await expect(page.locator('#confirm-text')).toContainText('Resume');
    await page.locator('#confirm-yes').click();
    await expect(page.locator('#current-mode')).toHaveText('normal');
    await expect(page.locator('#service-banner')).toHaveCount(0);
    await user.reload();
    await expect(user.locator('#whoami')).toHaveText('alice');
    await expect(user.locator('#service-banner')).toHaveCount(0);
    await ctx.close();
    expect(problems).toEqual([]);
    expect(userProblems).toEqual([]);
  });

  test('maintenance opens an incident and resuming resolves it', async ({ page }) => {
    const problems = watch(page);
    await login(page, ops);
    await toStatusPage(page);
    await page.locator('#mode-select').selectOption('maintenance');
    await page.locator('#mode-message').fill('Kernel upgrades');
    await page.locator('#mode-set').click();
    await page.locator('#confirm-yes').click();
    await expect(page.locator('#current-mode')).toHaveText('maintenance');
    await expect(page.locator('#service-banner')).toContainText('in maintenance');
    const svc = await (await page.request.get(servicePath)).json();
    expect(svc.incident_id).toBeTruthy();
    const row = page.locator(`#incidents tr[data-incident="${svc.incident_id}"]`);
    await expect(row).toContainText('Maintenance');
    await expect(row).toContainText('planned');
    await expect(row).toContainText('unresolved');
    await shot(page, '33-admin-maintenance');
    await page.locator('#mode-select').selectOption('normal');
    await page.locator('#mode-set').click();
    await page.locator('#confirm-yes').click();
    await expect(page.locator('#current-mode')).toHaveText('normal');
    await expect(row).toContainText('completed');
    expect(problems).toEqual([]);
  });

  test('an administrator opens, updates and resolves an incident, records an event, and overrides a resource', async ({ page }) => {
    test.skip(!expectActivity, 'the serve run has no resources');
    // The refused change at the end answers 422.
    const problems = watch(page, failedFetch(422));
    await login(page, ops);
    await toStatusPage(page);

    await page.locator('#open-incident summary').click();
    await page.locator('#incident-name').fill('Pool outage');
    await page.locator('#incident-description').fill('The schedd is down for repairs.');
    await page.locator('#open-incident input[name="incident-resource"][value="pool"]').check();
    await page.locator('#incident-open').click();
    await expect(page.locator('#admin-result')).toHaveText('Incident "Pool outage" opened.');
    const row = page.locator('#incidents tr', { hasText: 'Pool outage' });
    await expect(row).toContainText('down');
    await expect(row).toContainText('unresolved');
    await expect(page.locator('#resources tr[data-resource="pool"] .state')).toHaveText('down');

    await row.getByRole('button', { name: 'Edit' }).click();
    await page.locator('#edit-status').selectOption('degraded');
    await page.locator('#incident-update').click();
    await expect(page.locator('#admin-result')).toHaveText('Incident "Pool outage" updated.');
    await expect(row.locator('.state')).toHaveText('degraded');

    await page.locator('#add-event summary').click();
    await page.locator('#event-status').selectOption('up');
    await page.locator('#event-description').fill('Half the nodes are back.');
    await page.locator('#event-incident').selectOption({ label: 'Pool outage' });
    await page.locator('#event-add').click();
    await expect(page.locator('#admin-result')).toHaveText('Event recorded.');
    await expect(page.locator('#events')).toContainText('Half the nodes are back.');
    await shot(page, '34-admin-incident');

    await row.locator('[data-admin-op="incident.resolve"]').click();
    await expect(page.locator('#confirm-text')).toContainText('Resolve "Pool outage"');
    await page.locator('#confirm-yes').click();
    await expect(page.locator('#admin-result')).toHaveText('Incident "Pool outage" resolved.');
    await expect(row).toContainText('completed');

    // A resource status override, and clearing it.
    const pool = page.locator('#resources tr[data-resource="pool"]');
    await pool.getByLabel('status of pool').selectOption('down');
    await pool.getByLabel('reason for pool').fill('drained');
    await pool.locator('[data-admin-op="resource-status.set"]').click();
    await expect(page.locator('#admin-result')).toHaveText('pool is now down until cleared.');
    await expect(pool).toContainText('down: drained');
    await expect(pool.locator('.state')).toHaveText('down');
    await shot(page, '35-admin-override');
    await pool.locator('[data-admin-op="resource-status.clear"]').click();
    await expect(page.locator('#confirm-text')).toContainText('Clear the override of pool');
    await page.locator('#confirm-yes').click();
    await expect(page.locator('#admin-result')).toHaveText('pool: override cleared.');
    await expect(pool.locator('[data-admin-op="resource-status.clear"]')).toHaveCount(0);

    // A refused change shows the API's problem (the form is still open).
    await page.locator('#incident-name').fill('No resources');
    await page.locator('#incident-open').click();
    await expect(page.locator('#admin-error')).toContainText('resources: at least one resource is required');
    expect(problems).toEqual([]);
  });

  test('a non-administrator sees no admin controls and the API answers 403', async ({ page }) => {
    const problems = watch(page, failedFetch(403));
    await login(page, alice);
    await expect(page.locator('header nav')).not.toContainText('Admin');
    await page.goto('/admin/status');
    await expect(page.locator('#forbidden')).toBeVisible();
    await expect(page.locator('[data-admin-op]')).toHaveCount(0);
    const tok = await mintToken(page.request);
    const auth = { Authorization: 'Bearer ' + tok };
    for (const [method, path, data] of [
      ['PUT', modePath, { mode: 'read-only' }],
      ['POST', '/api/v2/x-htcondor/admin/incidents', { name: 'x', resources: ['pool'] }],
      ['POST', '/api/v2/x-htcondor/admin/events', { resource: 'pool', status: 'down' }],
    ] as const) {
      const r = await page.request.fetch(path, { method, headers: auth, data });
      expect(r.status(), `${method} ${path}`).toBe(403);
      expect((await r.json()).detail).toContain('administrators');
    }
    // Without a token: 401. The public read answers anyone.
    expect((await page.request.put(modePath, { data: { mode: 'read-only' } })).status()).toBe(401);
    const svc = await page.request.get(servicePath);
    expect(svc.status()).toBe(200);
    expect((await svc.json()).mode).toBe('normal');
    await shot(page, '36-admin-status-forbidden');
    expect(problems).toEqual([]);
  });

  test.afterAll(async ({ browser }) => {
    // Leave the server in normal mode for the specs that follow.
    const page = await browser.newPage();
    await login(page, ops);
    await setMode(page.request, 'normal');
    await page.close();
  });
});

async function computeID(request: APIRequestContext, headers: Record<string, string>): Promise<string> {
  const r = await request.get('/api/v2/compute/resources', { headers });
  expect(r.status()).toBe(200);
  return (await r.json())[0].id;
}

import { expect, test, type Page } from '@playwright/test';
import * as fs from 'node:fs';
import * as os from 'node:os';
import * as path from 'node:path';

import {
  alice,
  base,
  bob,
  expectActivity,
  scheddHost,
  failedFetch,
  issuer,
  login,
  mintToken,
  ops,
  owners,
  sessionCookie,
  setup,
  shot,
  toIssuer,
  watch,
} from './common';
import { aliceTree, installMockFS } from './mockfs';

// The web interface in a real browser against the real Go server and a
// stub OIDC issuer (test/webui/run.sh starts both).
//
// EXPECT_ACTIVITY=1 means the server reads test/webui/fixture.json: alice
// and bob each have IRI jobs and tasks, in the queue and in history.
// Otherwise activity is unavailable and the tests that need it are
// skipped. e2e/live.spec.ts covers activity read from a real htcondordb.

// Fixture items (test/webui/fixture.json).
const aliceViewTask = '152.0-00000000000000000000000000125de8';
const bobViewTask = '251.0-000000000000000000000000001e5455';

test.beforeAll(setup);

test.describe('login', () => {
  test('logged out, the pages offer login and the data routes answer 401', async ({ page }) => {
    const problems = watch(page, failedFetch(401));
    await page.goto('/');
    await expect(page.locator('#login')).toBeVisible();
    await expect(page.locator('#whoami')).toHaveCount(0);
    await shot(page, '01-home-logged-out');
    await page.goto('/activity');
    await expect(page.getByText('to see your activity')).toBeVisible();
    expect((await page.request.get('/web/api/activity')).status()).toBe(401);
    expect((await page.request.get('/web/api/admin/overview')).status()).toBe(401);
    expect(problems).toEqual([]);
  });

  test('login through the issuer gives an HttpOnly, Secure, SameSite=Lax session', async ({ page, context }) => {
    const problems = watch(page);
    await toIssuer(page);
    // PKCE and OIDC parameters as the browser sent them.
    const q = new URL(page.url()).searchParams;
    expect(q.get('code_challenge_method')).toBe('S256');
    expect(q.get('code_challenge')).toMatch(/^[A-Za-z0-9_-]{43}$/);
    expect(q.get('nonce')).toBeTruthy();
    expect(q.get('state')).toBeTruthy();
    expect(q.get('redirect_uri')).toBe(base + '/login/callback');
    await shot(page, '02-issuer-sign-in');
    await page.locator('#subject').fill(alice.sub);
    await page.locator('#allow').click();
    await expect(page).toHaveURL(base + '/activity');
    await expect(page.locator('#whoami')).toHaveText(alice.user);

    const c = await sessionCookie(context);
    expect(c, 'session cookie').toBeTruthy();
    expect(c!.httpOnly).toBe(true);
    expect(c!.secure).toBe(true);
    expect(c!.sameSite).toBe('Lax');
    expect(c!.path).toBe('/');
    expect(await page.evaluate(() => document.cookie)).not.toContain('iri_session');
    // The login cookie is gone once used.
    expect((await context.cookies(base)).map((x) => x.name)).not.toContain('__Host-iri_login');

    // The session is not a bearer token: the IRI API still wants one.
    expect((await page.request.get('/api/v2/account/whoami')).status()).toBe(401);
    expect(problems).toEqual([]);
  });

  test('a denied login creates no session', async ({ page, context }) => {
    const problems = watch(page);
    await toIssuer(page);
    await page.locator('#subject').fill(alice.sub);
    await page.locator('#deny').click();
    await expect(page).toHaveURL(base + '/?login_error=denied');
    await expect(page.locator('#login-error')).toContainText('did not sign you in');
    await expect(page.locator('#login')).toBeVisible();
    expect(await sessionCookie(context)).toBeUndefined();
    await shot(page, '03-login-denied');
    expect(problems).toEqual([]);
  });

  test('an unmapped identity creates no session', async ({ page, context }) => {
    const problems = watch(page);
    await toIssuer(page);
    await page.locator('#subject').fill('nobody-sub');
    await page.locator('#allow').click();
    await expect(page).toHaveURL(base + '/?login_error=unmapped');
    await expect(page.locator('#login-error')).toContainText('not mapped');
    expect(await sessionCookie(context)).toBeUndefined();
    expect(problems).toEqual([]);
  });

  test('a callback this browser did not start creates no session', async ({ page, context, browser }) => {
    const problems = watch(page);
    await page.goto('/login/callback?code=forged&state=forged');
    await expect(page).toHaveURL(base + '/?login_error=expired');
    expect(await sessionCookie(context)).toBeUndefined();

    // A real code and state from another browser's login: refused here,
    // because this browser's login cookie does not carry that state. The
    // issuer's redirect to the callback is caught before it is followed.
    const other = await browser.newContext();
    const p2 = await other.newPage();
    let callback = '';
    await p2.route(
      (u) => u.pathname === '/authorize',
      async (route) => {
        if (route.request().method() !== 'POST') return route.continue();
        const resp = await route.fetch({ maxRedirects: 0 });
        callback = resp.headers()['location'] ?? '';
        return route.abort();
      },
    );
    await p2.goto(base + '/');
    await p2.locator('#login').click();
    await p2.locator('#subject').fill(alice.sub);
    await p2.locator('#allow').click({ noWaitAfter: true });
    await expect.poll(() => callback).toContain(base + '/login/callback?code=');
    await other.close();
    // This browser has a login of its own under way, with its own state.
    await toIssuer(page);
    await page.goto(callback);
    await expect(page).toHaveURL(base + '/?login_error=expired');
    expect(await sessionCookie(context)).toBeUndefined();
    expect(problems).toEqual([]);
  });

  test('logout needs the CSRF token and ends the session', async ({ page, context }) => {
    const problems = watch(page);
    await login(page, alice);
    const session = await (await page.request.get('/web/api/session')).json();
    expect(session.logged_in).toBe(true);
    // No token, a wrong token, the right token from another origin: refused.
    expect((await page.request.post('/logout')).status()).toBe(403);
    expect((await page.request.post('/logout', { headers: { 'X-CSRF-Token': 'wrong' } })).status()).toBe(403);
    expect(
      (
        await page.request.post('/logout', {
          headers: { 'X-CSRF-Token': session.csrf_token, Origin: 'https://elsewhere.example.com' },
        })
      ).status(),
    ).toBe(403);
    expect((await page.request.get('/logout')).ok()).toBe(false);
    expect((await (await page.request.get('/web/api/session')).json()).logged_in).toBe(true);
    // The button.
    await page.goto('/');
    await page.locator('#logout').click();
    await expect(page.locator('#login')).toBeVisible();
    expect((await (await page.request.get('/web/api/session')).json()).logged_in).toBe(false);
    expect(await sessionCookie(context)).toBeUndefined();
    expect(problems).toEqual([]);
  });
});

test.describe('activity', () => {
  test('a user sees their own jobs and tasks, current and history, and their details @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'no htcondordb in this run');
    // The fixture's jobs are in the mirror only: the detail page's call to
    // the API for them answers 404, and the fixture has no task backend (501).
    const problems = watch(page, failedFetch(404, 501));
    await login(page, alice);
    await expect(page.getByRole('heading', { level: 1 })).toHaveText('Activity of alice');
    const cur = page.locator('#jobs-current');
    await expect(cur).toContainText('alice-simulation');
    await expect(cur).toContainText('alice-analysis');
    await expect(cur).toContainText('alice-held');
    const hist = page.locator('#jobs-history');
    await expect(hist).toContainText('alice-done');
    await expect(hist).toContainText('alice-failed');
    await expect(page.locator('#tasks-current')).toContainText('/home/alice/data');
    await expect(page.locator('#tasks-history')).toContainText('hello from alice');
    await expect(page.locator('#tasks-history')).toContainText('Error: permission denied');
    // Nobody else's, and not alice's own non-IRI job.
    const main = page.locator('main');
    await expect(main).not.toContainText('bob-');
    await expect(main).not.toContainText('alice-condor-submit');
    await expect(main).not.toContainText('case-folded-owner');
    const os = await owners(page);
    expect(os.length).toBe(8);
    expect(new Set(os)).toEqual(new Set(['alice']));
    await shot(page, '04-activity-alice');

    // A job's detail, by client navigation, then by a direct load.
    await page.locator('#jobs-history a', { hasText: '151.0' }).click();
    await expect(page).toHaveURL(base + '/activity/job/151.0');
    await expect(page.locator('#detail-title')).toContainText('Job 151.0');
    await expect(page.locator('#detail')).toContainText('Exit code');
    await expect(page.locator('#job-spec')).toContainText('/bin/hostname');
    await page.reload();
    await expect(page.locator('#detail-title')).toContainText('failed');
    await shot(page, '05-job-detail');

    // A task's detail with its result.
    await page.goto('/activity/task/' + aliceViewTask);
    await expect(page.locator('#detail-title')).toContainText('Task 152.0');
    await expect(page.locator('#task-output')).toHaveText('hello from alice');
    await expect(page.locator('#task-request')).toContainText('/home/alice/hello.txt');
    await shot(page, '06-task-detail');
    expect(problems).toEqual([]);
  });

  test("a second user sees none of the first user's items, in the UI or by URL @fixture", async ({ page }) => {
    test.skip(!expectActivity, 'no htcondordb in this run');
    const problems = watch(page, failedFetch(404, 501));
    await login(page, bob);
    await expect(page.locator('#jobs-current')).toContainText('bob-secret-job');
    await expect(page.locator('main')).not.toContainText('alice');
    expect(new Set(await owners(page))).toEqual(new Set(['bob']));
    await shot(page, '07-activity-bob');

    // alice's job and task by their URLs: not found, as if they did not exist.
    for (const p of ['/activity/job/151.0', '/activity/task/' + aliceViewTask]) {
      await page.goto(p);
      await expect(page.locator('#detail-error')).toContainText('No such job or task of yours');
      await expect(page.locator('main')).not.toContainText('hello from alice');
    }
    await shot(page, '08-detail-not-yours');
    for (const p of ['/web/api/activity/job/151.0', '/web/api/activity/task/' + aliceViewTask, '/web/api/activity/job/201.0']) {
      const r = await page.request.get(p);
      expect(r.status(), p).toBe(404);
      expect(await r.text()).not.toContain('alice');
    }
    // bob's own task is there.
    expect((await page.request.get('/web/api/activity/task/' + bobViewTask)).status()).toBe(200);
    expect(problems).toEqual([]);
  });
});

/** Submits a preset from the submit page; ends on the job's page. Returns its id. */
async function submitPreset(page: Page, preset: string, param?: number, project?: string): Promise<string> {
  await page.goto('/submit');
  await page.locator(`button.card[data-preset="${preset}"]`).click();
  if (param !== undefined) await page.locator('#js-param').fill(String(param));
  if (project) await page.locator('#js-project').selectOption(project);
  await page.locator('#js-submit').click();
  await expect(page).toHaveURL(new RegExp('/activity/job/[0-9]+\\.0\\?submitted=[0-9]+$'));
  return new URL(page.url()).pathname.split('/').pop()!;
}

test.describe('submit and test jobs', () => {
  test('a user submits a test job and follows it to its end @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'the fake compute backend runs in the fixture run');
    const problems = watch(page);
    await login(page, alice);
    await expect(page.locator('header nav')).toContainText('Submit a job');
    await page.goto('/submit');
    await expect(page.locator('#js-project option')).toHaveText(['(none)', 'alice-project', 'no-allocation']);
    await page.locator('button.card[data-preset="exit"]').click();
    await page.locator('#js-param').fill('3');
    await page.locator('#js-project').selectOption('alice-project');
    // The preview is what is sent.
    const preview = page.locator('#js-preview');
    await expect(preview).toContainText('X-IRI-Test-Job: 1');
    await expect(preview).toContainText('"exit 3"');
    await expect(preview).toContainText('"account": "alice-project"');
    await shot(page, '17-submit-form');
    await page.locator('#js-submit').click();
    await expect(page).toHaveURL(new RegExp('/activity/job/[0-9]+\\.0\\?submitted=[0-9]+$'));
    const id = new URL(page.url()).pathname.split('/').pop()!;
    // Followed live: queued, running, then failed with the code it exited with.
    await expect(page.locator('#detail-title .state')).toHaveText('failed', { timeout: 20_000 });
    await expect(page.locator('#detail')).toContainText('Exit code');
    await expect(page.locator('#detail')).toContainText('3');
    await expect(page.locator('.test-mark')).toHaveText('test');
    await shot(page, '18-test-job-finished');
    await page.goto('/activity');
    const row = page.locator('#jobs-history tr', { hasText: id });
    await expect(row).toContainText('iri-test-exit');
    await expect(row.locator('.test-mark')).toHaveText('test');
    expect(problems).toEqual([]);
  });

  test("a refused job shows the API's problem detail @fixture", async ({ page }) => {
    test.skip(!expectActivity, 'the fake compute backend runs in the fixture run');
    const problems = watch(page, failedFetch(403, 501));
    await login(page, alice);
    await page.goto('/submit');
    await page.locator('button.card[data-preset="hello"]').click();
    await page.locator('#js-project').selectOption('no-allocation');
    await page.locator('#js-submit').click();
    await expect(page.locator('#js-error')).toHaveText('No allocation: Allocation: project no-allocation has no allocation for this resource.');
    await expect(page).toHaveURL(base + '/submit');
    await shot(page, '19-submit-refused');
    expect(problems).toEqual([]);
  });

  test("another user can neither see nor cancel a user's job; no token without the CSRF token @fixture", async ({ page, browser }) => {
    test.skip(!expectActivity, 'the fake compute backend runs in the fixture run');
    const problems = watch(page);
    await login(page, alice);
    const id = await submitPreset(page, 'sleep', 300);
    await expect(page.locator('#detail-title .state')).toHaveText('active', { timeout: 20_000 });
    const info = await (await page.request.get('/web/api/info')).json();
    const res = info.resources.find((r: { kind: string }) => r.kind === 'compute').id;
    const status = `/api/v2/compute/status/${res}/${id}`;
    const cancelURL = `/api/v2/compute/cancel/${res}/${id}`;
    // bob, with his own session token, can neither read nor cancel it.
    const ctx = await browser.newContext();
    const bobPage = await ctx.newPage();
    await login(bobPage, bob);
    const btok = await mintToken(bobPage.request);
    const auth = (t: string) => ({ headers: { Authorization: 'Bearer ' + t } });
    expect((await bobPage.request.get(status, auth(btok))).status()).toBe(404);
    expect((await bobPage.request.delete(cancelURL, auth(btok))).status()).toBe(404);
    await bobPage.goto('/activity');
    await expect(bobPage.locator('main')).not.toContainText(id);
    await ctx.close();
    const atok = await mintToken(page.request);
    expect((await (await page.request.get(status, auth(atok))).json()).status.state).toBe('active');

    // A token mint without the CSRF token is refused, and the session
    // cookie alone is no credential for the API.
    expect((await page.request.post('/web/api/token')).status()).toBe(403);
    const before = (await (await page.request.get('/web/api/activity')).json()).rows.length;
    const r = await page.request.post(`/api/v2/compute/job/${res}`, { data: { name: 'x', executable: '/bin/true' } });
    expect(r.status()).toBe(401);
    expect((await page.request.delete(cancelURL)).status()).toBe(401);
    expect((await (await page.request.get('/web/api/activity')).json()).rows.length).toBe(before);

    // alice cancels it from its page.
    await page.locator('#cancel').click();
    await expect(page.locator('#detail-title .state')).toHaveText('canceled', { timeout: 20_000 });
    expect(problems).toEqual([]);
  });
});

test.describe('live updates', () => {
  test('the activity list and a detail page follow a job without a reload @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'the fake compute backend runs in the fixture run');
    const problems = watch(page);
    await login(page, alice);
    await expect(page.locator('#live')).toHaveAttribute('data-live', 'on');
    const tok = await mintToken(page.request);
    const info = await (await page.request.get('/web/api/info')).json();
    const res = info.resources.find((r: { kind: string }) => r.kind === 'compute').id;
    const r = await page.request.post(`/api/v2/compute/job/${res}`, {
      headers: { Authorization: 'Bearer ' + tok },
      data: { name: 'live-sleep', executable: '/bin/sleep', arguments: ['3'] },
    });
    expect(r.status()).toBe(200);
    const id = (await r.json()).id;
    // No reload: the stream brings it, then moves it to history.
    await expect(page.locator('#jobs-current')).toContainText('live-sleep', { timeout: 10_000 });
    await expect(page.locator('#jobs-history')).toContainText('live-sleep', { timeout: 15_000 });
    await expect(page.locator('#jobs-current')).not.toContainText('live-sleep');
    await shot(page, '20-activity-live');
    // A detail page follows too.
    const r2 = await page.request.post(`/api/v2/compute/job/${res}`, {
      headers: { Authorization: 'Bearer ' + tok },
      data: { name: 'live-exit', executable: '/bin/sh', arguments: ['-c', 'exit 4'] },
    });
    const id2 = (await r2.json()).id;
    await page.goto('/activity/job/' + id2);
    await expect(page.locator('#detail-title .state')).toHaveText('failed', { timeout: 15_000 });
    await expect(page.locator('#detail')).toContainText('4');
    await expect(page.locator('#api-answer')).toContainText(`/api/v2/compute/status/${res}/${id2}`);
    expect(id).not.toBe(id2);
    expect(problems).toEqual([]);
  });
});

test.describe('admin', () => {
  test('a non-administrator gets the 403 page and the routes answer 403', async ({ page }) => {
    const problems = watch(page, failedFetch(403));
    await login(page, alice);
    await expect(page.locator('header nav')).not.toContainText('Admin');
    await page.goto('/admin');
    await expect(page.locator('#forbidden')).toBeVisible();
    await expect(page.locator('main')).not.toContainText('bob');
    for (const p of ['/web/api/admin/overview', '/web/api/admin/activity', '/web/api/admin/activity?user=bob']) {
      expect((await page.request.get(p)).status(), p).toBe(403);
    }
    await shot(page, '09-admin-forbidden');
    expect(problems).toEqual([]);
  });

  test('an administrator sees activity across users @fixture', async ({ page }) => {
    const problems = watch(page);
    await login(page, ops);
    await expect(page.locator('header nav')).toContainText('Admin');
    await page.goto('/admin');
    await expect(page.getByRole('heading', { level: 1 })).toHaveText('Admin overview');
    await expect(page.locator('#health')).toContainText('schedd');
    await expect(page.locator('#health')).toContainText('htcondordb');
    if (expectActivity) {
      await expect(page.locator('#users tr[data-user="alice"]')).toBeVisible();
      await expect(page.locator('#users tr[data-user="bob"]')).toBeVisible();
      await expect(page.locator('#incidents')).toContainText('Scheduled maintenance');
      // Recent failures across users.
      await expect(page.locator('main')).toContainText('alice-failed');
      await shot(page, '10-admin-overview');
      await page.locator('#users tr[data-user="bob"] button').click();
      const panel = page.locator('#user-activity');
      await expect(panel.locator('tr[data-owner]').first()).toBeVisible();
      expect(new Set(await owners(page, '#user-activity'))).toEqual(new Set(['bob']));
      await expect(panel).toContainText('bob-secret-job');
      // A successful task's result is a user's file content: not shown.
      await expect(panel).not.toContainText("bob's private notes");
      await shot(page, '11-admin-user-activity');
    } else {
      await shot(page, '10-admin-overview');
    }
    expect(problems).toEqual([]);
  });
});

test.describe('documentation and API reference', () => {
  test("documentation renders with this deployment's values", async ({ page }) => {
    const problems = watch(page);
    const canonical = ['iri.example.org', 'ap.example.org', 'Example Facility'];
    const article = page.locator('article.doc');
    // The index, README.md.
    await page.goto('/docs');
    await expect(article.locator('h1')).toHaveText('htcondor-iri documentation');
    let text = await article.innerText();
    for (const c of canonical) expect(text).not.toContain(c);
    for (const v of [base, scheddHost, 'Web Test Facility']) expect(text).toContain(v);
    await shot(page, '12-docs-index');

    // A page by client-side navigation, then by a direct load of its URL
    // (the server maps /docs/<s>/<p> to the export's placeholder page).
    await article.getByRole('link', { name: 'Overview and concepts' }).click();
    await expect(page).toHaveURL(base + '/docs/using/overview');
    await expect(article.locator('h1')).toBeVisible();
    await page.reload();
    await expect(article.locator('h1')).toBeVisible();
    text = await article.innerText();
    for (const c of canonical) expect(text).not.toContain(c);
    for (const v of [base, scheddHost, 'Web Test Facility']) expect(text).toContain(v);
    await shot(page, '13-docs-page');

    // A link to a heading on another page.
    await page.goto('/docs/operating/configuration');
    await article.getByRole('link', { name: 'Issuer keys and algorithms' }).first().click();
    await expect(page).toHaveURL(base + '/docs/operating/offhost#issuer-keys-and-algorithms');
    await expect(page.locator('#issuer-keys-and-algorithms')).toBeInViewport();
    expect(await article.innerText()).not.toContain('iri.example.org');
    expect(problems).toEqual([]);
  });

  test('a missing docs page says so', async ({ page }) => {
    const problems = watch(page, failedFetch(404));
    await page.goto('/docs/using/no-such-page');
    await expect(page.getByText('No such page.')).toBeVisible();
    expect(problems).toEqual([]);
  });

  test('the API reference lists the served operations', async ({ page }) => {
    const problems = watch(page);
    const resp = await page.goto('/api-reference');
    const csp = resp!.headers()['content-security-policy'];
    expect(csp).toContain("connect-src 'self'");
    expect(csp).not.toContain('unsafe-eval');
    await expect(page.locator('#swagger .opblock').first()).toBeVisible({ timeout: 20_000 });
    expect(await page.locator('#swagger .opblock').count()).toBeGreaterThan(5);
    await expect(page.locator('#swagger .info .title')).toContainText('Web Test Facility IRI Facility API');
    await expect(page.locator('#swagger')).toContainText('/api/v2/facility');
    await shot(page, '14-api-reference');
    expect(problems).toEqual([]);
  });

  test("the API reference keeps Swagger UI's own look: the site's styles stop at it", async ({ page }) => {
    const problems = watch(page);
    await page.goto('/api-reference');
    const models = page.locator('#swagger section.models');
    await expect(models).toBeVisible({ timeout: 20_000 });
    await models.scrollIntoViewIfNeeded();
    // Schema names and their "Expand all" are Swagger's plain controls,
    // not the site's filled buttons.
    const names = models.locator('article button');
    expect(await names.count()).toBeGreaterThan(5);
    const accent = 'rgb(182, 31, 36)';
    const styles = await names.evaluateAll((els) =>
      els.slice(0, 20).map((el) => {
        const cs = getComputedStyle(el);
        return { bg: cs.backgroundColor, color: cs.color, padding: cs.paddingLeft, border: cs.borderTopWidth };
      }),
    );
    for (const st of styles) {
      expect(st.bg, 'schema control background').not.toBe(accent);
      expect(st.color, 'schema control text').not.toBe('rgb(255, 255, 255)');
      expect(st.border, 'schema control border').toBe('0px');
    }
    // No control in the reference takes the site's button colour; the
    // operations' summary rows and the Authorize button keep theirs.
    const filled = await page.locator('#swagger button').evaluateAll(
      (els, a) => els.filter((el) => getComputedStyle(el).backgroundColor === a).length,
      accent,
    );
    expect(filled).toBe(0);
    const link = await page.locator('#swagger .info a').first().evaluate((el) => getComputedStyle(el).color);
    expect(link).not.toBe(accent);
    // Expanding a schema shows its properties in Swagger's table.
    await names.first().click();
    await expect(models.locator('article').first().locator('.json-schema-2020-12-body, .model-box .model').first()).toBeVisible();
    await models.screenshot({ path: process.env.SCREENSHOT_DIR ? `${process.env.SCREENSHOT_DIR}/15-api-reference-schemas.png` : undefined });
    // An operation opened, with its parameters and responses.
    const op = page.locator('#swagger .opblock').first();
    await op.locator('.opblock-summary').click();
    await expect(op.locator('.opblock-body')).toBeVisible();
    const tryOut = op.locator('button.try-out__btn');
    await expect(tryOut).toBeVisible();
    expect(await tryOut.evaluate((el) => getComputedStyle(el).backgroundColor)).not.toBe(accent);
    await shot(page, '16-api-reference-operation');
    expect(problems).toEqual([]);
  });

  test('every page as an administrator: no CSP violation or console error', async ({ page }) => {
    const problems = watch(page);
    await login(page, ops);
    for (const p of ['/', '/activity', '/admin', '/docs', '/docs/using/overview', '/api-reference']) {
      const r = await page.goto(p);
      expect(r!.headers()['content-security-policy'], p).toContain("default-src 'self'");
      await expect(page.locator('main h1').first()).toBeVisible();
    }
    await expect(page.locator('#swagger .opblock').first()).toBeVisible({ timeout: 20_000 });
    expect(problems).toEqual([]);
  });
});

test.describe('submit page', () => {
  test('the examples are cards above the form, and one fills it @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'the fake compute backend runs in the fixture run');
    const problems = watch(page);
    await login(page, alice);
    await page.goto('/submit');
    const cards = page.locator('#js-presets button.card');
    await expect(cards).toHaveCount(3);
    for (const c of await cards.all()) await expect(c).toBeInViewport();
    const cardsBox = (await page.locator('#presets').boundingBox())!;
    const formBox = (await page.locator('#submit-form').boundingBox())!;
    expect(cardsBox.y + cardsBox.height).toBeLessThanOrEqual(formBox.y);
    await page.locator('button.card[data-preset="sleep"]').click();
    await expect(page.locator('button.card[data-preset="sleep"]')).toHaveAttribute('aria-pressed', 'true');
    await expect(page.locator('#js-executable')).toHaveValue('/bin/sleep');
    await expect(page.locator('#js-args input')).toHaveCount(1);
    await expect(page.locator('#js-args input').first()).toHaveValue('30');
    await page.locator('#js-param').fill('45');
    await expect(page.locator('#js-args input').first()).toHaveValue('45');
    await expect(page.locator('#js-test')).toBeChecked();
    // The JSON is there but closed until asked for.
    await expect(page.locator('#js-preview')).toBeHidden();
    await expect(page.locator('#js-preview')).toContainText('"/bin/sleep"');
    await page.locator('#js-preview-box summary').click();
    await expect(page.locator('#js-preview')).toBeVisible();
    // The advanced inputs are closed too.
    await expect(page.locator('#js-nodes')).toBeHidden();
    await shot(page, '21-submit-preset');
    expect(problems).toEqual([]);
  });

  test('environment variables are a list of names and values, checked before sending @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'the fake compute backend runs in the fixture run');
    const problems = watch(page);
    await login(page, alice);
    await page.goto('/submit');
    await page.locator('#js-executable').fill('/bin/env');
    await page.locator('#js-advanced summary').click();
    const env = page.locator('#js-env');
    await page.locator('#js-env-add').click();
    await page.locator('#js-env-add').click();
    await env.locator('[aria-label="Variable 1 name"]').fill('GREETING');
    await env.locator('[aria-label="Variable 1 value"]').fill('hello world');
    await env.locator('[aria-label="Variable 2 name"]').fill('2BAD');
    await expect(env).toContainText('do not start with a digit');
    await page.locator('#js-submit').click();
    await expect(page.locator('#js-error')).toHaveText('Check the fields marked above.');
    await expect(page).toHaveURL(base + '/submit');
    await env.locator('[aria-label="Variable 2 name"]').fill('GREETING');
    await expect(env).toContainText('GREETING is given twice');
    await shot(page, '22-submit-env-errors');
    await page.locator('[aria-label="Remove variable 2"]').click();
    await expect(env.locator('.row-problem')).toHaveCount(0);
    await expect(page.locator('#js-preview')).toContainText('"GREETING": "hello world"');
    expect(problems).toEqual([]);
  });

  test('a missing executable and bad numbers are marked at their fields @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'the fake compute backend runs in the fixture run');
    const problems = watch(page);
    await login(page, alice);
    await page.goto('/submit');
    await page.locator('#js-submit').click();
    await expect(page.locator('#js-executable-problem')).toHaveText('Give the program to run.');
    await page.locator('#js-memory').fill('0');
    await expect(page.locator('#js-memory-problem')).toHaveText('At least 1.');
    await page.locator('#js-memory').fill('2048');
    await expect(page.locator('#js-memory-problem')).toHaveCount(0);
    await expect(page.locator('#js-memory')).not.toHaveAttribute('aria-invalid', 'true');
    expect(problems).toEqual([]);
  });

  test('the directory is chosen by browsing, which offers only directories alice can list @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'the fake compute backend runs in the fixture run');
    const problems = watch(page);
    const log = await installMockFS(page, aliceTree());
    await login(page, alice);
    await page.goto('/submit');
    await expect(page.locator('#js-directory')).toHaveValue('/home/alice');
    await expect(page.locator('#js-directory')).toHaveAttribute('readonly', '');
    await page.locator('#js-browse').click();
    const dlg = page.locator('#dir-picker');
    await expect(dlg).toBeVisible();
    await expect(dlg.locator('li[data-name="data"] button')).toBeVisible();
    // bob's directory is shown as closed; files and the link out are not offered.
    await expect(dlg.locator('li[data-name="private"]')).toHaveAttribute('data-access', 'no');
    await expect(dlg.locator('li[data-name="private"] button')).toHaveCount(0);
    await expect(dlg.locator('li[data-name="notes.txt"], li[data-name="outside"]')).toHaveCount(0);
    // The root, which alice cannot list, is not a link.
    await expect(dlg.locator('#dir-picker-path [data-crumb-closed="/home"]')).toBeVisible();
    await expect(dlg.locator('#dir-picker-path button[data-crumb="/home"]')).toHaveCount(0);
    await dlg.locator('li[data-name="data"] button').click();
    await expect(dlg.locator('#dir-picker-path .here')).toHaveText('data');
    await shot(page, '23-submit-directory-picker');
    await dlg.locator('#dir-picker-choose').click();
    await expect(dlg).toBeHidden();
    await expect(page.locator('#js-directory')).toHaveValue('/home/alice/data');
    await expect(page.locator('#js-preview')).toContainText('"directory": "/home/alice/data"');
    expect(log.listed).not.toContain('/home/alice/private');
    expect(problems).toEqual([]);
  });

  test('input files dragged onto the drop zone are uploaded into the directory before the job @fixture', async ({ page, browserName }) => {
    test.skip(!expectActivity, 'the fake compute backend runs in the fixture run');
    test.skip(browserName !== 'chromium', 'a real drag needs Chromium input events');
    const problems = watch(page);
    const log = await installMockFS(page, aliceTree());
    await login(page, alice);
    await page.goto('/submit');
    await expect(page.locator('#js-directory')).toHaveValue('/home/alice');
    await page.locator('button.card[data-preset="hello"]').click();
    const local = fs.mkdtempSync(path.join(os.tmpdir(), 'iri-submit-drop-'));
    const file = path.join(local, 'input-a.txt');
    fs.writeFileSync(file, 'dropped\n');
    // A real drag of a file, through the browser's input pipeline.
    const cdp = await page.context().newCDPSession(page);
    const zone = page.locator('#js-drop');
    await zone.scrollIntoViewIfNeeded();
    const box = (await zone.boundingBox())!;
    const at = { x: box.x + box.width / 2, y: box.y + box.height / 2 };
    const data = { items: [], files: [file], dragOperationsMask: 1 };
    await cdp.send('Input.dispatchDragEvent', { type: 'dragEnter', ...at, data });
    await cdp.send('Input.dispatchDragEvent', { type: 'dragOver', ...at, data });
    await expect(zone).toHaveClass(/over/);
    await shot(page, '24-submit-drag-over');
    await cdp.send('Input.dispatchDragEvent', { type: 'drop', ...at, data });
    await expect(zone).not.toHaveClass(/over/);
    const item = page.locator('#js-input-progress li[data-file="input-a.txt"]');
    await expect(item).toContainText('8 bytes');
    await page.locator('#js-submit').click();
    await expect(page).toHaveURL(/\/activity\/job\/[0-9]+\.0\?submitted=/);
    expect(log.uploaded).toEqual(['/home/alice/input-a.txt']);
    fs.rmSync(local, { recursive: true, force: true });
    expect(problems).toEqual([]);
  });

  test('after submit the job page waits for the job, with no error shown @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'the fake compute backend runs in the fixture run');
    const problems = watch(page, failedFetch(404));
    // Record whether an error ever appears, however briefly.
    await page.addInitScript(() => {
      const w = window as unknown as { errorSeen: boolean; pendingSeen: boolean };
      w.errorSeen = false;
      w.pendingSeen = false;
      new MutationObserver(() => {
        if (document.querySelector('#detail-error')) w.errorSeen = true;
        if (document.querySelector('#detail-pending')) w.pendingSeen = true;
      }).observe(document, { childList: true, subtree: true });
    });
    // The mirror has not caught up: its first answers for the job are 404.
    let misses = 0;
    await page.route('**/web/api/activity/job/*', async (route) => {
      if (misses < 3) {
        misses++;
        return route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify({ error: 'No such job or task of yours.' }) });
      }
      return route.continue();
    });
    await login(page, alice);
    const id = await submitPreset(page, 'hello');
    await expect(page.locator('#detail-pending')).toBeVisible();
    await shot(page, '25-job-pending');
    await expect(page.locator('#detail-title')).toContainText('Job ' + id, { timeout: 20_000 });
    expect(misses).toBe(3);
    const seen = await page.evaluate(() => {
      const w = window as unknown as { errorSeen: boolean; pendingSeen: boolean };
      return { errorSeen: w.errorSeen, pendingSeen: w.pendingSeen };
    });
    expect(seen.pendingSeen).toBe(true);
    expect(seen.errorSeen).toBe(false);
    expect(problems).toEqual([]);
  });
});

test.describe('files page', () => {
  test('only listable directories are offered, and an empty file is 0 bytes', async ({ page }) => {
    const problems = watch(page);
    const log = await installMockFS(page, aliceTree());
    await login(page, alice);
    await page.goto('/files');
    const list = page.locator('#fb-list');
    await expect(list.locator('tr[data-name="data"]')).toBeVisible();
    // Directories alice cannot list are not links.
    await expect(list.locator('tr[data-name="data"] .fb-open')).toBeVisible();
    await expect(list.locator('tr[data-name="private"]')).toHaveAttribute('data-access', 'no');
    await expect(list.locator('tr[data-name="private"] .fb-open')).toHaveCount(0);
    await expect(list.locator('tr[data-name="private"]')).toContainText('no access');
    await expect(list.locator('tr[data-name="outside"] .fb-open')).toHaveCount(0);
    await expect(list.locator('tr[data-name="outside"]')).toContainText('link outside');
    // The root, which cannot be listed, is no breadcrumb link, and there is no way up to it.
    await expect.poll(() => log.listed.includes('/home')).toBe(true);
    await expect(page.locator('#fb-path [data-crumb-closed="/home"]')).toBeVisible();
    await expect(page.locator('#fb-path button')).toHaveCount(0);
    await expect(page.locator('#fb-up')).toHaveCount(0);
    // Sizes: an empty file is 0 bytes, nowhere "no limit".
    await expect(list.locator('tr[data-name="empty.txt"] td').nth(1)).toHaveText('0 bytes');
    await expect(list.locator('tr[data-name="notes.txt"] td').nth(1)).toHaveText('12 bytes');
    await list.locator('tr[data-name="empty.txt"]').click();
    await expect(page.locator('#fb-size')).toHaveText('0 bytes');
    await page.locator('#fb-viewer .fb-view').click();
    await expect(page.locator('#fb-view')).toContainText('The file is empty.');
    await expect(page.locator('#fb-dir, #fb-viewer')).not.toContainText(['no limit']);
    await shot(page, '26-files-home');

    // A directory only a group may list is listed before the page moves;
    // refused, the page stays where it was and marks it.
    await list.locator('tr[data-name="shared"] .fb-open').click();
    await expect(page.locator('#fb-error')).toContainText('/home/alice/shared cannot be listed');
    await expect(page.locator('#fb-path .here')).toHaveText('alice');
    await expect(list.locator('tr[data-name="shared"]')).toHaveAttribute('data-access', 'no');
    await expect(list.locator('tr[data-name="shared"] .fb-open')).toHaveCount(0);

    // Into data and back by the breadcrumb.
    await list.locator('tr[data-name="data"] .fb-open').click();
    await expect(page.locator('#fb-path .here')).toHaveText('data');
    await expect(list.locator('tr[data-name="blob.bin"] td').nth(1)).toHaveText('1.5 KiB');
    await expect(page.locator('#fb-up')).toBeVisible();
    await page.locator('#fb-path button[data-crumb="/home/alice"]').click();
    await expect(page.locator('#fb-path .here')).toHaveText('alice');
    // The file panel is a panel of its own beside the listing.
    await list.locator('tr[data-name="notes.txt"]').click();
    await page.locator('#fb-viewer .fb-view').click();
    await expect(page.locator('#fb-view pre')).toHaveText('hello notes\n');
    const dirBox = (await page.locator('#fb-dir').boundingBox())!;
    const viewBox = (await page.locator('#fb-viewer').boundingBox())!;
    expect(viewBox.x).toBeGreaterThanOrEqual(dirBox.x + dirBox.width);
    await shot(page, '27-files-viewer');
    // Every listing the page asked for was of a path it offered.
    for (const p of log.listed) expect(['/home', '/home/alice', '/home/alice/shared', '/home/alice/data']).toContain(p);
    expect(problems).toEqual([]);
  });
});

test.describe('activity tables', () => {
  test('the tables sort by column and filter by text @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'no htcondordb in this run');
    const problems = watch(page, failedFetch(404, 501));
    await login(page, alice);
    const hist = page.locator('#jobs-history');
    await expect(hist).toContainText('alice-done');
    const ids = () => hist.locator('tbody tr').evaluateAll((rows) => rows.map((r) => r.getAttribute('data-id')));
    const before = await ids();
    expect(before.length).toBeGreaterThanOrEqual(2);
    await hist.locator('th[data-col="what"] button').click();
    await expect(hist.locator('th[data-col="what"]')).toHaveAttribute('aria-sort', 'ascending');
    const names = () => hist.locator('tbody tr td:nth-child(2)').allInnerTexts();
    const asc = await names();
    expect(asc).toEqual([...asc].sort((a, b) => a.localeCompare(b, undefined, { numeric: true })));
    await hist.locator('th[data-col="what"] button').click();
    await expect(hist.locator('th[data-col="what"]')).toHaveAttribute('aria-sort', 'descending');
    expect(await names()).toEqual([...asc].reverse());
    // One filter box narrows every table.
    await page.locator('#activity-filter').fill('alice-failed');
    await expect(hist.locator('tbody tr')).toHaveCount(1);
    await expect(hist).toContainText('alice-failed');
    await expect(page.locator('#jobs-current tbody tr')).toHaveCount(0);
    await expect(page.locator('#jobs-current')).toContainText('No rows match');
    await page.locator('#activity-filter').fill('');
    expect((await ids()).length).toBe(before.length);
    expect(problems).toEqual([]);
  });

  test('a job specification reads as labelled fields, the JSON behind a disclosure @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'no htcondordb in this run');
    const problems = watch(page, failedFetch(404, 501));
    await login(page, alice);
    await page.goto('/activity/job/151.0');
    const view = page.locator('#job-spec-view');
    await expect(view.locator('[data-field="Executable"] dd')).toHaveText('/bin/hostname');
    await expect(page.locator('#job-spec')).toBeHidden();
    await page.locator('#job-spec-json summary').click();
    await expect(page.locator('#job-spec')).toBeVisible();
    expect(problems).toEqual([]);
  });

  test('a running job updates in place: its row is not redrawn and the columns keep their widths @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'the fake compute backend runs in the fixture run');
    const problems = watch(page);
    await login(page, alice);
    await expect(page.locator('#live')).toHaveAttribute('data-live', 'on');
    const tok = await mintToken(page.request);
    const info = await (await page.request.get('/web/api/info')).json();
    const res = info.resources.find((r: { kind: string }) => r.kind === 'compute').id;
    const r = await page.request.post(`/api/v2/compute/job/${res}`, {
      headers: { Authorization: 'Bearer ' + tok },
      data: { name: 'steady-sleep', executable: '/bin/sleep', arguments: ['30'] },
    });
    const id = (await r.json()).id;
    const row = page.locator(`#jobs-current tr[data-id="${id}"]`);
    await expect(row).toBeVisible({ timeout: 10_000 });
    const widths = () => page.locator('#jobs-current th').evaluateAll((ths) => ths.map((th) => Math.round(th.getBoundingClientRect().width)));
    const w0 = await widths();
    await row.evaluate((el) => ((el as unknown as { mark: number }).mark = 42));
    // The fake backend starts it a moment later: queued, then active.
    await expect(row.locator('.state')).toHaveText('active', { timeout: 15_000 });
    expect(await row.evaluate((el) => (el as unknown as { mark?: number }).mark)).toBe(42);
    expect(await widths()).toEqual(w0);
    expect(problems).toEqual([]);
  });

  test('a job leaves the queue for history whatever order the stream gives the two events @fixture', async ({ page }) => {
    test.skip(!expectActivity, 'no htcondordb in this run');
    const problems = watch(page, failedFetch(404, 501));
    const queued = { kind: 'job', id: '777.0', owner: 'alice', name: 'order-test', state: 'active', submitted: 1_900_000_000, started: 1_900_000_010, in_queue: true };
    const done = { ...queued, state: 'completed', exit_code: 0, finished: 1_900_000_100, in_queue: false };
    for (const order of [
      // History first, then the queue's last update and its removal.
      ['row:' + JSON.stringify({ type: 'row', row: done }), 'row:' + JSON.stringify({ type: 'row', row: { ...queued, state: 'completed' } }), 'gone:' + JSON.stringify({ type: 'gone', kind: 'job', id: '777.0' })],
      // The removal first, then history.
      ['gone:' + JSON.stringify({ type: 'gone', kind: 'job', id: '777.0' }), 'row:' + JSON.stringify({ type: 'row', row: done })],
      // Only the removal: the job moves to history with its last state until its record comes.
      ['gone:' + JSON.stringify({ type: 'gone', kind: 'job', id: '777.0' })],
    ]) {
      const onlyGone = order.length === 1;
      await page.unrouteAll();
      await page.route('**/web/api/activity', async (route) => {
        const resp = await route.fetch();
        const body = await resp.json();
        body.rows = [queued, ...body.rows];
        await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
      });
      let sent = false;
      await page.route('**/web/api/events', (route) => {
        const events = sent ? [] : order;
        sent = true;
        const text = 'retry: 600000\n\n' + events.map((e, i) => `id: t-${i}\nevent: ${e.slice(0, e.indexOf(':'))}\ndata: ${e.slice(e.indexOf(':') + 1)}\n\n`).join('');
        return route.fulfill({ status: 200, headers: { 'Content-Type': 'text/event-stream' }, body: text });
      });
      if (await page.locator('#whoami').isVisible()) await page.goto('/activity');
      else await login(page, alice);
      const hist = page.locator('#jobs-history');
      await expect(hist.locator('tr[data-id="777.0"]')).toBeVisible({ timeout: 10_000 });
      await expect(page.locator('#jobs-current tr[data-id="777.0"]')).toHaveCount(0);
      // Its last known state until the history record arrives.
      await expect(hist.locator('tr[data-id="777.0"] .state')).toHaveText(onlyGone ? 'active' : 'completed');
      if (onlyGone) await expect(hist.locator('tr[data-id="777.0"]')).toContainText('leaving the queue');
    }
    await shot(page, '28-activity-left-queue');
    expect(problems).toEqual([]);
  });
});

import { expect, test, type BrowserContext, type Page } from '@playwright/test';
import * as fs from 'node:fs';
import * as path from 'node:path';

// The web interface in a real browser against the real Go server and a
// stub OIDC issuer (test/webui/run.sh starts both). Every test watches
// the console: a Content-Security-Policy violation, an uncaught page
// error or an unexpected console error fails it.
//
// EXPECT_ACTIVITY=1 means the server reads test/webui/fixture.json (or a
// real htcondordb with the same users' jobs): alice and bob each have IRI
// jobs and tasks, in the queue and in history. Otherwise activity is
// unavailable and the tests that need it are skipped.

const base = process.env.BASE_URL!;
const issuer = process.env.ISSUER_URL!;
const shots = process.env.SCREENSHOT_DIR;
const expectActivity = process.env.EXPECT_ACTIVITY === '1';

// Fixture identities (test/webui/run.sh maps them).
const alice = { sub: 'alice-sub', user: 'alice' };
const bob = { sub: 'bob-sub', user: 'bob' };
const ops = { sub: 'ops-sub', user: 'ops' }; // IRI_WEB_ADMINS

// Fixture items (test/webui/fixture.json).
const aliceViewTask = '152.0-00000000000000000000000000125de8';
const bobViewTask = '251.0-000000000000000000000000001e5455';

test.beforeAll(() => {
  if (!base || !issuer) throw new Error('BASE_URL and ISSUER_URL must be set (test/webui/run.sh sets them)');
  if (shots) fs.mkdirSync(shots, { recursive: true });
});

/**
 * Collects problems on page: CSP violations, page errors, and console
 * errors other than the failed fetches allow matches (an expected 401,
 * 403 or 404 shows as "Failed to load resource").
 */
function watch(page: Page, allow?: RegExp): string[] {
  const problems: string[] = [];
  // Without htcondordb the activity reads answer 503 and the pages say so.
  const unavailable = expectActivity ? undefined : failedFetch(503);
  page.on('console', (m) => {
    const t = m.text();
    if (/Content Security Policy|Refused to/i.test(t)) problems.push('CSP: ' + t);
    else if (m.type() === 'error' && !allow?.test(t) && !unavailable?.test(t)) problems.push('console error: ' + t);
  });
  page.on('pageerror', (e) => problems.push('pageerror: ' + e.message));
  return problems;
}

const failedFetch = (...codes: number[]) =>
  new RegExp(`Failed to load resource: the server responded with a status of (${codes.join('|')})`);

async function shot(page: Page, name: string) {
  if (shots) await page.screenshot({ path: path.join(shots, name + '.png'), fullPage: true });
}

const escapeRE = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');

/** Starts a login from the home page and stops at the issuer's sign-in page. */
async function toIssuer(page: Page) {
  await page.goto('/');
  await page.locator('#login').click();
  await expect(page).toHaveURL(new RegExp('^' + escapeRE(issuer) + '/authorize\\?'));
}

/** Logs in through the issuer's sign-in page; ends on /activity. */
async function login(page: Page, who: { sub: string; user: string }) {
  await toIssuer(page);
  await page.locator('#subject').fill(who.sub);
  await page.locator('#allow').click();
  await expect(page).toHaveURL(base + '/activity');
  await expect(page.locator('#whoami')).toHaveText(who.user);
}

async function sessionCookie(ctx: BrowserContext) {
  return (await ctx.cookies(base)).find((c) => c.name === '__Host-iri_session');
}

async function owners(page: Page, scope = 'main'): Promise<string[]> {
  return page.locator(`${scope} tr[data-owner]`).evaluateAll((rows) => rows.map((r) => r.getAttribute('data-owner') ?? ''));
}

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
          headers: { 'X-CSRF-Token': session.csrf_token, Origin: 'https://evil.example.com' },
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
  test('a user sees their own jobs and tasks, current and history, and their details', async ({ page }) => {
    test.skip(!expectActivity, 'no htcondordb in this run');
    const problems = watch(page);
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

  test("a second user sees none of the first user's items, in the UI or by URL", async ({ page }) => {
    test.skip(!expectActivity, 'no htcondordb in this run');
    const problems = watch(page, failedFetch(404));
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

  test('an administrator sees activity across users', async ({ page }) => {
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
    for (const v of [base, 'ap.webtest.test', 'Web Test Facility']) expect(text).toContain(v);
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
    for (const v of [base, 'ap.webtest.test', 'Web Test Facility']) expect(text).toContain(v);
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

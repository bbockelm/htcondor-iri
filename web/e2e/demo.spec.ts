import { expect, test, type Page } from '@playwright/test';

import { escapeRE, failedFetch, mintToken, owners, shot, watch } from './common';

// `htcondor-iri demo -seed`, logged into through its own OIDC provider.
// internal/demo's TestDemo starts the demo and runs this spec with
// BASE_URL, DEMO_PASSWORD, DEMO_USER (a user who is not the admin) and
// DEMO_ADMIN set.

const base = process.env.BASE_URL!;
const password = process.env.DEMO_PASSWORD!;
const user = process.env.DEMO_USER!;
const admin = process.env.DEMO_ADMIN!;

test.beforeAll(() => {
  if (!base || !password || !user || !admin) {
    throw new Error('BASE_URL, DEMO_PASSWORD, DEMO_USER and DEMO_ADMIN must be set (internal/demo TestDemo sets them)');
  }
});
// The seeded jobs reach htcondordb, and the activity pages, within seconds.
test.describe.configure({ timeout: 180_000 });

/**
 * Waits until the page has no request in flight. Leaving a page while
 * Next.js prefetches its links aborts them, and WebKit reports each aborted
 * fetch as a page error ("... due to access control checks").
 */
const settled = (page: Page) => page.waitForLoadState('networkidle');

/** Logs in as who through the demo's sign-in page; ends on /activity. */
async function login(page: Page, who: string) {
  await page.goto('/');
  await page.locator('#login').click();
  await expect(page).toHaveURL(new RegExp('^' + escapeRE(base) + '/idp/authorize\\?'));
  await page.locator('#user-' + who).check();
  await page.locator('#password').fill(password);
  await page.locator('#sign-in').click();
  await expect(page).toHaveURL(base + '/activity');
  await expect(page.locator('#whoami')).toHaveText(who);
}

test('a wrong password is refused at the sign-in page', async ({ page }) => {
  const problems = watch(page, failedFetch(401));
  await page.goto('/');
  await page.locator('#login').click();
  await page.locator('#user-' + user).check();
  await page.locator('#password').fill(password + '-wrong');
  await page.locator('#sign-in').click();
  await expect(page.locator('#error')).toContainText('wrong password');
  await expect(page).toHaveURL(new RegExp('^' + escapeRE(base) + '/idp/authorize'));
  expect((await page.context().cookies(base)).filter((c) => /iri_session$/.test(c.name))).toEqual([]);
  await shot(page, 'demo-01-wrong-password');
  expect(problems).toEqual([]);
});

test('a demo user logs in and sees only her own seeded jobs and tasks', async ({ page }) => {
  const problems = watch(page);
  await login(page, user);
  await expect(page.locator('header nav')).not.toContainText('Admin');
  // The demo's front end hands out the server's __Host- session cookie as
  // iri-demo-iri_session, without Secure: plain http on localhost.
  const session = (await page.context().cookies(base)).find((c) => c.name === 'iri-demo-iri_session');
  expect(session?.httpOnly).toBe(true);
  expect(session?.secure).toBe(false);
  await expect(async () => {
    await settled(page);
    await page.reload();
    await expect(page.locator('main')).toContainText('seed-hello', { timeout: 1_000 });
    await expect(page.locator('main')).toContainText('seed-sleeper', { timeout: 1_000 });
    await expect(page.locator('#tasks-current, #tasks-history').first()).toContainText('mkdir', { timeout: 1_000 });
  }).toPass({ intervals: [1_000, 2_000], timeout: 120_000 });
  expect(new Set(await owners(page))).toEqual(new Set([user]));
  await shot(page, 'demo-02-activity');
  expect(problems).toEqual([]);
});

test('the demo admin sees every user', async ({ page }) => {
  const problems = watch(page);
  await login(page, admin);
  await expect(page.locator('header nav')).toContainText('Admin');
  await settled(page);
  await page.goto('/admin');
  await expect(page.locator('#health')).toContainText('schedd');
  await expect(page.locator('#health')).toContainText('htcondordb');
  await expect(async () => {
    await settled(page);
    await page.reload();
    await expect(page.locator(`#users tr[data-user="${admin}"]`)).toBeVisible({ timeout: 1_000 });
    await expect(page.locator(`#users tr[data-user="${user}"]`)).toBeVisible({ timeout: 1_000 });
  }).toPass({ intervals: [1_000, 2_000], timeout: 120_000 });
  await shot(page, 'demo-03-admin');
  expect(problems).toEqual([]);
});

test("the documentation shows the demo's own URL", async ({ page }) => {
  const problems = watch(page);
  await page.goto('/docs');
  const text = await page.locator('article.doc').innerText();
  expect(text).toContain(base);
  expect(text).toContain('HTCondor Demo');
  for (const c of ['iri.example.org', 'Example Facility']) expect(text).not.toContain(c);
  expect(problems).toEqual([]);
});

test('a test job runs on the demo pool as the user, shows in the activity, and is hers alone', async ({ page, browser }) => {
  // The job's page may load before htcondordb has the job (404); the
  // stream brings it.
  const problems = watch(page, failedFetch(404));
  // Whether the job page ever shows an error, however briefly: it waits
  // for htcondordb to have the job instead.
  await page.addInitScript(() => {
    const w = window as unknown as { errorSeen: boolean };
    w.errorSeen = false;
    new MutationObserver(() => {
      if (document.querySelector('#detail-error')) w.errorSeen = true;
    }).observe(document, { childList: true, subtree: true });
  });
  await login(page, user);
  await settled(page);
  await page.goto('/submit');
  await page.locator('button.card[data-preset="hello"]').click();
  await expect(page.locator('#js-directory')).not.toHaveValue('');
  await page.locator('#js-submit').click();
  await expect(page).toHaveURL(new RegExp('/activity/job/[0-9]+\\.0\\?submitted=[0-9]+$'));
  const id = new URL(page.url()).pathname.split('/').pop()!;
  await expect(page.locator('#detail-title .state')).toHaveText('completed', { timeout: 150_000 });
  await expect(page.locator('#detail')).toContainText('Exit code');
  expect(await page.evaluate(() => (window as unknown as { errorSeen: boolean }).errorSeen)).toBe(false);
  await shot(page, 'demo-04-test-job');
  const info = await (await page.request.get('/web/api/info')).json();
  const res = info.resources.find((r: { kind: string }) => r.kind === 'compute').id;
  const status = `/api/v2/compute/status/${res}/${id}`;
  const auth = (t: string) => ({ headers: { Authorization: 'Bearer ' + t } });

  // No token without the CSRF token.
  expect((await page.request.post('/web/api/token')).status()).toBe(403);

  // The admin, with her own session token, can neither read nor cancel it.
  const ctx = await browser.newContext();
  const other = await ctx.newPage();
  await login(other, admin);
  await settled(other);
  const tok = await mintToken(other.request);
  expect((await other.request.get(status, auth(tok))).status()).toBe(404);
  expect((await other.request.delete(`/api/v2/compute/cancel/${res}/${id}`, auth(tok))).status()).toBe(404);
  await ctx.close();

  // In her activity, marked as a test job, once htcondordb has it.
  await expect(async () => {
    await settled(page);
    await page.goto('/activity');
    const row = page.locator('tr', { hasText: id });
    await expect(row.locator('.test-mark')).toHaveText('test', { timeout: 1_000 });
  }).toPass({ intervals: [1_000, 2_000], timeout: 120_000 });
  expect(problems).toEqual([]);
});

test('a running job moves from the queue to history without a reload', async ({ page }) => {
  const problems = watch(page);
  await login(page, user);
  await expect(page.locator('#live')).toHaveAttribute('data-live', 'on');
  const tok = await mintToken(page.request);
  const auth = { headers: { Authorization: 'Bearer ' + tok } };
  const info = await (await page.request.get('/web/api/info')).json();
  const res = info.resources.find((r: { kind: string }) => r.kind === 'compute').id;
  const fsID = info.resources.find((r: { kind: string }) => r.kind === 'filesystem').id;
  const home = (await (await page.request.get(`/api/v2/storage/locations/${fsID}`, auth)).json())[0].path;
  const r = await page.request.post(`/api/v2/compute/job/${res}`, {
    ...auth,
    data: { name: 'demo-live-sleep', executable: '/bin/sleep', arguments: ['3'], directory: home },
  });
  expect(r.status()).toBe(200);
  const id = (await r.json()).id;
  // The page is not reloaded: the stream brings the job, then moves it.
  await expect(page.locator(`#jobs-current tr[data-id="${id}"]`)).toBeVisible({ timeout: 60_000 });
  await expect(page.locator(`#jobs-history tr[data-id="${id}"]`)).toBeVisible({ timeout: 120_000 });
  await expect(page.locator(`#jobs-current tr[data-id="${id}"]`)).toHaveCount(0);
  await expect(page.locator(`#jobs-history tr[data-id="${id}"] .state`)).toHaveText('completed', { timeout: 60_000 });
  await shot(page, 'demo-05-left-queue');
  expect(problems).toEqual([]);
});

test('the file browser lists the home directory, with an empty file as 0 bytes', async ({ page }) => {
  const problems = watch(page);
  await login(page, user);
  await settled(page);
  await page.goto('/files');
  // The seeded hello job wrote nothing to standard error.
  const err = page.locator('#fb-list tr[data-name="seed-hello.err"]');
  await expect(err).toBeVisible({ timeout: 60_000 });
  await expect(err.locator('td').nth(1)).toHaveText('0 bytes');
  await err.click();
  await expect(page.locator('#fb-size')).toHaveText('0 bytes');
  await expect(page.locator('#fb-path .here')).toHaveText(user);
  await shot(page, 'demo-06-files');
  expect(problems).toEqual([]);
});

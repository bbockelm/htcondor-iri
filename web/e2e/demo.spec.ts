import { expect, test, type Page } from '@playwright/test';

import { escapeRE, failedFetch, owners, shot, watch } from './common';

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

import { expect, test } from '@playwright/test';

import { alice, expectActivity, failedFetch, login, ops, scheddHost, setup, shot, watch } from './common';

// The server info page (app/info/page.tsx): the version, the facility and
// schedd, and how up to date the job lists are; htcondordb's report for
// administrators. The fixture server (EXPECT_ACTIVITY=1) reports a job
// list 2 seconds behind; `serve` without a schedd can read neither the
// schedd nor htcondordb.

test.beforeAll(setup);

test('logged out, the info page offers login and its route answers 401', async ({ page }) => {
  const problems = watch(page, failedFetch(401));
  await page.goto('/info');
  await expect(page.getByText("to see this server's version and status")).toBeVisible();
  await expect(page.locator('header nav')).not.toContainText('Server info');
  await expect(page.locator('#nav-version')).toHaveCount(0);
  expect((await page.request.get('/web/api/server')).status()).toBe(401);
  expect(problems).toEqual([]);
});

test('a user sees the version, the facility and how up to date the job lists are', async ({ page }) => {
  const problems = watch(page);
  await login(page, alice);
  await expect(page.locator('#nav-version')).toHaveText(/^htcondor-iri \S+$/);
  await page.locator('header nav').getByRole('link', { name: 'Server info' }).click();
  await expect(page).toHaveURL(/\/info$/);
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Server info');
  const version = (await page.locator('#nav-version').innerText()).replace('htcondor-iri ', '');
  await expect(page.locator('#server-version')).toHaveText(version);
  await expect(page.locator('#server')).toContainText(/go\d/);
  await expect(page.locator('#facility')).toContainText('Web Test Facility');
  await expect(page.locator('#facility')).toContainText('HTCondor Access Point');
  const state = page.locator('#job-list-state');
  if (expectActivity) {
    await expect(page.locator('#schedd-name')).toHaveText(scheddHost);
    await expect(page.locator('#facility')).toContainText('25.0.0');
    await expect(state).toHaveAttribute('data-state', 'current');
    await expect(state).toHaveText('Up to date');
    await expect(page.locator('#job-list')).toContainText('2s behind the queue');
  } else {
    // No schedd: neither it nor htcondordb can be reached.
    await expect(state).toHaveAttribute('data-state', 'unavailable');
    await expect(page.locator('#facility')).toContainText('Cannot be reached right now');
  }
  // htcondordb's report is for administrators.
  await expect(page.locator('#mirror')).toHaveCount(0);
  const body = await (await page.request.get('/web/api/server')).text();
  expect(body).not.toContain('"mirror"');
  await shot(page, 'info-01-user');
  expect(problems).toEqual([]);
});

test("an administrator also sees htcondordb's report", async ({ page }) => {
  const problems = watch(page);
  await login(page, ops);
  await page.goto('/info');
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Server info');
  if (expectActivity) {
    const m = page.locator('#mirror');
    await expect(m).toContainText('htcondordb@ap.webtest.test');
    await expect(m).toContainText(scheddHost);
    await expect(m).toContainText('Read to the end');
    await expect(page.locator('#mirror-other-schedd')).toHaveCount(0);
  } else {
    await expect(page.locator('#mirror-error')).toBeVisible();
  }
  await shot(page, 'info-02-admin');
  expect(problems).toEqual([]);
});

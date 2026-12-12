import { expect, test, type Page } from '@playwright/test';

import { alice, expectActivity, failedFetch, login, ops, setup, shot, watch } from './common';

// The dashboard sections of the home and admin pages
// (components/Dashboard.tsx, components/AdminDashboard.tsx). With the
// fixture (EXPECT_ACTIVITY=1) they show its jobs; against `serve` without
// htcondordb the user's numbers are unavailable and the admin's show the
// request counts alone.

test.beforeAll(setup);

const tile = (page: Page, scope: string, id: string) => page.locator(`${scope} [data-tile="${id}"] [data-value]`);

/** Screenshots at the desktop and the phone width. */
async function shots(page: Page, name: string, scope: string) {
  await page.mouse.move(0, 0);
  await page.setViewportSize({ width: 1440, height: 900 });
  await shot(page, name + '-1440');
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(page.locator(scope)).toBeVisible();
  // The section fits the phone's width (the rest of the page is not this
  // test's).
  const fit = await page.locator(scope).evaluate((el) => ({
    right: el.getBoundingClientRect().right,
    width: window.innerWidth,
    inner: el.scrollWidth - el.clientWidth,
  }));
  expect(fit.inner, 'the section overflows itself at 390 px').toBeLessThanOrEqual(0);
  expect(fit.right, 'the section runs past the window at 390 px').toBeLessThanOrEqual(fit.width);
  await shot(page, name + '-390');
  await page.setViewportSize({ width: 1280, height: 720 });
}

test('the home page shows the user their own numbers', async ({ page }) => {
  const problems = watch(page);
  await login(page, alice);
  await page.goto('/');
  if (!expectActivity) {
    await expect(page.locator('#dashboard')).toContainText('cannot be read right now');
    expect(problems).toEqual([]);
    return;
  }
  const d = '#dashboard';
  await expect(page.locator(d)).toBeVisible();
  // The fixture: alice has one job of each state in the queue and a
  // directory listing in progress.
  for (const id of ['jobs_running', 'jobs_queued', 'jobs_held', 'tasks_in_flight']) {
    await expect(tile(page, d, id)).toHaveText(/^[1-9]\d*$/);
  }
  // In the last 24 hours alice's fixture jobs used 6 + 0.17 core-hours
  // and took in 51 MB; bob's hour and bytes are not hers. (Test jobs
  // the other specs submit finish too, with no usage.)
  await expect(tile(page, d, 'core_hours')).toHaveText('6.2');
  await expect(tile(page, d, 'input_bytes')).toHaveText('51.0 MB');
  // Files alice moved through the API (the fixture server counts some).
  await expect(tile(page, d, 'bytes_uploaded')).toHaveText('3.6 MB');
  await expect(page.locator(`${d} [data-tile="bytes_uploaded"]`)).toContainText('2 files');
  await expect(tile(page, d, 'bytes_downloaded')).toHaveText('12.0 MB');
  await expect(tile(page, d, 'jobs_completed')).toHaveText(/^[1-9]\d*$/);
  await expect(tile(page, d, 'jobs_failed')).toHaveText(/^[1-9]\d*$/);
  await expect(page.locator(`${d} #chart-jobs rect[fill="#2a78d6"]`).first()).toBeVisible();
  await expect(page.locator(`${d} #chart-jobs rect[fill="#d03b3b"]`).first()).toBeVisible();
  // Hovering a bar names its hour and counts.
  await page.locator(`${d} #chart-jobs rect[data-slot]`).nth(23).hover();
  await expect(page.locator(`${d} #chart-jobs [role="tooltip"]`)).toContainText('Completed');
  await shots(page, 'dashboard-home', d);

  await page.locator(`${d} button[data-window="7d"]`).click();
  await expect(page.locator(`${d} #chart-jobs`)).toContainText('per day');
  await expect(page.locator(`${d} #chart-jobs rect[data-slot]`)).toHaveCount(7);
  expect(problems).toEqual([]);
});

test('the admin page shows the site, to administrators only', async ({ page, browser }) => {
  const problems = watch(page);
  await login(page, ops);
  await page.goto('/admin');
  const d = '#admin-dashboard';
  await expect(page.locator(d)).toBeVisible();
  await expect(tile(page, d, 'requests_per_minute')).toHaveText(/^\d/);
  await expect(page.locator(`${d} #chart-requests rect[data-slot]`)).toHaveCount(24);
  if (expectActivity) {
    // The fixture's hour counts of two instances, and its jobs.
    await expect(tile(page, d, 'requests')).not.toHaveText('0');
    await expect(tile(page, d, 'jobs_completed')).toHaveText(/^[1-9]/);
    await expect(tile(page, d, 'active_users')).toHaveText(/^[2-9]/);
    await expect(page.locator(`${d} [data-backend="schedd"]`)).toContainText('up');
    await expect(page.locator(`${d} #chart-requests rect[fill="#2a78d6"]`)).toHaveCount(24);
  } else {
    await expect(page.locator(d)).toContainText('Unavailable right now: jobs from htcondordb');
    // Without htcondordb the hour counts are this server's, from memory.
    await expect(tile(page, d, 'requests')).not.toHaveText('0');
  }
  await shots(page, 'dashboard-admin', d);
  await page.locator(`${d} button[data-window="7d"]`).click();
  await expect(page.locator(`${d} #chart-requests rect[data-slot]`)).toHaveCount(168);
  expect(problems).toEqual([]);

  // Not for alice: the route answers 403 and the section is absent.
  const ctx = await browser.newContext();
  const other = await ctx.newPage();
  const otherProblems = watch(other, failedFetch(403));
  await login(other, alice);
  expect((await other.request.get('/web/api/admin/dashboard')).status()).toBe(403);
  await other.goto('/admin');
  await expect(other.locator('#forbidden')).toBeVisible();
  await expect(other.locator(d)).toHaveCount(0);
  expect(otherProblems).toEqual([]);
  await ctx.close();
});

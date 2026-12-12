import { expect, test, type Page } from '@playwright/test';

import { alice, base, bob, failedFetch, login, ops, owners, setup, shot, watch } from './common';

// Activity read from a real htcondordb: test/webui/ap-env.sh runs the
// server on the AP test environment and submits, through the IRI API,
// jobs and tasks as alice and bob (names below). Run only there.

test.beforeAll(setup);
// The mirror follows the schedd, and tasks linger in the queue first.
test.describe.configure({ timeout: 240_000 });

interface Row {
  path?: string;
  kind: string;
  id: string;
  owner: string;
  name?: string;
  operation?: string;
  state: string;
  exit_code?: number;
  result?: string;
}

/** Reloads until check passes: the mirror follows the schedd. */
async function eventually(page: Page, check: () => Promise<void>) {
  await expect(async () => {
    await page.reload();
    await check();
  }).toPass({ intervals: [1_000, 2_000, 3_000], timeout: 180_000 });
}

/** alice's rows, through her own session in a separate browser context. */
async function rowsOf(page: Page): Promise<Row[]> {
  const r = await page.request.get('/web/api/activity');
  expect(r.status()).toBe(200);
  return (await r.json()).rows as Row[];
}

test('a user sees her jobs and tasks from htcondordb, current and finished', async ({ page }) => {
  const problems = watch(page);
  await login(page, alice);
  await eventually(page, async () => {
    await expect(page.locator('#jobs-current')).toContainText('webui-alice-sleep', { timeout: 1_000 });
    await expect(page.locator('#jobs-history')).toContainText('webui-alice-ok', { timeout: 1_000 });
    await expect(page.locator('#jobs-history')).toContainText('webui-alice-fail', { timeout: 1_000 });
    await expect(page.locator('#tasks-history')).toContainText('hello from alice', { timeout: 1_000 });
  });
  await expect(page.locator('main')).not.toContainText('webui-bob');
  expect(new Set(await owners(page))).toEqual(new Set(['alice']));
  await shot(page, 'live-01-activity-alice');

  const rows = await rowsOf(page);
  const failed = rows.find((r) => r.name === 'webui-alice-fail')!;
  expect(failed.state).toBe('failed');
  expect(failed.exit_code).toBe(3);
  await page.locator('#jobs-history a', { hasText: failed.id }).click();
  await expect(page).toHaveURL(base + '/activity/job/' + failed.id);
  await expect(page.locator('#detail')).toContainText('3');
  await expect(page.locator('#job-spec')).toContainText('exit 3');
  await page.reload();
  await expect(page.locator('#detail-title')).toContainText('failed');
  await shot(page, 'live-02-job-detail');

  const view = rows.find((r) => r.kind === 'task' && r.operation === 'view' && r.path === '/home/alice/hello.txt')!;
  await page.goto('/activity/task/' + view.id);
  await expect(page.locator('#task-output')).toContainText('hello from alice');
  await shot(page, 'live-03-task-detail');
  expect(problems).toEqual([]);
});

test("another user sees none of hers, in the UI or by URL", async ({ page, browser }) => {
  // alice's ids, from her own session.
  const ctx = await browser.newContext();
  const ap = await ctx.newPage();
  await login(ap, alice);
  let aliceRows: Row[] = [];
  await expect(async () => {
    aliceRows = await rowsOf(ap);
    expect(aliceRows.length).toBeGreaterThanOrEqual(5);
  }).toPass({ timeout: 180_000 });
  await ctx.close();

  const problems = watch(page, failedFetch(404));
  await login(page, bob);
  await eventually(page, async () => {
    await expect(page.locator('#jobs-current')).toContainText('webui-bob-secret', { timeout: 1_000 });
  });
  await expect(page.locator('main')).not.toContainText('webui-alice');
  await expect(page.locator('main')).not.toContainText('hello from alice');
  expect(new Set(await owners(page))).toEqual(new Set(['bob']));
  await shot(page, 'live-04-activity-bob');
  for (const r of aliceRows) {
    const resp = await page.request.get(`/web/api/activity/${r.kind}/${r.id}`);
    expect(resp.status(), r.id).toBe(404);
    expect(await resp.text()).not.toContain('alice');
  }
  const r = aliceRows.find((x) => x.kind === 'task')!;
  await page.goto(`/activity/${r.kind}/${r.id}`);
  await expect(page.locator('#detail-error')).toContainText('No such job or task of yours');
  expect(problems).toEqual([]);
});

test('an administrator sees both users, without their file contents', async ({ page }) => {
  const problems = watch(page);
  await login(page, ops);
  await page.goto('/admin');
  await eventually(page, async () => {
    await expect(page.locator('#users tr[data-user="alice"]')).toBeVisible({ timeout: 1_000 });
    await expect(page.locator('#users tr[data-user="bob"]')).toBeVisible({ timeout: 1_000 });
  });
  await expect(page.locator('#health')).toContainText('schedd');
  await expect(page.locator('#health')).not.toContainText('down');
  await expect(page.locator('main')).toContainText('webui-alice-fail');
  await shot(page, 'live-05-admin');
  await page.locator('#users tr[data-user="bob"] button').click();
  const panel = page.locator('#user-activity');
  await expect(panel).toContainText('webui-bob-secret');
  await expect(panel).not.toContainText("bob's private notes");
  expect(new Set(await owners(page, '#user-activity'))).toEqual(new Set(['bob']));
  await shot(page, 'live-06-admin-bob');
  expect(problems).toEqual([]);
});

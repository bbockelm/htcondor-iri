import { expect, test } from '@playwright/test';
import * as path from 'node:path';

import { alice, login, setup, shots, watch } from './common';

// The documentation's code blocks and the API reference's curl commands.

test.beforeAll(setup);

test.describe('documentation code blocks', () => {
  test('every code block has a copy button that works from the keyboard', async ({ page, context, browserName }) => {
    const problems = watch(page);
    await page.goto('/docs/using/jobs');
    const article = page.locator('article.doc');
    await expect(article.locator('h1')).toHaveText('Jobs');
    const blocks = article.locator('.code-block');
    const n = await blocks.count();
    expect(n).toBeGreaterThan(3);
    expect(await article.locator('pre').count()).toBe(n);
    const buttons = article.getByRole('button', { name: 'Copy', exact: true });
    await expect(buttons).toHaveCount(n);

    // The Submit example: focus its button, press Enter.
    const block = blocks.filter({ hasText: '/compute/job/' }).first();
    if (shots) {
      for (const [w, h] of [
        [390, 844],
        [1440, 900],
      ]) {
        await page.setViewportSize({ width: w, height: h });
        await block.evaluate((el) => el.scrollIntoView({ block: 'start' }));
        await page.screenshot({ path: path.join(shots, `docs-copy-${w}.png`) });
      }
    }
    const want = ((await block.locator('pre').textContent()) ?? '').replace(/\n$/, '');
    expect(want).toContain('curl -s -X POST');
    if (browserName === 'chromium') await context.grantPermissions(['clipboard-read', 'clipboard-write']);
    const button = block.getByRole('button');
    await button.focus();
    await expect(button).toBeFocused();
    await page.keyboard.press('Enter');
    await expect(button).toHaveText('Copied');
    await expect(block.getByRole('status')).toHaveText('Copied to the clipboard');
    if (browserName === 'chromium') expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(want);
    // It goes back to Copy, and Space copies too.
    await expect(button).toHaveText('Copy', { timeout: 5_000 });
    await page.keyboard.press('Space');
    await expect(button).toHaveText('Copied');

    // A sample response copies as JSON.
    const sample = blocks.filter({ has: page.locator('code.language-json') }).first();
    await sample.getByRole('button').click();
    if (browserName === 'chromium') JSON.parse(await page.evaluate(() => navigator.clipboard.readText()));
    await expect(sample.getByRole('button')).toHaveText('Copied');
    if (shots) await page.screenshot({ path: path.join(shots, 'docs-copied-1440.png') });

    expect(problems).toEqual([]);
  });
});

test.describe('API reference curl commands', () => {
  test('the curl command reads the token from a header file', async ({ page }) => {
    const problems = watch(page);
    await login(page, alice);
    await page.goto('/api-reference');
    await expect(page.locator('#curl-note')).toContainText('~/.iri-auth');
    const op = page.locator('#swagger .opblock', { hasText: '/api/v2/account/whoami' });
    await expect(op).toBeVisible({ timeout: 20_000 });
    await op.locator('.opblock-summary').click();
    await expect(page.locator('#swagger .auth-wrapper button.authorize')).toHaveClass(/locked/);
    await op.locator('button.try-out__btn').click();
    await op.locator('button.execute').click();
    await expect(op.locator('.live-responses-table tbody td.response-col_status').first()).toHaveText('200', { timeout: 20_000 });
    const snippet = op.locator('.request-snippets');
    await expect(snippet).toContainText('-H @$HOME/.iri-auth');
    await expect(snippet).toContainText('/api/v2/account/whoami');
    await expect(snippet).not.toContainText('Bearer');
    await expect(op).not.toContainText('Bearer ey');
    expect(problems).toEqual([]);
  });
});

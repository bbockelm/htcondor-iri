import { expect, test, type APIRequestContext, type Page } from '@playwright/test';

import { alice, bob, escapeRE, expectActivity, failedFetch, issuer, login, ops, setup, shot, watch } from './common';

// Identity links in a real browser (web/app/identities, web/app/admin/
// identities). test/webui/run.sh configures the stub issuer's provider with
// LINKS = true and a public link client (iri-link), so an identity of the
// stub issuer that the mapfile does not list can be linked by a pasted
// token or by a fresh login at the stub issuer, and then maps to the
// account that linked it.

test.beforeAll(setup);

const audience = 'https://iri.test';

/** Mints a token at the stub issuer (POST /test/mint). */
async function mint(request: APIRequestContext, sub: string, opts: { aud?: string; iatAgo?: number } = {}): Promise<string> {
  const extra: Record<string, unknown> = {};
  if (opts.iatAgo) extra.iat = Math.floor(Date.now() / 1000) - opts.iatAgo;
  const r = await request.post(issuer + '/test/mint', { data: { sub, aud: [opts.aud ?? audience], extra } });
  expect(r.status()).toBe(200);
  return (await r.text()).trim();
}

/** Screenshots at the brief's two widths: 1440x900 and 390 wide. */
async function shots(page: Page, name: string) {
  const size = page.viewportSize();
  await page.setViewportSize({ width: 1440, height: 900 });
  await shot(page, name + '-1440');
  await page.setViewportSize({ width: 390, height: 844 });
  // The sidebar becomes a drawer, closed: wait for it to slide away.
  await expect
    .poll(async () => {
      const b = await page.locator('header.sidebar').boundingBox();
      return b === null || b.x + b.width <= 0;
    })
    .toBe(true);
  await shot(page, name + '-390');
  if (size) await page.setViewportSize(size);
}

async function pasteToken(page: Page, token: string) {
  await page.locator('#link-token-stub').fill(token);
  await page.locator('#link-token-submit-stub').click();
}

const rows = (page: Page) => page.locator('#links tbody tr');

// 422s and 409s of refused links show as failed loads in the console.
const refused = failedFetch(409, 422);

test.describe('identity links', () => {
  test('a user links identities by token and by a fresh login, uses one, and unlinks one', async ({ page, browser }) => {
    const problems = watch(page, refused);
    await login(page, alice);
    await expect(page.getByRole('link', { name: 'Linked identities' })).toBeVisible();
    await page.getByRole('link', { name: 'Linked identities' }).click();
    await expect(page).toHaveURL(base('/identities'));
    await expect(page.getByRole('heading', { level: 1 })).toHaveText('Linked identities');
    await expect(page.locator('#no-links')).toBeVisible();
    await expect(page.locator('#link-provider-stub')).toBeVisible();
    await expect(page.locator('#link-browser-stub')).toBeVisible();
    await shots(page, '60-identities-empty');

    // A token minted now proves alice-work; the link waits for the
    // confirmation.
    const tok = await mint(page.request, 'alice-work');
    await pasteToken(page, tok);
    await expect(page.locator('#link-confirm')).toBeVisible();
    await expect(page.locator('#link-confirm-text')).toContainText('alice-work');
    await expect(page.locator('#link-confirm-text')).toContainText('alice');
    await expect(rows(page)).toHaveCount(0);
    await shots(page, '61-identities-confirm');
    await page.locator('#link-confirm-yes').click();
    await expect(page.locator('#link-result')).toContainText('Linked stub identity alice-work to alice');
    await expect(rows(page)).toHaveCount(1);
    await expect(rows(page).first()).toHaveAttribute('data-subject', 'alice-work');
    await expect(page.locator('#link-confirm')).toHaveCount(0);

    // The linked identity's tokens act as alice at the API.
    const who = await page.request.get('/api/v2/account/whoami', { headers: { Authorization: 'Bearer ' + (await mint(page.request, 'alice-work')) } });
    expect(who.status()).toBe(200);
    expect((await who.json()).username).toBe('alice');

    // The same token cannot prove a link twice.
    await pasteToken(page, tok);
    await page.locator('#link-confirm-yes').click();
    await expect(page.locator('#link-error')).toHaveAttribute('data-code', 'verification');
    await expect(page.locator('#link-error')).toContainText('already used');

    // A token minted too long ago, and one for another audience, are
    // refused with the reason.
    await pasteToken(page, await mint(page.request, 'alice-old', { iatAgo: 1000 }));
    await expect(page.locator('#link-error')).toHaveAttribute('data-code', 'stale');
    await expect(page.locator('#link-error')).toContainText('too old');
    await expect(page.locator('#link-confirm')).toHaveCount(0);
    await shots(page, '62-identities-error');
    await pasteToken(page, await mint(page.request, 'alice-other', { aud: 'https://elsewhere.test' }));
    await expect(page.locator('#link-error')).toHaveAttribute('data-code', 'verification');
    await expect(page.locator('#link-confirm')).toHaveCount(0);

    // A fresh login at the issuer proves alice-cilogon.
    await page.locator('#link-browser-stub').click();
    await expect(page).toHaveURL(new RegExp('^' + escapeRE(issuer) + '/authorize\\?'));
    const authz = new URL(page.url());
    expect(authz.searchParams.get('client_id')).toBe('iri-link');
    expect(authz.searchParams.get('prompt')).toBe('login');
    expect(authz.searchParams.get('max_age')).toBe('300');
    await page.locator('#subject').fill('alice-cilogon');
    await page.locator('#allow').click();
    await expect(page).toHaveURL(base('/identities'));
    await expect(page.locator('#link-confirm-text')).toContainText('alice-cilogon');
    await page.locator('#link-confirm-yes').click();
    await expect(rows(page)).toHaveCount(2);
    await expect(page.locator('#links tr[data-subject="alice-cilogon"]')).toContainText('Login at the issuer');
    await shots(page, '63-identities-links');

    // Another account cannot take alice-cilogon.
    const ctx = await browser.newContext();
    const other = await ctx.newPage();
    const otherProblems = watch(other, refused);
    await login(other, bob);
    await other.goto('/identities');
    await pasteToken(other, await mint(other.request, 'alice-cilogon'));
    await other.locator('#link-confirm-yes').click();
    await expect(other.locator('#link-error')).toHaveAttribute('data-code', 'taken');
    await expect(other.locator('#link-error')).not.toContainText('alice');
    await expect(other.locator('#links tbody tr')).toHaveCount(0);
    expect(otherProblems).toEqual([]);
    await ctx.close();

    // Unlinking alice-work, after a confirmation, ends its mapping.
    await page.locator('#links tr[data-subject="alice-work"] button', { hasText: 'Unlink' }).click();
    await expect(page.locator('#confirm-text')).toContainText('alice-work');
    await page.locator('#confirm-yes').click();
    await expect(page.locator('#link-result')).toContainText('Unlinked stub identity alice-work');
    await expect(rows(page)).toHaveCount(1);
    const gone = await page.request.get('/api/v2/account/whoami', { headers: { Authorization: 'Bearer ' + (await mint(page.request, 'alice-work')) } });
    expect(gone.status()).toBe(401);
    expect(problems).toEqual([]);
  });

  test('a link error from the issuer shows on the page', async ({ page }) => {
    const problems = watch(page);
    await login(page, alice);
    await page.goto('/identities?link_error=stale');
    await expect(page.locator('#link-error')).toHaveAttribute('data-code', 'stale');
    await expect(page).toHaveURL(base('/identities'));
    await page.goto('/identities?link_error=login_again');
    await expect(page.locator('#link-login-again')).toHaveAttribute('href', '/login?next=%2Fidentities');
    expect(problems).toEqual([]);
  });

  test('an administrator lists, filters, links and unlinks identities', async ({ page }) => {
    const problems = watch(page, failedFetch(403, 409));
    await login(page, ops);
    await page.goto('/admin');
    await page.locator('#manage-identities').click();
    await expect(page).toHaveURL(base('/admin/identities'));
    await expect(page.getByRole('heading', { level: 1 })).toHaveText('Identity links');
    for (const op of ['identity.link']) await expect(page.locator(`[data-admin-op="${op}"]`)).toBeAttached();

    // Link one identity for alice and two for bob.
    for (const [user, sub] of [
      ['alice', 'alice-admin'],
      ['bob', 'bob-one'],
      ['bob', 'bob-two'],
    ]) {
      await page.locator('#link-user').fill(user);
      await page.locator('#link-provider').fill('stub');
      await page.locator('#link-subject').fill(sub);
      await page.locator('#link-submit').click();
      await expect(page.locator('#admin-result')).toHaveText(`Linked stub identity ${sub} to ${user}.`);
    }
    // An identity another account holds, and a reserved account, are refused.
    await page.locator('#link-user').fill('bob');
    await page.locator('#link-subject').fill('alice-admin');
    await page.locator('#link-submit').click();
    await expect(page.locator('#admin-error')).toContainText('linked to another account');
    await page.locator('#link-user').fill('root');
    await page.locator('#link-subject').fill('root-sub');
    await page.locator('#link-submit').click();
    await expect(page.locator('#admin-error')).toContainText('privileged');

    // Every account's links, then bob's alone.
    const all = await page.locator('#admin-links tbody tr').count();
    expect(all).toBeGreaterThanOrEqual(3);
    await page.locator('#filter-user').fill('bob');
    await page.locator('#filter-apply').click();
    await expect(page.locator('#admin-links tbody tr')).toHaveCount(2);
    expect(await page.locator('#admin-links tbody tr').evaluateAll((rs) => rs.map((r) => r.getAttribute('data-user')))).toEqual(['bob', 'bob']);
    await expect(page.locator('[data-admin-op="identity.unlink"]')).toHaveCount(2);
    await shots(page, '64-admin-identities');

    await page.locator('#admin-links tr[data-subject="bob-one"] [data-admin-op="identity.unlink"]').click();
    await expect(page.locator('#confirm-text')).toContainText('bob-one');
    await page.locator('#confirm-yes').click();
    await expect(page.locator('#admin-result')).toContainText('Unlinked');
    await expect(page.locator('#admin-links tbody tr')).toHaveCount(1);
    await page.locator('#filter-clear').click();
    await expect(page.locator('#admin-links tbody tr')).toHaveCount(all - 1);

    // The overview counts each account's links.
    await page.goto('/admin');
    if (expectActivity) {
      await expect(page.locator('#users th', { hasText: 'Linked identities' })).toBeVisible();
      await expect(page.locator('#users tr[data-user="bob"] td.links-count')).toHaveText('1');
      // alice's own links, from the test before, and the administrator's.
      await expect(page.locator('#users tr[data-user="alice"] td.links-count')).not.toHaveText('');
      await expect(page.locator('#users tr[data-user="alice"] td.links-count')).not.toHaveText('0');
      await shots(page, '65-admin-links-column');
      await page.locator('#users tr[data-user="bob"] td.links-count a').click();
      await expect(page).toHaveURL(base('/admin/identities?user=bob'));
      await expect(page.locator('#admin-links tbody tr')).toHaveCount(1);
    }
    expect(problems).toEqual([]);
  });

  test('a user cannot reach the administrators’ identity list', async ({ page }) => {
    const problems = watch(page, failedFetch(403));
    await login(page, alice);
    await page.goto('/admin/identities');
    await expect(page.locator('#forbidden')).toBeVisible();
    expect(problems).toEqual([]);
  });
});

function base(path: string): RegExp {
  return new RegExp('^' + escapeRE(process.env.BASE_URL + path) + '$');
}

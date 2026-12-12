import { expect, type BrowserContext, type Page } from '@playwright/test';
import * as fs from 'node:fs';
import * as path from 'node:path';

// Shared by the specs: the environment, the identities, and helpers that
// log in and watch the console.
//
// Every test watches the console: a Content-Security-Policy violation, an
// uncaught page error or an unexpected console error fails it.

export const base = process.env.BASE_URL!;
export const issuer = process.env.ISSUER_URL!;
export const shots = process.env.SCREENSHOT_DIR;
export const expectActivity = process.env.EXPECT_ACTIVITY === '1';
// The schedd host the docs show in place of ap.example.org.
export const scheddHost = process.env.SCHEDD_HOST || 'ap.webtest.test';

// The identities test/webui/run.sh and ap-env.sh map.
export const alice = { sub: 'alice-sub', user: 'alice' };
export const bob = { sub: 'bob-sub', user: 'bob' };
export const ops = { sub: 'ops-sub', user: 'ops' }; // IRI_WEB_ADMINS

/** Checks the environment; call from each spec's beforeAll. */
export function setup() {
  if (!base || !issuer) throw new Error('BASE_URL and ISSUER_URL must be set (test/webui/run.sh sets them)');
  if (shots) fs.mkdirSync(shots, { recursive: true });
}

/**
 * Collects problems on page: CSP violations, page errors, and console
 * errors other than the failed fetches allow matches (an expected 401,
 * 403 or 404 shows as "Failed to load resource").
 */
export function watch(page: Page, allow?: RegExp): string[] {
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

export const failedFetch = (...codes: number[]) =>
  new RegExp(`Failed to load resource: the server responded with a status of (${codes.join('|')})`);

export async function shot(page: Page, name: string) {
  if (shots) await page.screenshot({ path: path.join(shots, name + '.png'), fullPage: true });
}

export const escapeRE = (s: string) => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');

/** Starts a login from the home page and stops at the issuer's sign-in page. */
export async function toIssuer(page: Page) {
  await page.goto('/');
  await page.locator('#login').click();
  await expect(page).toHaveURL(new RegExp('^' + escapeRE(issuer) + '/authorize\\?'));
}

/** Logs in through the issuer's sign-in page; ends on /activity. */
export async function login(page: Page, who: { sub: string; user: string }) {
  await toIssuer(page);
  await page.locator('#subject').fill(who.sub);
  await page.locator('#allow').click();
  await expect(page).toHaveURL(base + '/activity');
  await expect(page.locator('#whoami')).toHaveText(who.user);
}

export async function sessionCookie(ctx: BrowserContext) {
  return (await ctx.cookies(base)).find((c) => c.name === '__Host-iri_session');
}

export async function owners(page: Page, scope = 'main'): Promise<string[]> {
  return page.locator(`${scope} tr[data-owner]`).evaluateAll((rows) => rows.map((r) => r.getAttribute('data-owner') ?? ''));
}


/** Mints a session token for the logged-in session of request. */
export async function mintToken(request: import('@playwright/test').APIRequestContext): Promise<string> {
  const csrf = (await (await request.get('/web/api/session')).json()).csrf_token;
  const r = await request.post('/web/api/token', { headers: { 'X-CSRF-Token': csrf } });
  expect(r.status()).toBe(200);
  return (await r.json()).access_token;
}

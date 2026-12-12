import { expect, test, type Page } from '@playwright/test';
import { execSync } from 'node:child_process';
import * as fs from 'node:fs';
import * as os from 'node:os';
import * as path from 'node:path';

import { alice, bob, failedFetch, login, mintToken, setup, shot, watch } from './common';

// The submit page, the file browser and the live updates against a real
// deployment: test/webui/ap-env.sh runs it on the AP environment, with
// RESTART_CMD set to a command that restarts the server.

test.beforeAll(setup);
test.describe.configure({ timeout: 240_000 });

const stamp = Date.now().toString(36);

/** Waits for the file browser's listing, and for every operation to end. */
async function listed(page: Page) {
  await expect(page.locator('#fb-status')).toHaveText('', { timeout: 60_000 });
  await expect(page.locator('#fb-list, .empty').first()).toBeVisible({ timeout: 60_000 });
}

async function homeDir(page: Page): Promise<string> {
  const tok = await mintToken(page.request);
  const info = await (await page.request.get('/web/api/info')).json();
  const fsID = info.resources.find((r: { kind: string }) => r.kind === 'filesystem').id;
  const locs = await (await page.request.get(`/api/v2/storage/locations/${fsID}`, { headers: { Authorization: 'Bearer ' + tok } })).json();
  return locs[0].path;
}

test('a job with an uploaded input runs to completion, followed live, and its output downloads', async ({ page }) => {
  // The job's page may load before htcondordb has the job (404); the
  // stream brings it.
  const problems = watch(page, failedFetch(404));
  await login(page, alice);
  await page.goto('/submit');
  await expect(page.locator('#js-directory')).not.toHaveValue('');
  await page.locator('#js-name').fill('count-' + stamp);
  await page.locator('#js-executable').fill('/bin/sh');
  // The job may run in a sandbox of its own: the input by its full path.
  const dir = await page.locator('#js-directory').inputValue();
  const input = `${dir}/input-${stamp}.txt`;
  await page.locator('#js-args-add').click();
  await page.locator('#js-args-add').click();
  await page.locator('#js-args input').nth(0).fill('-c');
  await page.locator('#js-args input').nth(1).fill(`cat ${input} ${input}`);
  await page.locator('#js-advanced summary').click();
  await page.locator('#js-stdout').fill('out-' + stamp + '.txt');
  await page.locator('#js-inputs').setInputFiles({ name: `input-${stamp}.txt`, mimeType: 'text/plain', buffer: Buffer.from('hello input\n') });
  await expect(page.locator('#js-preview')).toContainText(`"stdout_path": "out-${stamp}.txt"`);
  await shot(page, 'files-01-submit');
  await page.locator('#js-submit').click();
  await expect(page.locator(`#js-input-progress li[data-file="input-${stamp}.txt"]`)).toContainText(/uploaded|completed|sending|submitted|active|pending/);
  await expect(page).toHaveURL(new RegExp('/activity/job/[0-9]+\\.0\\?submitted=[0-9]+$'), { timeout: 60_000 });
  await expect(page.locator('#live')).toHaveAttribute('data-live', 'on');
  // Through the stream: no reload.
  await expect(page.locator('#detail-title .state')).toHaveText('completed', { timeout: 180_000 });
  await shot(page, 'files-02-job-completed');

  await page.goto('/files');
  await listed(page);
  const row = page.locator(`#fb-list tr[data-name="out-${stamp}.txt"]`);
  await expect(row).toBeVisible();
  await row.click();
  const dl = page.waitForEvent('download');
  await page.locator('#fb-viewer .fb-download').click();
  const file = await dl;
  expect(file.suggestedFilename()).toBe(`out-${stamp}.txt`);
  const got = fs.readFileSync(await file.path());
  expect(got.toString()).toBe('hello input\nhello input\n');

  // The same input again: the page asks before replacing it.
  await page.goto('/submit');
  await expect(page.locator('#js-directory')).not.toHaveValue('');
  await page.locator('#js-executable').fill('/bin/true');
  await page.locator('#js-inputs').setInputFiles({ name: `input-${stamp}.txt`, mimeType: 'text/plain', buffer: Buffer.from('other\n') });
  await page.locator('#js-submit').click();
  await expect(page.locator('#js-overwrite')).toContainText(`input-${stamp}.txt`, { timeout: 60_000 });
  await page.locator('#js-overwrite-no').click();
  await expect(page).toHaveURL(/\/submit$/);
  expect(problems).toEqual([]);
});

test('a directory downloads as an archive that touches nothing beside it; an upload asks before replacing', async ({ page }) => {
  const problems = watch(page);
  await login(page, alice);
  await page.goto('/files');
  await listed(page);
  const d = 'dl-' + stamp;
  // A file beside the directory with the name its archive would have.
  await page.locator('#fb-upload-files').setInputFiles({ name: `${d}.tar.gz`, mimeType: 'application/octet-stream', buffer: Buffer.from('keep me\n') });
  await expect(page.locator(`#fb-uploads li[data-path="${d}.tar.gz"] .upload-status`)).toHaveText('uploaded', { timeout: 60_000 });
  await page.locator('#fb-mkdir-name').fill(d);
  await page.locator('#fb-mkdir').click();
  await listed(page);
  await page.locator(`#fb-list tr[data-name="${d}"] .fb-open`).click();
  await listed(page);
  await page.locator('#fb-upload-files').setInputFiles({ name: 'inside.txt', mimeType: 'text/plain', buffer: Buffer.from('inside\n') });
  await expect(page.locator('#fb-uploads li[data-path="inside.txt"] .upload-status')).toHaveText('uploaded', { timeout: 60_000 });
  await page.locator('#fb-up').click();
  await listed(page);
  const dl = page.waitForEvent('download', { timeout: 120_000 });
  await page.locator(`#fb-list tr[data-name="${d}"]`).click();
  await page.locator('#fb-viewer .fb-download').click();
  const file = await dl;
  expect(file.suggestedFilename()).toBe(`${d}.tar.gz`);
  expect(fs.statSync(await file.path()).size).toBeGreaterThan(20);
  await listed(page);
  // The sibling is untouched, and no archive is left behind.
  const tok = await mintToken(page.request);
  const info = await (await page.request.get('/web/api/info')).json();
  const fsID = info.resources.find((r: { kind: string }) => r.kind === 'filesystem').id;
  const home = await homeDir(page);
  const t = await page.request.post(`/api/v2/filesystem/ls/${fsID}`, { headers: { Authorization: 'Bearer ' + tok }, data: { path: home, showHidden: true } });
  const task = (await t.json()).task_id;
  let names: { name: string; size: string }[] = [];
  await expect(async () => {
    const g = await (await page.request.get(`/api/v2/task/${task}`, { headers: { Authorization: 'Bearer ' + tok } })).json();
    expect(g.status).toBe('completed');
    names = g.result.output;
  }).toPass({ timeout: 60_000 });
  expect(names.find((n) => n.name === `${d}.tar.gz`)?.size).toBe('8');
  expect(names.filter((n) => n.name.startsWith('.iri-download-'))).toEqual([]);

  // Uploading over the sibling asks first; Cancel sends nothing.
  await page.locator('#fb-upload-files').setInputFiles({ name: `${d}.tar.gz`, mimeType: 'application/octet-stream', buffer: Buffer.from('replaced\n') });
  await expect(page.locator('#fb-overwrite')).toContainText(`${d}.tar.gz`);
  await shot(page, 'files-06-overwrite');
  await page.locator('#fb-overwrite-no').click();
  await expect(page.locator('#fb-overwrite')).toHaveCount(0);
  expect(problems).toEqual([]);
});

test('a directory dropped on the file browser is uploaded whole', async ({ page }) => {
  const problems = watch(page);
  await login(page, alice);
  await page.goto('/files');
  await listed(page);
  // A directory on this machine, with a subdirectory.
  const local = fs.mkdtempSync(path.join(os.tmpdir(), 'iri-drop-'));
  const top = path.join(local, 'drop-' + stamp);
  fs.mkdirSync(path.join(top, 'sub'), { recursive: true });
  fs.writeFileSync(path.join(top, 'a.txt'), 'file a\n');
  fs.writeFileSync(path.join(top, 'sub', 'b.txt'), 'file b\n');
  // A real drag of the directory, through the browser's input pipeline.
  const cdp = await page.context().newCDPSession(page);
  const box = (await page.locator('#fb-drop').boundingBox())!;
  const at = { x: box.x + box.width / 2, y: box.y + box.height / 2 };
  const data = { items: [], files: [top], dragOperationsMask: 1 };
  await cdp.send('Input.dispatchDragEvent', { type: 'dragEnter', ...at, data });
  await cdp.send('Input.dispatchDragEvent', { type: 'dragOver', ...at, data });
  await cdp.send('Input.dispatchDragEvent', { type: 'drop', ...at, data });
  for (const rel of [`drop-${stamp}/a.txt`, `drop-${stamp}/sub/b.txt`]) {
    await expect(page.locator(`#fb-uploads li[data-path="${rel}"] .upload-status`)).toHaveText('uploaded', { timeout: 120_000 });
  }
  await shot(page, 'files-03-drop');
  await listed(page);
  await page.locator(`#fb-list tr[data-name="drop-${stamp}"] .fb-open`).click();
  await listed(page);
  await expect(page.locator('#fb-list tr[data-name="a.txt"]')).toBeVisible();
  await page.locator('#fb-list tr[data-name="sub"] .fb-open').click();
  await listed(page);
  const b = page.locator('#fb-list tr[data-name="b.txt"]');
  await b.click();
  await page.locator('#fb-viewer .fb-view').click();
  await expect(page.locator('#fb-view pre')).toHaveText('file b\n', { timeout: 60_000 });
  fs.rmSync(local, { recursive: true, force: true });
  expect(problems).toEqual([]);
});

test('the file browser makes, renames and deletes a directory', async ({ page }) => {
  const problems = watch(page);
  await login(page, alice);
  await page.goto('/files');
  await listed(page);
  const name = 'made-' + stamp;
  await page.locator('#fb-mkdir-name').fill(name);
  await page.locator('#fb-mkdir').click();
  await listed(page);
  const made = page.locator(`#fb-list tr[data-name="${name}"]`);
  await expect(made).toHaveAttribute('data-type', 'directory');
  await made.click();
  await page.locator('#fb-viewer .fb-rename').click();
  await page.locator('#fb-rename-to').fill(name + '-renamed');
  await page.locator('#fb-rename-yes').click();
  await listed(page);
  await expect(made).toHaveCount(0);
  const renamed = page.locator(`#fb-list tr[data-name="${name}-renamed"]`);
  await expect(renamed).toBeVisible();
  await shot(page, 'files-04-renamed');
  await renamed.click();
  await page.locator('#fb-viewer .fb-delete').click();
  await expect(page.locator('#fb-confirm')).toContainText(`${name}-renamed`);
  await page.locator('#fb-confirm-no').click();
  await expect(renamed).toBeVisible();
  await page.locator('#fb-viewer .fb-delete').click();
  await page.locator('#fb-confirm-yes').click();
  await listed(page);
  await expect(renamed).toHaveCount(0);
  expect(problems).toEqual([]);
});

test("bob sees none of alice's files or events", async ({ page, browser }) => {
  // alice's home.
  const actx = await browser.newContext();
  const ap = await actx.newPage();
  await login(ap, alice);
  const aliceHome = await homeDir(ap);
  const atok = await mintToken(ap.request);

  const problems = watch(page, /Failed to load resource: the server responded with a status of (403|404)/);
  await login(page, bob);
  // bob's stream, recorded in his page.
  await page.goto('/activity');
  await page.evaluate(() => {
    const w = window as unknown as { seen: string[] };
    w.seen = [];
    const es = new EventSource('/web/api/events');
    for (const t of ['row', 'gone', 'reset']) es.addEventListener(t, (m) => w.seen.push(t + ' ' + (m as MessageEvent).data));
  });
  // alice submits a job while bob watches.
  const info = await (await ap.request.get('/web/api/info')).json();
  const res = info.resources.find((r: { kind: string }) => r.kind === 'compute').id;
  const r = await ap.request.post(`/api/v2/compute/job/${res}`, {
    headers: { Authorization: 'Bearer ' + atok },
    data: { name: 'secret-' + stamp, executable: '/bin/echo', arguments: ['x'], directory: aliceHome },
  });
  expect(r.status()).toBe(200);
  const id = (await r.json()).id;
  // alice's own stream gets it.
  await ap.goto('/activity');
  await expect(ap.locator('main')).toContainText('secret-' + stamp, { timeout: 60_000 });
  await actx.close();
  const seen = await page.evaluate(() => (window as unknown as { seen: string[] }).seen);
  for (const s of seen) {
    expect(s).not.toContain('secret-' + stamp);
    expect(s).not.toContain(`"${id}"`);
    expect(s).not.toContain('"alice"');
  }
  await expect(page.locator('main')).not.toContainText('secret-' + stamp);

  // bob's file browser lists his own home, without alice's files.
  await page.goto('/files');
  await listed(page);
  await expect(page.locator('#fb-path')).not.toContainText('alice');
  // A file of alice's that only she may read: bob, acting as himself
  // through the API, cannot read it.
  const secret = aliceHome + '/secret-' + stamp + '.txt';
  const btok = await mintToken(page.request);
  const fsID = info.resources.find((x: { kind: string }) => x.kind === 'filesystem').id;
  const asAlice = { headers: { Authorization: 'Bearer ' + atok } };
  const up = await page.request.post(`/api/v2/filesystem/upload/${fsID}?path=${encodeURIComponent(secret)}`, {
    ...asAlice,
    multipart: { file: { name: 'secret.txt', mimeType: 'text/plain', buffer: Buffer.from('only alice\n') } },
  });
  expect(up.status()).toBe(200);
  const done = async (tok: string, task: string) => {
    let st = '';
    let out: unknown = null;
    await expect(async () => {
      const g = await (await page.request.get(`/api/v2/task/${task}`, { headers: { Authorization: 'Bearer ' + tok } })).json();
      st = g.status;
      out = g.result?.output;
      expect(['completed', 'failed']).toContain(st);
    }).toPass({ timeout: 60_000 });
    return { st, out };
  };
  expect((await done(atok, (await up.json()).task_id)).st).toBe('completed');
  const ch = await page.request.post(`/api/v2/filesystem/chmod/${fsID}`, { ...asAlice, data: { path: secret, mode: '600' } });
  expect((await done(atok, (await ch.json()).task_id)).st).toBe('completed');
  const v = await page.request.post(`/api/v2/filesystem/view/${fsID}`, { headers: { Authorization: 'Bearer ' + btok }, data: { path: secret } });
  expect(v.status()).toBe(200);
  const r2 = await done(btok, (await v.json()).task_id);
  expect(r2.st).toBe('failed');
  expect(JSON.stringify(r2.out)).not.toContain('only alice');
  // Nor can bob read alice's task about it.
  expect((await page.request.get(`/api/v2/task/${(await v.json()).task_id}`, asAlice)).status()).toBe(404);
  expect(problems).toEqual([]);
});

test('the live updates come back after the server restarts', async ({ page }) => {
  const restart = process.env.RESTART_CMD;
  test.skip(!restart, 'RESTART_CMD is not set');
  const problems = watch(page, /Failed to load resource|net::ERR|EventSource/);
  await login(page, alice);
  await page.goto('/activity');
  await expect(page.locator('#live')).toHaveAttribute('data-live', 'on');
  execSync(restart!, { stdio: 'inherit', timeout: 120_000 });
  // The session survives; the stream reconnects by itself.
  await expect(page.locator('#live')).toHaveAttribute('data-live', 'on', { timeout: 60_000 });
  const tok = await mintToken(page.request);
  const info = await (await page.request.get('/web/api/info')).json();
  const res = info.resources.find((r: { kind: string }) => r.kind === 'compute').id;
  const home = await homeDir(page);
  const r = await page.request.post(`/api/v2/compute/job/${res}`, {
    headers: { Authorization: 'Bearer ' + tok },
    data: { name: 'after-restart-' + stamp, executable: '/bin/echo', arguments: ['x'], directory: home },
  });
  expect(r.status()).toBe(200);
  await expect(page.locator('main')).toContainText('after-restart-' + stamp, { timeout: 60_000 });
  await shot(page, 'files-05-after-restart');
  expect(problems).toEqual([]);
});

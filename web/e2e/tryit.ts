import { expect, type APIRequestContext } from '@playwright/test';

// Sends every operation of the web interface's API document with its
// defaults, as Swagger UI's try-it-out would: the default (example) of
// each path parameter and required query parameter, and the first
// request body example, to /api/v2 with the logged-in user's session
// token, as the reference's Swagger UI does.

interface Param {
  name: string;
  in: string;
  required?: boolean;
  example?: unknown;
  schema?: { default?: unknown };
}

interface Operation {
  operationId: string;
  parameters?: Param[];
  requestBody?: { content: Record<string, { examples?: Record<string, { value: unknown }>; example?: unknown }> };
  responses: Record<string, unknown>;
}

export interface Outcome {
  op: string;
  method: string;
  url: string;
  status: number;
  expected: number[];
  /** The filesystem task's final status, for operations that start one. */
  task?: string;
  skipped?: string;
}

/** The order operations run in: what makes a file comes before what reads it. Others run first, in the document's order. */
const order = [
  'launchJob', 'getJobs', 'getJob',
  'mkdir', 'upload', 'ls', 'stat', 'file', 'view', 'head', 'tail', 'checksum', 'download', 'chmod',
  'cp', 'symlink', 'mv', 'compress', 'extract', 'rm',
  'updateJob', 'cancelJob', 'getTasks', 'getTask', 'deleteTask',
];

/**
 * Statuses other than the documented 2xx that a default may get here, and
 * why. Every other operation must answer one of its documented 2xx
 * statuses.
 */
export const otherwise: Record<string, { status: number[]; why: string }> = {
  updateJob: { status: [409], why: 'the default job (your newest job still in the queue) is already running' },
  cancelJob: { status: [409], why: 'the default job has already finished' },
};

/**
 * The administrator operations (internal/admin) are not sent: with their
 * defaults they would change the facility's mode, incidents or status
 * overrides. e2e/admin.spec.ts runs them.
 */
export const adminSkip = 'administrator operation';
const isAdminOp = (path: string) => path.startsWith('/api/v2/x-htcondor/admin/');

/** Parameters an operation may lack a default for, and why. */
export const mayLackDefault: Record<string, string> = {
  project_id: 'the user has no project',
  incident_id: 'the facility has had no incident',
  event_id: 'the facility has had no event',
  project_allocation_id: 'the project has no allocation',
  user_allocation_id: 'the allocation has no user allocation',
  capability_id: 'the facility lists no capability',
};

export async function runDefaults(req: APIRequestContext): Promise<Outcome[]> {
  const session = await (await req.get('/web/api/session')).json();
  expect(session.logged_in).toBe(true);
  const csrf: string = session.csrf_token;
  const mint = await req.post('/web/api/token', { headers: { 'X-CSRF-Token': csrf } });
  expect(mint.status()).toBe(200);
  const token: string = (await mint.json()).access_token;
  const docResp = await req.get('/web/api/openapi.json', { headers: { 'X-CSRF-Token': csrf } });
  expect(docResp.status()).toBe(200);
  const doc = await docResp.json();

  const ops: { method: string; path: string; op: Operation }[] = [];
  for (const [path, item] of Object.entries(doc.paths as Record<string, Record<string, Operation>>)) {
    for (const [method, op] of Object.entries(item)) {
      if (['get', 'post', 'put', 'delete', 'patch'].includes(method)) ops.push({ method, path, op });
    }
  }
  const rank = (id: string) => (order.includes(id) ? 1 + order.indexOf(id) : 0);
  ops.sort((a, b) => rank(a.op.operationId) - rank(b.op.operationId));

  const out: Outcome[] = [];
  for (const { method, path, op } of ops) {
    const id = op.operationId;
    let url = path;
    const query: string[] = [];
    let missing = '';
    for (const p of op.parameters ?? []) {
      const v = p.example ?? p.schema?.default;
      if (p.in === 'path') {
        if (v === undefined || v === '') {
          missing = p.name;
          continue;
        }
        url = url.replace(`{${p.name}}`, encodeURIComponent(String(v)));
      } else if (p.in === 'query' && p.required) {
        query.push(`${encodeURIComponent(p.name)}=${encodeURIComponent(String(v))}`);
      }
    }
    const documented = Object.keys(op.responses).map(Number).filter((s) => s >= 200 && s < 300);
    if (isAdminOp(path)) {
      out.push({ op: id, method, url, status: 0, expected: documented, skipped: adminSkip });
      continue;
    }
    if (missing) {
      out.push({ op: id, method, url, status: 0, expected: documented, skipped: `no default ${missing}` });
      continue;
    }
    const full = url + (query.length ? '?' + query.join('&') : '');
    const headers = { Authorization: 'Bearer ' + token };
    const content = op.requestBody?.content ?? {};
    let resp;
    if (content['multipart/form-data']) {
      resp = await req.fetch(full, {
        method: method.toUpperCase(),
        headers,
        multipart: { file: { name: 'hello.txt', mimeType: 'text/plain', buffer: Buffer.from('hello from try it out\n') } },
      });
    } else if (content['application/json']) {
      const media = content['application/json'];
      const first = media.examples ? Object.values(media.examples)[0]?.value : media.example;
      resp = await req.fetch(full, { method: method.toUpperCase(), headers, data: first ?? {} });
    } else {
      resp = await req.fetch(full, { method: method.toUpperCase(), headers });
    }
    const o: Outcome = { op: id, method, url, status: resp.status(), expected: [...documented, ...(otherwise[id]?.status ?? [])] };
    const type = resp.headers()['content-type'] ?? '';
    if (resp.ok() && type.includes('json')) {
      const body = await resp.json().catch(() => null);
      const task = body && typeof body === 'object' && 'task_id' in body ? String(body.task_id) : '';
      if (task) o.task = await finished(req, token, task);
    }
    out.push(o);
  }
  return out;
}

/** Waits for a filesystem task to end and returns its status. */
async function finished(req: APIRequestContext, token: string, task: string): Promise<string> {
  let status = '';
  await expect(async () => {
    const r = await req.get('/api/v2/task/' + encodeURIComponent(task), { headers: { Authorization: 'Bearer ' + token } });
    expect(r.status()).toBe(200);
    status = (await r.json()).status;
    expect(['completed', 'failed', 'canceled']).toContain(status);
  }).toPass({ intervals: [250, 500, 1000], timeout: 60_000 });
  return status;
}

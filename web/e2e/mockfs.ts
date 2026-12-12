import type { Page, Route } from '@playwright/test';

// A filesystem resource for the browser tests, answered in the browser:
// /web/api/info gains a filesystem whose root is /home, and the API's
// storage location, ls, view, mkdir and upload calls for it, with their
// tasks, are answered from the tree below. Paths the tree marks refused
// fail as a task does when the user cannot list them.

export const mockFS = 'mock-home';

export interface MockEntry {
  name: string;
  type: 'file' | 'directory' | 'symlink';
  user?: string;
  permissions?: string;
  size?: string;
  link_target?: string;
  content?: string;
}

export interface MockTree {
  /** Directory listings by path. */
  dirs: Record<string, MockEntry[]>;
  /** Paths whose listing fails. */
  refused: Set<string>;
}

/** alice's home: a subdirectory, one of bob's, one only a group may list, a link out, an empty file. */
export function aliceTree(): MockTree {
  return {
    dirs: {
      '/home/alice': [
        { name: 'data', type: 'directory', user: 'alice', permissions: 'rwxr-xr-x' },
        { name: 'private', type: 'directory', user: 'bob', permissions: 'rwx------' },
        { name: 'shared', type: 'directory', user: 'root', permissions: 'rwxr-x---' },
        { name: 'outside', type: 'symlink', user: 'alice', permissions: 'rwxrwxrwx', link_target: '/etc' },
        { name: 'empty.txt', type: 'file', user: 'alice', permissions: 'rw-r--r--', size: '0', content: '' },
        { name: 'notes.txt', type: 'file', user: 'alice', permissions: 'rw-r--r--', size: '12', content: 'hello notes\n' },
      ],
      '/home/alice/data': [
        { name: 'run1', type: 'directory', user: 'alice', permissions: 'rwxr-xr-x' },
        { name: 'blob.bin', type: 'file', user: 'alice', permissions: 'rw-r--r--', size: '1536' },
      ],
      '/home/alice/data/run1': [],
    },
    // The root and the group-only directory cannot be listed by alice.
    refused: new Set(['/home', '/home/alice/shared', '/home/alice/private']),
  };
}

/** What the mock saw: each listed path, in order, and each upload's path. */
export interface MockLog {
  listed: string[];
  uploaded: string[];
}

export async function installMockFS(page: Page, tree: MockTree): Promise<MockLog> {
  const log: MockLog = { listed: [], uploaded: [] };
  const tasks = new Map<string, { status: string; output: unknown }>();
  let n = 0;
  const task = (status: string, output: unknown) => {
    const id = `mock-${++n}`;
    tasks.set(id, { status, output });
    return id;
  };
  const json = (route: Route, body: unknown, status = 200) =>
    route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) });
  const entry = (e: MockEntry) => ({
    name: e.name,
    type: e.type,
    link_target: e.link_target ?? null,
    user: e.user ?? 'alice',
    group: 'users',
    permissions: e.permissions ?? 'rw-r--r--',
    last_modified: '2026-12-01T10:00:00Z',
    size: e.type === 'directory' ? '4096' : (e.size ?? '0'),
  });
  const find = (path: string) => {
    const i = path.lastIndexOf('/');
    return tree.dirs[path.slice(0, i) || '/']?.find((e) => e.name === path.slice(i + 1));
  };

  await page.route('**/web/api/info', async (route) => {
    const resp = await route.fetch();
    const info = await resp.json();
    info.resources = [...info.resources.filter((r: { kind: string }) => r.kind !== 'filesystem'), { id: mockFS, name: 'home', kind: 'filesystem', multinode: false, root: '/home' }];
    await json(route, info);
  });
  await page.route(`**/api/v2/storage/locations/${mockFS}`, (route) =>
    json(route, [{ path: '/home/alice', logical_name: 'home', access: { read: true, write: true, execute: true } }]),
  );
  await page.route(`**/api/v2/filesystem/*/${mockFS}*`, async (route) => {
    const url = new URL(route.request().url());
    const op = url.pathname.split('/')[4];
    if (op === 'upload') {
      const p = url.searchParams.get('path') ?? '';
      log.uploaded.push(p);
      return json(route, { task_id: task('completed', 'uploaded ' + p) });
    }
    const body = JSON.parse(route.request().postData() ?? '{}') as { path: string };
    const p = body.path;
    if (op === 'ls') {
      log.listed.push(p);
      if (tree.refused.has(p)) return json(route, { task_id: task('failed', `ls ${p}: permission denied`) });
      const dir = tree.dirs[p];
      if (dir) return json(route, { task_id: task('completed', dir.map(entry)) });
      const f = find(p);
      if (f) return json(route, { task_id: task('completed', [entry(f)]) });
      return json(route, { task_id: task('failed', `ls ${p}: no such file or directory`) });
    }
    if (op === 'view') {
      const f = find(p);
      return json(route, { task_id: task(f ? 'completed' : 'failed', f ? { content: f.content ?? '' } : 'no such file') });
    }
    if (op === 'mkdir') {
      tree.dirs[p] = [];
      const i = p.lastIndexOf('/');
      tree.dirs[p.slice(0, i)]?.push({ name: p.slice(i + 1), type: 'directory', user: 'alice', permissions: 'rwxr-xr-x' });
      return json(route, { task_id: task('completed', 'made ' + p) });
    }
    return json(route, { task_id: task('failed', op + ' is not in the mock') });
  });
  await page.route('**/api/v2/task/mock-*', (route) => {
    const id = new URL(route.request().url()).pathname.split('/').pop()!;
    const t = tasks.get(id);
    if (!t) return json(route, { title: 'Not Found' }, 404);
    return json(route, { id, status: t.status, result: { output: t.output } });
  });
  return log;
}

'use client';

import { apiJSON, jsonBody, problemText, sessionToken } from '@/lib/token';

// Filesystem operations through the IRI API. Each is a task (a short
// local-universe job): it is submitted, then read until it ends.

export interface FileEntry {
  name: string;
  type: string;
  link_target: string | null;
  user: string;
  group: string;
  permissions: string;
  last_modified: string;
  size: string;
}

export interface TaskResult {
  id: string;
  status: string;
  output: unknown;
}

export type Progress = (status: string) => void;

const fsPath = (op: string, fs: string) => `/api/v2/filesystem/${op}/${encodeURIComponent(fs)}`;

/** Reads task id until it ends; progress gets each status seen. */
export async function waitTask(id: string, progress?: Progress, timeoutMs = 300_000): Promise<TaskResult> {
  const end = Date.now() + timeoutMs;
  let wait = 250;
  for (;;) {
    const a = await apiJSON<{ id: string; status: string; result?: { output?: unknown } | null }>(`/api/v2/task/${encodeURIComponent(id)}`);
    if (!a.ok) throw new Error(a.problem);
    const t = a.data!;
    progress?.(t.status);
    if (t.status === 'completed' || t.status === 'failed' || t.status === 'canceled') {
      return { id, status: t.status, output: t.result?.output ?? null };
    }
    if (Date.now() > end) throw new Error(`task ${id} still ${t.status}`);
    await new Promise((r) => setTimeout(r, wait));
    wait = Math.min(wait * 2, 2000);
  }
}

/** Submits operation op with body and waits for it; a failed task throws its error. */
export async function runOp(fs: string, op: string, body: unknown, progress?: Progress): Promise<unknown> {
  const a = await apiJSON<{ task_id: string }>(fsPath(op, fs), jsonBody('POST', body));
  if (!a.ok) throw new Error(a.problem);
  progress?.('submitted');
  const t = await waitTask(a.data!.task_id, progress);
  if (t.status !== 'completed') throw new Error(typeof t.output === 'string' ? t.output : `${op} ${t.status}`);
  return t.output;
}

/**
 * Lists path. With dereference, a symbolic link that leads to a file or
 * directory inside the filesystem is described as what it leads to; one
 * that leads elsewhere stays a link.
 */
export async function ls(fs: string, path: string, progress?: Progress, opts: { dereference?: boolean; showHidden?: boolean } = {}): Promise<FileEntry[]> {
  return (await runOp(fs, 'ls', { path, ...opts }, progress)) as FileEntry[];
}

/**
 * Uploads file to path (a file's full path) and waits for its task.
 * sent gets the fraction of the body sent.
 */
export async function upload(fs: string, path: string, file: Blob, sent?: (f: number) => void, progress?: Progress): Promise<void> {
  const tok = await sessionToken();
  const taskId = await new Promise<string>((resolve, reject) => {
    const x = new XMLHttpRequest();
    x.open('POST', fsPath('upload', fs) + '?path=' + encodeURIComponent(path));
    x.setRequestHeader('Authorization', 'Bearer ' + tok.access_token);
    x.setRequestHeader('Accept', 'application/json');
    x.upload.onprogress = (e) => e.lengthComputable && sent?.(e.loaded / e.total);
    x.onload = () => {
      let body: unknown = null;
      try {
        body = JSON.parse(x.responseText);
      } catch {
        // not JSON
      }
      if (x.status >= 200 && x.status < 300) resolve((body as { task_id: string }).task_id);
      else reject(new Error(problemText(body, x.status)));
    };
    x.onerror = () => reject(new Error('the upload failed'));
    const form = new FormData();
    form.append('file', file, path.split('/').pop() || 'file');
    x.send(form);
  });
  sent?.(1);
  progress?.('submitted');
  const t = await waitTask(taskId, progress);
  if (t.status !== 'completed') throw new Error(typeof t.output === 'string' ? t.output : `upload ${t.status}`);
}

/** Downloads path and hands it to the browser as name. */
export async function download(fs: string, path: string, name: string, progress?: Progress): Promise<void> {
  const out = await runOp(fs, 'download', { path }, progress);
  const b64 = typeof out === 'string' ? out : '';
  const bytes = Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
  const url = URL.createObjectURL(new Blob([bytes]));
  const a = document.createElement('a');
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 10_000);
}

/** The parent of a path. */
export function parentOf(p: string): string {
  const i = p.replace(/\/+$/, '').lastIndexOf('/');
  return i <= 0 ? '/' : p.slice(0, i);
}

export function join(dir: string, name: string): string {
  return dir.replace(/\/+$/, '') + '/' + name.replace(/^\/+/, '');
}

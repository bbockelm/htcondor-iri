'use client';

import { useEffect, useState } from 'react';

// The JSON routes of the web interface (webui package, /web/api/*). Every
// call is same-origin with the session cookie; nothing here sees a token.

export interface Session {
  logged_in: boolean;
  user: string;
  provider: string;
  admin: boolean;
  csrf_token: string;
  expires_at: number;
  /** When the user logged in (Unix seconds). */
  created_at?: number;
  /** The server offers identity linking. */
  linking?: boolean;
  /** The server's version. */
  version?: string;
}

export interface Info {
  facility: string;
  openapi: string;
  provider: string;
}

/** /web/api/server: the server info page. */
export interface ServerInfo {
  version: string;
  commit?: string;
  /** Unix seconds. */
  commit_time?: number;
  /** Built from a tree with changes not committed. */
  modified?: boolean;
  go_version: string;
  /** Unix seconds. */
  started_at?: number;
  uptime_seconds?: number;
  facility: string;
  backend?: string;
  topology?: string;
  schedd?: { name?: string; htcondor_version?: string };
  job_list: {
    state: 'current' | 'behind' | 'unknown' | 'unavailable' | 'none';
    seconds_behind?: number;
    behind_after_seconds: number;
  };
  /** htcondordb's report; administrators only. */
  mirror?: {
    name?: string;
    address?: string;
    schedd?: string;
    schedd_address?: string;
    other_schedd?: boolean;
    bytes_behind?: number;
    history?: { seconds_behind: number; bytes_behind?: number; gap?: boolean };
    error?: string;
  };
  errors: Record<string, string>;
}

export interface Row {
  kind: 'job' | 'task';
  id: string;
  owner: string;
  name?: string;
  operation?: string;
  path?: string;
  resource?: string;
  state: string;
  message?: string;
  exit_code?: number;
  result?: string;
  submitted?: number;
  started?: number;
  finished?: number;
  updated?: number;
  in_queue: boolean;
  /** A test job submitted from the web interface. */
  test?: boolean;
  /** Left the queue; its history record has not been read yet (set by the page). */
  leaving?: boolean;
}

export interface ActivityResponse {
  user: string;
  window_days: number;
  rows: Row[];
  /** More rows matched than one read takes; these are the newest. */
  truncated?: boolean;
}

export class HTTPError extends Error {
  constructor(
    public status: number,
    message: string,
  ) {
    super(message);
  }
}

export async function getJSON<T>(path: string): Promise<T> {
  const resp = await fetch(path, { credentials: 'same-origin', headers: { Accept: 'application/json' } });
  let body: unknown = null;
  try {
    body = await resp.json();
  } catch {
    // not JSON
  }
  if (!resp.ok) {
    const msg = (body as { error?: string } | null)?.error ?? resp.statusText;
    throw new HTTPError(resp.status, msg);
  }
  return body as T;
}

export type Loadable<T> = { state: 'loading' } | { state: 'ok'; data: T } | { state: 'error'; error: HTTPError };

/** Loads path on mount, and again each time version changes. */
export function useJSON<T>(path: string | null, version = 0): Loadable<T> {
  const [v, setV] = useState<Loadable<T>>({ state: 'loading' });
  useEffect(() => {
    if (path === null) return;
    let live = true;
    getJSON<T>(path).then(
      (data) => live && setV({ state: 'ok', data }),
      (e: unknown) => live && setV({ state: 'error', error: e instanceof HTTPError ? e : new HTTPError(0, String(e)) }),
    );
    return () => {
      live = false;
    };
  }, [path, version]);
  return v;
}

/** The logged-in session, or null when nobody is logged in. */
export function useSession(): { loading: boolean; session: Session | null } {
  const s = useJSON<Session>('/web/api/session');
  if (s.state === 'loading') return { loading: true, session: null };
  return { loading: false, session: s.state === 'ok' && s.data.logged_in ? s.data : null };
}

export async function logout(csrf: string): Promise<void> {
  const resp = await fetch('/logout', { method: 'POST', credentials: 'same-origin', headers: { 'X-CSRF-Token': csrf } });
  if (!resp.ok) throw new HTTPError(resp.status, 'logout failed');
}

export function fmtTime(t?: number): string {
  if (!t) return '';
  return new Date(t * 1000).toLocaleString();
}

/** A compact time: the time of day for today, else the date and time. */
export function fmtShort(t?: number): string {
  if (!t) return '';
  const d = new Date(t * 1000);
  const now = new Date();
  const time = d.toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' });
  if (d.toDateString() === now.toDateString()) return time;
  const opts: Intl.DateTimeFormatOptions = { month: 'short', day: 'numeric' };
  if (d.getFullYear() !== now.getFullYear()) opts.year = 'numeric';
  return d.toLocaleDateString(undefined, opts) + ', ' + time;
}

/** A duration in seconds as "1h 5m", "4m 10s" or "12s". */
export function fmtDuration(s: number): string {
  if (!Number.isFinite(s) || s < 0) return '';
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = Math.floor(s % 60);
  if (d) return `${d}d ${h}h`;
  if (h) return `${h}h ${m}m`;
  if (m) return `${m}m ${sec}s`;
  return `${sec}s`;
}

/** The current path, for the login redirect back. */
export function loginHref(next?: string): string {
  const n = next ?? (typeof window === 'undefined' ? '/activity' : window.location.pathname + window.location.search);
  return '/login?next=' + encodeURIComponent(n);
}

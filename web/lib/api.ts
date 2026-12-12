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
}

export interface Info {
  facility: string;
  openapi: string;
  provider: string;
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

/** The current path, for the login redirect back. */
export function loginHref(next?: string): string {
  const n = next ?? (typeof window === 'undefined' ? '/activity' : window.location.pathname + window.location.search);
  return '/login?next=' + encodeURIComponent(n);
}

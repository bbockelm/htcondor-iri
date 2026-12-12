'use client';

// Session tokens: bearer tokens for /api/v2, minted for the logged-in
// session by POST /web/api/token. Kept in this module's memory only (never
// in storage that outlives the page), renewed a minute before they expire,
// and minted again after a 401.

interface Minted {
  access_token: string;
  expires_at: number;
  user: string;
}

let cached: Minted | null = null;
let inflight: Promise<Minted> | null = null;

async function csrfToken(): Promise<string> {
  const r = await fetch('/web/api/session', { credentials: 'same-origin', headers: { Accept: 'application/json' } });
  const s = (await r.json()) as { logged_in: boolean; csrf_token?: string };
  if (!s.logged_in || !s.csrf_token) throw new Error('not logged in');
  return s.csrf_token;
}

async function mint(): Promise<Minted> {
  const csrf = await csrfToken();
  const r = await fetch('/web/api/token', {
    method: 'POST',
    credentials: 'same-origin',
    headers: { 'X-CSRF-Token': csrf, Accept: 'application/json' },
  });
  if (!r.ok) throw new Error(`cannot get a token for the API (${r.status})`);
  return (await r.json()) as Minted;
}

/** A session token valid for at least another minute. */
export async function sessionToken(force = false): Promise<Minted> {
  if (!force && cached && cached.expires_at * 1000 - Date.now() > 60_000) return cached;
  if (!inflight) {
    inflight = mint().then(
      (m) => {
        cached = m;
        inflight = null;
        return m;
      },
      (e: unknown) => {
        inflight = null;
        throw e;
      },
    );
  }
  return inflight;
}

/** Forgets the token (at logout). */
export function forgetToken() {
  cached = null;
}

/** fetch for /api/v2 with the session token; once more with a new token after a 401. */
export async function apiFetch(path: string, init: RequestInit = {}): Promise<Response> {
  const send = async (force: boolean) => {
    const t = await sessionToken(force);
    const headers = new Headers(init.headers);
    headers.set('Authorization', 'Bearer ' + t.access_token);
    if (!headers.has('Accept')) headers.set('Accept', 'application/json');
    return fetch(path, { ...init, headers, credentials: 'omit' });
  };
  const r = await send(false);
  return r.status === 401 ? send(true) : r;
}

/** An API answer: its status and decoded JSON body (null when not JSON). */
export interface Answer<T> {
  ok: boolean;
  status: number;
  data: T | null;
  problem: string;
}

/** The text of an API problem detail, or of a web route's error. */
export function problemText(p: unknown, status: number): string {
  const q = (p ?? {}) as { title?: string; detail?: string; error?: string };
  if (q.title && q.detail && q.detail !== q.title) return `${q.title}: ${q.detail}`;
  return q.detail || q.title || q.error || `The request failed (${status}).`;
}

export async function apiJSON<T>(path: string, init: RequestInit = {}): Promise<Answer<T>> {
  const r = await apiFetch(path, init);
  let data: unknown = null;
  try {
    data = await r.json();
  } catch {
    // no JSON body
  }
  return { ok: r.ok, status: r.status, data: r.ok ? (data as T) : null, problem: r.ok ? '' : problemText(data, r.status) };
}

/** JSON request init for apiJSON. */
export function jsonBody(method: string, body: unknown, headers: Record<string, string> = {}): RequestInit {
  return { method, headers: { 'Content-Type': 'application/json', ...headers }, body: JSON.stringify(body) };
}

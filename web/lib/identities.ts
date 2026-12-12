'use client';

// Identity links: the external identities (a CILogon or AmSC identity) a
// user links to their account. The routes are the web interface's
// (/web/api/identities*); each change carries the session's CSRF token.
// The administrators' list and changes are API operations (adminOps.ts).

/** A link, as the routes and the admin API answer it. */
export interface Link {
  id: string;
  issuer: string;
  subject: string;
  user: string;
  provider: string;
  via: 'browser' | 'admin' | 'provisioned';
  linked_at: string;
  verified_at: string;
  linked_by: string;
  email?: string;
  name?: string;
}

/** A provider that takes links. */
export interface LinkProvider {
  name: string;
  type: string;
  issuer: string;
  /** Users link it by a fresh login at the issuer; false: they cannot
   * (an administrator or SCIM provisioning links it). */
  browser: boolean;
}

export interface IdentitiesResponse {
  enabled: boolean;
  user?: string;
  links: Link[];
  providers: LinkProvider[];
  session_fresh?: boolean;
  session_max_age?: number;
}

/** A proof awaiting the user's confirmation. */
export interface Pending {
  provider: string;
  issuer: string;
  subject: string;
  email?: string;
  name?: string;
  via: string;
  verified_at: number;
  account: string;
}

/** A route's error: its code and the server's detail. */
export interface LinkError {
  code: string;
  detail: string;
}

/** What each error code means to the user. */
export const linkErrors: Record<string, string> = {
  taken: 'This identity is linked to another account. It must be unlinked there first.',
  stale: 'The login at the issuer is too old. Start the link again and sign in at the issuer.',
  verification: 'The proof could not be verified.',
  privileged: 'This account cannot have linked identities.',
  suspended: 'Your account is suspended on this access point.',
  disabled_provider: 'That provider does not take links.',
  expired: 'The link took too long, or was started in another browser or login. Start again.',
  denied: 'The issuer did not sign you in.',
  unavailable: 'Linking is unavailable right now; try again later.',
  login_again: 'Linking needs a recent login. Log in again, then link.',
  no_browser_proof: 'This issuer offers no login for linking. An administrator can link the identity to your account, or your site\'s provisioning system can.',
};

async function csrf(): Promise<string> {
  const r = await fetch('/web/api/session', { credentials: 'same-origin', headers: { Accept: 'application/json' } });
  const s = (await r.json()) as { csrf_token?: string };
  return s.csrf_token ?? '';
}

/** Calls a web route that changes something; throws a LinkError on failure. */
export async function linkCall<T>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = { 'X-CSRF-Token': await csrf(), Accept: 'application/json' };
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  const r = await fetch(path, { method, credentials: 'same-origin', headers, body: body === undefined ? undefined : JSON.stringify(body) });
  let data: unknown = null;
  try {
    data = await r.json();
  } catch {
    // no body (204)
  }
  if (!r.ok) {
    const e = (data ?? {}) as { error?: string; detail?: string };
    const code = e.error ?? 'unavailable';
    throw { code, detail: e.detail || linkErrors[code] || `The request failed (${r.status}).` } satisfies LinkError;
  }
  return data as T;
}

/** The text of a LinkError, or of anything else thrown. */
export function linkErrorText(e: unknown): LinkError {
  if (e && typeof e === 'object' && 'code' in e) return e as LinkError;
  return { code: 'unavailable', detail: String(e) };
}

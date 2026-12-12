'use client';

import Link from 'next/link';
import { useCallback, useEffect, useState, type FormEvent } from 'react';

import { Field, PageHead, Panel } from '@/components/ui';
import { fmtShort, loginHref, useSession } from '@/lib/api';
import { adminOps, identitiesPath, runAdminOp } from '@/lib/adminOps';
import type { Link as IdentityLink } from '@/lib/identities';
import { apiJSON } from '@/lib/token';

// Every account's identity links, for the accounts in IRI_ADMINS: list and
// filter, remove any link, and link an identity for an account. Each is a
// call to the API with the session token, recorded in the audit journal.

const via: Record<string, string> = { browser: 'Login', token: 'Token', admin: 'Administrator', provisioned: 'Provisioned' };

export default function AdminIdentities() {
  const { loading, session } = useSession();
  const [links, setLinks] = useState<IdentityLink[] | null>(null);
  const [loadError, setLoadError] = useState('');
  const [result, setResult] = useState<{ ok: boolean; text: string } | null>(null);
  const [user, setUser] = useState('');
  const [issuer, setIssuer] = useState('');
  const [filter, setFilter] = useState({ user: '', issuer: '' });
  const [confirm, setConfirm] = useState<IdentityLink | null>(null);

  const reload = useCallback(async () => {
    const q = new URLSearchParams();
    if (filter.user) q.set('user', filter.user);
    if (filter.issuer) q.set('issuer', filter.issuer);
    const a = await apiJSON<{ links: IdentityLink[] }>(identitiesPath + (q.toString() ? '?' + q.toString() : ''));
    if (!a.ok) {
      setLoadError(a.problem);
      return;
    }
    setLoadError('');
    setLinks(a.data!.links);
  }, [filter]);

  // A filter from the page's address: /admin/identities?user=alice.
  const [ready, setReady] = useState(false);
  useEffect(() => {
    const u = new URLSearchParams(window.location.search).get('user') ?? '';
    if (u) {
      setUser(u);
      setFilter({ user: u, issuer: '' });
    }
    setReady(true);
  }, []);

  useEffect(() => {
    if (session?.admin && ready) void reload();
  }, [session?.admin, ready, reload]);

  const applyFilter = (e: FormEvent) => {
    e.preventDefault();
    setFilter({ user: user.trim(), issuer: issuer.trim() });
  };

  const unlink = async (l: IdentityLink) => {
    const a = await runAdminOp<IdentityLink>(adminOps.unlinkIdentity, { link_id: l.id }, undefined);
    setResult(a.ok ? { ok: true, text: `Unlinked ${l.issuer} ${l.subject} from ${l.user}.` } : { ok: false, text: a.problem });
    await reload();
  };

  if (loading) return <p className="muted">Loading…</p>;
  if (!session)
    return (
      <p>
        <a className="button" href={loginHref('/admin/identities')}>
          Log in
        </a>{' '}
        to manage identity links.
      </p>
    );
  if (!session.admin)
    return (
      <p className="error" id="forbidden">
        Your account is not an administrator of this server.
      </p>
    );

  return (
    <section>
      <PageHead
        title="Identity links"
        crumbs={<Link href="/admin">Admin overview</Link>}
        lede={`External identities linked to accounts. Changes here are calls to the API as ${session.user}, recorded in the server's audit journal.`}
      />
      {result && (
        <p className={result.ok ? 'notice info' : 'notice bad'} id={result.ok ? 'admin-result' : 'admin-error'}>
          {result.text}
        </p>
      )}
      {loadError && <p className="notice bad">{loadError}</p>}
      <form className="toolbar" onSubmit={applyFilter} id="identity-filter">
        <input id="filter-user" className="search" placeholder="Account" aria-label="Account" value={user} onChange={(e) => setUser(e.target.value)} />
        <input id="filter-issuer" className="search" placeholder="Issuer" aria-label="Issuer" value={issuer} onChange={(e) => setIssuer(e.target.value)} />
        <button type="submit" className="secondary" id="filter-apply">
          Filter
        </button>
        {(filter.user || filter.issuer) && (
          <button
            type="button"
            className="link"
            id="filter-clear"
            onClick={() => {
              setUser('');
              setIssuer('');
              setFilter({ user: '', issuer: '' });
            }}
          >
            Show all
          </button>
        )}
      </form>
      <Panel title="Links" aside={links ? `${links.length}` : ''} flush id="admin-links-panel">
        {links && links.length === 0 && (
          <p className="empty" id="admin-no-links" style={{ padding: '1rem' }}>
            No identity links{filter.user || filter.issuer ? ' match' : ''}.
          </p>
        )}
        {links && links.length > 0 && (
          <div className="table-wrap">
            <table id="admin-links">
              <thead>
                <tr>
                  <th>Account</th>
                  <th>Provider</th>
                  <th>Identity</th>
                  <th>Proved by</th>
                  <th>Linked</th>
                  <th>By</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {links.map((l) => (
                  <tr key={l.id} data-link={l.id} data-user={l.user} data-subject={l.subject}>
                    <td>{l.user}</td>
                    <td>
                      {l.provider}
                      <div className="muted small-text">{l.issuer}</div>
                    </td>
                    <td>
                      <code>{l.subject}</code>
                      {(l.name || l.email) && <div className="muted small-text">{[l.name, l.email].filter(Boolean).join(', ')}</div>}
                    </td>
                    <td>{via[l.via] ?? l.via}</td>
                    <td>{fmtShort(Date.parse(l.linked_at) / 1000)}</td>
                    <td>{l.linked_by}</td>
                    <td>
                      <button className="danger small" data-admin-op="identity.unlink" onClick={() => setConfirm(l)}>
                        Unlink
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Panel>
      <LinkForm
        onDone={async (text, ok) => {
          setResult({ ok, text });
          await reload();
        }}
      />
      {confirm && (
        <div className="modal" role="dialog" aria-modal="true" aria-labelledby="confirm-text" id="confirm">
          <div className="panel">
            <p id="confirm-text">
              Unlink {confirm.issuer} <code>{confirm.subject}</code> from <code>{confirm.user}</code>? Its tokens will no longer map to the account.
            </p>
            <button
              id="confirm-yes"
              className="danger"
              onClick={() => {
                const l = confirm;
                setConfirm(null);
                void unlink(l);
              }}
            >
              Unlink
            </button>{' '}
            <button id="confirm-no" className="secondary" onClick={() => setConfirm(null)}>
              Cancel
            </button>
          </div>
        </div>
      )}
    </section>
  );
}

/** Links an identity for an account, with no proof. */
function LinkForm({ onDone }: { onDone: (text: string, ok: boolean) => Promise<void> }) {
  const [user, setUser] = useState('');
  const [provider, setProvider] = useState('');
  const [subject, setSubject] = useState('');
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const a = await runAdminOp<IdentityLink>(adminOps.linkIdentity, {}, { user: user.trim(), provider: provider.trim(), subject: subject.trim() });
    if (a.ok) {
      setSubject('');
      await onDone(`Linked ${a.data!.provider} identity ${a.data!.subject} to ${a.data!.user}.`, true);
    } else {
      await onDone(a.problem, false);
    }
  };
  return (
    <Panel title="Link an identity for an account" id="admin-link">
      <p className="muted small-text">The link needs no proof from the user; it is recorded as made by an administrator. An identity linked to another account is refused.</p>
      <form onSubmit={(e) => void submit(e)}>
        <div className="fields cols-3">
          <Field label="Account" htmlFor="link-user">
            <input id="link-user" required value={user} onChange={(e) => setUser(e.target.value)} />
          </Field>
          <Field label="Provider" htmlFor="link-provider" help="An entry of IRI_AUTH_PROVIDERS that takes links.">
            <input id="link-provider" required value={provider} onChange={(e) => setProvider(e.target.value)} />
          </Field>
          <Field label="Subject" htmlFor="link-subject">
            <input id="link-subject" className="mono" required value={subject} onChange={(e) => setSubject(e.target.value)} />
          </Field>
        </div>
        <p>
          <button type="submit" data-admin-op="identity.link" id="link-submit">
            Link
          </button>
        </p>
      </form>
    </Panel>
  );
}

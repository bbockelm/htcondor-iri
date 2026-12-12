'use client';

import { useCallback, useEffect, useState, type FormEvent } from 'react';

import { PageHead, Panel, Spinner } from '@/components/ui';
import { fmtShort, loginHref, useSession } from '@/lib/api';
import {
  linkCall,
  linkErrors,
  linkErrorText,
  type IdentitiesResponse,
  type Link,
  type LinkError,
  type LinkProvider,
  type Pending,
} from '@/lib/identities';

// The user's linked identities: external identities (CILogon, AmSC) that
// act as their account at the API. A link needs fresh proof, a login at
// the issuer or a token minted minutes ago, and the user's confirmation.

const via: Record<string, string> = {
  browser: 'Login at the issuer',
  token: 'Token',
  admin: 'Administrator',
  provisioned: 'Provisioned',
};

export default function Identities() {
  const { loading, session } = useSession();
  const [data, setData] = useState<IdentitiesResponse | null>(null);
  const [loadError, setLoadError] = useState<LinkError | null>(null);
  const [pending, setPending] = useState<Pending | null>(null);
  const [error, setError] = useState<LinkError | null>(null);
  const [result, setResult] = useState('');
  const [busy, setBusy] = useState(false);
  const [unlink, setUnlink] = useState<Link | null>(null);

  const reload = useCallback(async () => {
    try {
      const [ids, p] = await Promise.all([
        linkCall<IdentitiesResponse>('GET', '/web/api/identities'),
        linkCall<{ pending: Pending | null }>('GET', '/web/api/identities/pending'),
      ]);
      setData(ids);
      setPending(p.pending);
      setLoadError(null);
    } catch (e) {
      setLoadError(linkErrorText(e));
    }
  }, []);

  useEffect(() => {
    // A browser proof comes back here with ?confirm=1 or ?link_error=.
    const q = new URLSearchParams(window.location.search);
    const code = q.get('link_error');
    if (code) setError({ code, detail: linkErrors[code] ?? linkErrors.verification });
    if (code || q.has('confirm')) window.history.replaceState(null, '', '/identities');
  }, []);

  useEffect(() => {
    if (session) void reload();
  }, [session, reload]);

  /** Runs act, then reads the page's data again. */
  const act = async (f: () => Promise<string>) => {
    setBusy(true);
    setError(null);
    setResult('');
    try {
      setResult(await f());
    } catch (e) {
      setError(linkErrorText(e));
    }
    await reload();
    setBusy(false);
  };

  if (loading) return <p className="muted">Loading…</p>;
  if (!session)
    return (
      <p>
        <a className="button" href={loginHref('/identities')}>
          Log in
        </a>{' '}
        to see your linked identities.
      </p>
    );

  return (
    <section>
      <PageHead
        title="Linked identities"
        lede={
          <>
            External identities linked to your account <code>{session.user}</code>. A token from a linked identity, such as a CILogon token or an AmSC Keycard,
            acts as <code>{session.user}</code> at the API. Each link needs fresh proof that the identity is yours.
          </>
        }
      />
      {error && (
        <div className="notice bad" id="link-error" role="alert" data-code={error.code}>
          {error.detail}
          {error.code === 'login_again' && (
            <div className="actions">
              <a className="button small" id="link-login-again" href={loginHref('/identities')}>
                Log in again
              </a>
            </div>
          )}
        </div>
      )}
      {result && (
        <p className="notice info" id="link-result">
          {result}
        </p>
      )}
      {loadError && (
        <p className="notice bad" id="identities-error">
          {loadError.detail}
        </p>
      )}
      {pending && (
        <Panel title="Confirm the link" id="link-confirm">
          <p id="link-confirm-text">
            Link this <strong>{pending.provider}</strong> identity (<code>{pending.subject}</code>
            {pending.email || pending.name ? <>, {[pending.name, pending.email].filter(Boolean).join(', ')}</> : null}) to{' '}
            <code>{pending.account}</code>?
          </p>
          <dl className="facts">
            <div>
              <dt>Issuer</dt>
              <dd>{pending.issuer}</dd>
            </div>
            <div>
              <dt>Proved by</dt>
              <dd>
                {via[pending.via] ?? pending.via}, {fmtShort(pending.verified_at)}
              </dd>
            </div>
          </dl>
          <p className="actions">
            <button
              id="link-confirm-yes"
              disabled={busy}
              onClick={() =>
                void act(async () => {
                  const r = await linkCall<{ link: Link }>('POST', '/web/api/identities/confirm');
                  return `Linked ${r.link.provider} identity ${r.link.subject} to ${r.link.user}.`;
                })
              }
            >
              Link it
            </button>{' '}
            <button
              id="link-confirm-no"
              className="secondary"
              disabled={busy}
              onClick={() =>
                void act(async () => {
                  await linkCall('DELETE', '/web/api/identities/pending');
                  return 'Nothing was linked.';
                })
              }
            >
              Cancel
            </button>
          </p>
        </Panel>
      )}
      {data && !data.enabled && (
        <p className="empty" id="no-linking">
          This server offers no identity linking.
        </p>
      )}
      {data && data.enabled && (
        <>
          <Panel title="Your linked identities" aside={`${data.links.length}`} flush id="links-panel">
            {data.links.length === 0 ? (
              <p className="empty" id="no-links" style={{ padding: '1rem' }}>
                No linked identities.
              </p>
            ) : (
              <div className="table-wrap">
                <table id="links">
                  <thead>
                    <tr>
                      <th>Provider</th>
                      <th>Identity</th>
                      <th>Proved by</th>
                      <th>Linked</th>
                      <th>Last proved</th>
                      <th />
                    </tr>
                  </thead>
                  <tbody>
                    {data.links.map((l) => (
                      <tr key={l.id} data-link={l.id} data-subject={l.subject}>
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
                        <td>{fmtShort(Date.parse(l.verified_at) / 1000)}</td>
                        <td>
                          <button className="danger small" disabled={busy} onClick={() => setUnlink(l)}>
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
          {data.session_fresh === false && (
            <div className="notice" id="link-stale-session">
              Linking needs a login from the last {Math.round((data.session_max_age ?? 900) / 60)} minutes.
              <div className="actions">
                <a className="button small" href={loginHref('/identities')}>
                  Log in again
                </a>
              </div>
            </div>
          )}
          {data.providers.length === 0 && <p className="empty">No provider of this server takes links.</p>}
          <div className="grid cols-2">
            {data.providers.map((p) => (
              <ProviderPanel key={p.name} p={p} busy={busy} act={act} />
            ))}
          </div>
        </>
      )}
      {!data && !loadError && <Spinner label="loading" />}
      {unlink && (
        <div className="modal" role="dialog" aria-modal="true" aria-labelledby="confirm-text" id="confirm">
          <div className="panel">
            <p id="confirm-text">
              Unlink the {unlink.provider} identity <code>{unlink.subject}</code> from <code>{unlink.user}</code>? Its tokens will no longer act as your
              account.
            </p>
            <button
              id="confirm-yes"
              className="danger"
              onClick={() => {
                const l = unlink;
                setUnlink(null);
                void act(async () => {
                  await linkCall('DELETE', '/web/api/identities/' + encodeURIComponent(l.id));
                  return `Unlinked ${l.provider} identity ${l.subject}.`;
                });
              }}
            >
              Unlink
            </button>{' '}
            <button id="confirm-no" className="secondary" onClick={() => setUnlink(null)}>
              Cancel
            </button>
          </div>
        </div>
      )}
    </section>
  );
}

/** How to prove an identity of one provider. */
function ProviderPanel({ p, busy, act }: { p: LinkProvider; busy: boolean; act: (f: () => Promise<string>) => Promise<void> }) {
  const [token, setToken] = useState('');
  const submit = (e: FormEvent) => {
    e.preventDefault();
    void act(async () => {
      await linkCall('POST', '/web/api/identities/link-token', { provider: p.name, token });
      setToken('');
      return 'The token proves the identity; confirm the link above.';
    });
  };
  const browser = () =>
    void act(async () => {
      const r = await linkCall<{ url: string }>('POST', '/web/api/identities/link', { provider: p.name });
      window.location.assign(r.url);
      return `Sending you to ${p.name}…`;
    });
  return (
    <Panel title={`Link a ${p.name} identity`} aside={p.issuer} id={'link-provider-' + p.name}>
      {p.browser && (
        <>
          <p className="muted small-text">Log in at the issuer now; the identity you log in as is linked.</p>
          <p>
            <button id={'link-browser-' + p.name} disabled={busy} onClick={browser}>
              Log in at {p.name}
            </button>
          </p>
        </>
      )}
      <form onSubmit={submit} id={'link-token-form-' + p.name}>
        <div className="field">
          <label htmlFor={'link-token-' + p.name}>{p.browser ? 'Or paste a token' : 'Paste a token'}</label>
          <textarea
            id={'link-token-' + p.name}
            className="mono"
            rows={3}
            value={token}
            spellCheck={false}
            autoComplete="off"
            onChange={(e) => setToken(e.target.value)}
          />
          <p className="help">
            A token from {p.issuer}
            {p.audience ? (
              <>
                {' '}
                for the audience <code>{p.audience}</code>
              </>
            ) : null}
            , minted in the last {Math.round(p.token_max_age / 60)} minutes. It is checked once and not kept.
          </p>
        </div>
        <p>
          <button type="submit" className="secondary" id={'link-token-submit-' + p.name} disabled={busy || !token.trim()}>
            Check the token
          </button>
        </p>
      </form>
    </Panel>
  );
}

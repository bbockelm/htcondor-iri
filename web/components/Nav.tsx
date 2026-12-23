'use client';

import Link from 'next/link';
import { usePathname } from 'next/navigation';
import { useEffect, useState } from 'react';

import { loginHref, logout, useJSON, useSession, type Info } from '@/lib/api';
import { forgetToken } from '@/lib/token';

// The sidebar: the facility, the pages, and who is logged in. Below
// 900 px wide it is a drawer behind the top bar's menu button.
export function Nav() {
  const path = usePathname();
  const info = useJSON<Info>('/web/api/info');
  const { loading, session } = useSession();
  const [open, setOpen] = useState(false);
  // A navigation closes the drawer.
  useEffect(() => setOpen(false), [path]);
  const facility = info.state === 'ok' ? info.data.facility : '';
  const title = facility || 'IRI Facility API';
  const link = (href: string, label: string) => (
    <Link href={href} className={path === href || (href !== '/' && path.startsWith(href + '/')) ? 'active' : ''}>
      {label}
    </Link>
  );
  return (
    <>
      <div className="topbar">
        <button type="button" aria-label="Open menu" id="menu" onClick={() => setOpen(true)}>
          ☰
        </button>
        <span className="name">{title}</span>
        {!loading && !session && (
          <a className="button" id="login-top" href={loginHref('/activity')}>
            Log in
          </a>
        )}
      </div>
      <div className={'backdrop' + (open ? ' open' : '')} aria-hidden="true" onClick={() => setOpen(false)} />
      <header className={'sidebar' + (open ? ' open' : '')}>
        <div className="brand">
          <div className="name" title={title}>
            {title}
          </div>
          <div className="tagline">IRI Facility API</div>
          <button type="button" className="close" aria-label="Close menu" onClick={() => setOpen(false)}>
            ✕
          </button>
        </div>
        <nav>
          {link('/', 'Home')}
          {session && link('/activity', 'My activity')}
          {session && link('/submit', 'Submit a job')}
          {session && link('/files', 'Files')}
          {session?.linking && link('/identities', 'Linked identities')}
          <div className="group">Reference</div>
          {link('/docs', 'Documentation')}
          {link('/api-reference', 'API reference')}
          {session && link('/info', 'Server info')}
          {session?.admin && (
            <>
              <div className="group">Administration</div>
              {link('/admin', 'Admin')}
              {link('/admin/identities', 'Identity links')}
            </>
          )}
        </nav>
        {session?.version && (
          <Link href="/info" className="version" id="nav-version" title="Server info">
            htcondor-iri {session.version}
          </Link>
        )}
        <div className="who">
          {loading ? null : session ? (
            <>
              <span id="whoami" title={session.user}>
                {session.user}
              </span>
              <button
                id="logout"
                type="button"
                onClick={() =>
                  (forgetToken(), logout(session.csrf_token)).then(
                    () => window.location.assign('/'),
                    () => window.location.assign('/'),
                  )
                }
              >
                Log out
              </button>
            </>
          ) : (
            <a id="login" className="button primary" href={loginHref('/activity')}>
              Log in
            </a>
          )}
        </div>
      </header>
    </>
  );
}

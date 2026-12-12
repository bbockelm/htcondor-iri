'use client';

import Link from 'next/link';
import { usePathname } from 'next/navigation';

import { loginHref, logout, useJSON, useSession, type Info } from '@/lib/api';
import { forgetToken } from '@/lib/token';

export function Nav() {
  const path = usePathname();
  const info = useJSON<Info>('/web/api/info');
  const { loading, session } = useSession();
  const facility = info.state === 'ok' ? info.data.facility : '';
  const link = (href: string, label: string) => (
    <Link href={href} className={path === href || (href !== '/' && path.startsWith(href + '/')) ? 'active' : ''}>
      {label}
    </Link>
  );
  return (
    <header className="nav">
      <span className="brand">{facility ? `${facility} IRI API` : 'IRI API'}</span>
      <nav>
        {link('/', 'Home')}
        {session && link('/activity', 'My activity')}
        {session && link('/submit', 'Submit a job')}
        {session && link('/files', 'Files')}
        {session?.admin && link('/admin', 'Admin')}
        {link('/docs', 'Documentation')}
        {link('/api-reference', 'API reference')}
      </nav>
      <span className="who">
        {loading ? null : session ? (
          <>
            <span id="whoami">{session.user}</span>
            <button
              id="logout"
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
          <a id="login" className="button" href={loginHref('/activity')}>
            Log in
          </a>
        )}
      </span>
    </header>
  );
}

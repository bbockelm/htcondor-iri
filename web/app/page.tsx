'use client';

import Link from 'next/link';
import { useEffect, useState } from 'react';

import { Dashboard } from '@/components/Dashboard';
import { loginHref, useJSON, useSession, type Info } from '@/lib/api';

const loginErrors: Record<string, string> = {
  expired: 'The login took too long or was started in another browser. Please log in again.',
  denied: 'The identity provider did not sign you in.',
  unmapped: 'Your identity is not mapped to an account at this facility. Ask the facility to add it.',
  failed: 'The login could not be completed. Please try again.',
  unavailable: 'The identity provider cannot be reached right now.',
};

export default function Home() {
  const info = useJSON<Info>('/web/api/info');
  const { loading, session } = useSession();
  const [loginError, setLoginError] = useState('');
  useEffect(() => {
    const code = new URLSearchParams(window.location.search).get('login_error');
    if (code) setLoginError(loginErrors[code] ?? loginErrors.failed);
  }, []);
  const facility = info.state === 'ok' ? info.data.facility : '';
  return (
    <section>
      <h1>{facility || 'IRI Facility API'}</h1>
      <p>
        This server answers the DOE IRI Facility API for an HTCondor access point. Programs reach the API at{' '}
        <code>/api/v2</code> with a bearer token; this site shows the activity of your API jobs and filesystem
        tasks, the documentation and the API reference.
      </p>
      {loginError && (
        <p className="error" id="login-error">
          {loginError}
        </p>
      )}
      {loading ? null : session ? (
        <p>
          Logged in as <strong>{session.user}</strong>. See <Link href="/activity">your activity</Link>
          {session.admin && (
            <>
              {' '}
              or the <Link href="/admin">admin overview</Link>
            </>
          )}
          .
        </p>
      ) : (
        <p>
          <a className="button" id="login-main" href={loginHref('/activity')}>
            Log in{info.state === 'ok' && info.data.provider ? ` with ${info.data.provider}` : ''}
          </a>
        </p>
      )}
      {session && <Dashboard />}
      <ul>
        <li>
          <Link href="/docs">Documentation</Link>
        </li>
        <li>
          <Link href="/api-reference">API reference</Link> (the served OpenAPI document)
        </li>
      </ul>
    </section>
  );
}

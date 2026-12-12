'use client';

import Link from 'next/link';
import { useEffect, useRef, useState } from 'react';

import { loginHref, useJSON, useSession, type Info } from '@/lib/api';
import { sessionToken } from '@/lib/token';

interface SwaggerUI {
  authActions: { authorize: (a: Record<string, unknown>) => void };
  fn: { requestSnippetGenerator_curl_bash?: (req: unknown) => string };
}

interface SwaggerUIBundle {
  (opts: Record<string, unknown>): SwaggerUI;
}

declare global {
  interface Window {
    SwaggerUIBundle?: SwaggerUIBundle;
  }
}

/** Loads a script from this server once. */
function loadScript(src: string): Promise<void> {
  return new Promise((resolve, reject) => {
    const existing = document.querySelector(`script[src="${src}"]`);
    if (existing) {
      if (window.SwaggerUIBundle) resolve();
      else existing.addEventListener('load', () => resolve());
      return;
    }
    const s = document.createElement('script');
    s.src = src;
    s.onload = () => resolve();
    s.onerror = () => reject(new Error('cannot load ' + src));
    document.head.appendChild(s);
  });
}

/** The security scheme the API's document names for bearer tokens. */
const scheme = 'HTTPBearer';

/**
 * The curl command Swagger UI shows for a request, with the bearer token's
 * header read from ~/.iri-auth (as the documentation's examples do), so
 * that a copied command does not put the token in its arguments.
 */
function curlWithHeaderFile(cmd: string): string {
  return cmd.replace(/-H\s+'Authorization:\s*Bearer\s+[^']*'/gi, '-H @$HOME/.iri-auth');
}

function authorize(ui: SwaggerUI, token: string) {
  ui.authActions.authorize({ [scheme]: { name: scheme, schema: { type: 'http', scheme: 'bearer' }, value: token } });
}

// Swagger UI (its prebuilt bundle, served from this server) over the
// server's OpenAPI document. Logged in, the document is the web
// interface's copy with the user's own values as examples, and Swagger is
// authorized with a session token (renewed while the page is open), so
// try-it-out calls the API as the user like any client. Logged out, it is
// the API's document; Authorize with a bearer token to try operations.
export default function APIReference() {
  const info = useJSON<Info>('/web/api/info');
  const { loading, session } = useSession();
  const ref = useRef<HTMLDivElement>(null);
  const [err, setErr] = useState('');
  const [until, setUntil] = useState<number | null>(null);
  const apiDoc = info.state === 'ok' ? info.data.openapi : null;
  const url = loading || !apiDoc ? null : session ? '/web/api/openapi.json' : apiDoc;
  const user = session?.user ?? '';
  const csrf = session?.csrf_token ?? '';
  useEffect(() => {
    if (!url) return;
    let live = true;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const css = document.createElement('link');
    css.rel = 'stylesheet';
    css.href = '/swagger/swagger-ui.css';
    document.head.appendChild(css);
    loadScript('/swagger/swagger-ui-bundle.js').then(
      () => {
        if (!live || !ref.current || !window.SwaggerUIBundle) return;
        let built: SwaggerUI | undefined;
        const ui = window.SwaggerUIBundle({
          domNode: ref.current,
          url,
          validatorUrl: 'none',
          deepLinking: false,
          tryItOutEnabled: false,
          persistAuthorization: false,
          // The one snippet: Swagger UI's bash curl command, with the token's
          // header read from a file.
          requestSnippetsEnabled: true,
          requestSnippets: {
            generators: { curl_file: { title: 'curl', syntax: 'bash' } },
            languages: ['curl_file'],
            defaultExpanded: true,
          },
          fn: {
            requestSnippetGenerator_curl_file: (req: unknown) =>
              curlWithHeaderFile(built?.fn.requestSnippetGenerator_curl_bash?.(req) ?? ''),
          },
          // The filled document is asked for with the CSRF token.
          requestInterceptor: (req: { url: string; headers: Record<string, string> }) => {
            if (csrf && new URL(req.url, window.location.origin).pathname === '/web/api/openapi.json') req.headers['X-CSRF-Token'] = csrf;
            return req;
          },
        });
        built = ui;
        if (!user) return;
        // Authorize now, and again a minute before each token expires.
        const renew = async () => {
          try {
            const t = await sessionToken();
            if (!live) return;
            authorize(ui, t.access_token);
            setUntil(t.expires_at);
            timer = setTimeout(renew, Math.max(5_000, t.expires_at * 1000 - Date.now() - 60_000));
          } catch (e) {
            if (live) setErr(String(e));
          }
        };
        void renew();
      },
      (e: unknown) => setErr(String(e)),
    );
    return () => {
      live = false;
      clearTimeout(timer);
      css.remove();
    };
  }, [url, user, csrf]);
  return (
    <section>
      <h1>API reference</h1>
      <p className="muted">
        The OpenAPI document this server serves at <a href={apiDoc ?? '/api/v2/openapi.json'}>{apiDoc ?? '/api/v2/openapi.json'}</a>.
      </p>
      {session ? (
        <p className="notice" id="try-as">
          Authorized as <strong>{session.user}</strong>
          {until && <> with a session token, renewed while this page is open</>}: <em>Try it out</em> calls the API as you,
          with your own resources, jobs and files filled in.
        </p>
      ) : (
        !loading && (
          <p className="notice" id="try-as">
            <a href={loginHref()}>Log in</a> to try operations as yourself, or <em>Authorize</em> with a bearer token.
          </p>
        )
      )}
      <p className="muted" id="curl-note">
        The curl commands read the token&apos;s header from <code>~/.iri-auth</code>, as in{' '}
        <Link href="/docs/using/clients#curl">Client tools</Link>.
      </p>
      {err && <p className="error">{err}</p>}
      <div ref={ref} id="swagger" />
    </section>
  );
}

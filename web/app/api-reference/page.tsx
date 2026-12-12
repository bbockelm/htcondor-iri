'use client';

import { useEffect, useRef, useState } from 'react';

import { loginHref, useJSON, useSession, type Info } from '@/lib/api';
import { asMe, type SwaggerRequest } from '@/lib/asme';

interface SwaggerUIBundle {
  (opts: Record<string, unknown>): unknown;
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

// Swagger UI (its prebuilt bundle, served from this server) over the
// server's OpenAPI document. Logged in, the document is the web
// interface's copy with the user's own values as examples, and try-it-out
// runs as the user through the web session; logged out, it is the API's
// document and try-it-out needs a bearer token (Authorize).
export default function APIReference() {
  const info = useJSON<Info>('/web/api/info');
  const { loading, session } = useSession();
  const ref = useRef<HTMLDivElement>(null);
  const [err, setErr] = useState('');
  const apiDoc = info.state === 'ok' ? info.data.openapi : null;
  const url = loading || !apiDoc ? null : session ? '/web/api/openapi.json' : apiDoc;
  const csrf = session?.csrf_token ?? '';
  useEffect(() => {
    if (!url) return;
    let live = true;
    const css = document.createElement('link');
    css.rel = 'stylesheet';
    css.href = '/swagger/swagger-ui.css';
    document.head.appendChild(css);
    loadScript('/swagger/swagger-ui-bundle.js').then(
      () => {
        if (!live || !ref.current || !window.SwaggerUIBundle) return;
        window.SwaggerUIBundle({
          domNode: ref.current,
          url,
          validatorUrl: 'none',
          deepLinking: false,
          tryItOutEnabled: false,
          requestInterceptor: (req: SwaggerRequest) => (csrf ? asMe(req, csrf) : req),
        });
      },
      (e: unknown) => setErr(String(e)),
    );
    return () => {
      live = false;
      css.remove();
    };
  }, [url, csrf]);
  return (
    <section>
      <h1>API reference</h1>
      <p className="muted">
        The OpenAPI document this server serves at <a href={apiDoc ?? '/api/v2/openapi.json'}>{apiDoc ?? '/api/v2/openapi.json'}</a>.
      </p>
      {session ? (
        <p className="notice" id="try-as">
          <em>Try it out</em> runs each operation as <strong>{session.user}</strong>, through your web session, with your own
          resources, jobs and files filled in. To use a bearer token instead, <em>Authorize</em> with it.
        </p>
      ) : (
        !loading && (
          <p className="notice" id="try-as">
            <a href={loginHref()}>Log in</a> to try operations as yourself, or <em>Authorize</em> with a bearer token.
          </p>
        )
      )}
      {err && <p className="error">{err}</p>}
      <div ref={ref} id="swagger" />
    </section>
  );
}

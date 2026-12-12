'use client';

import { useEffect, useRef, useState } from 'react';

import { useJSON, type Info } from '@/lib/api';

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
// server's own OpenAPI document. Try-it-out calls go to this server only
// (the CSP's connect-src is 'self'); authorize with a bearer token from
// one of the deployment's issuers.
export default function APIReference() {
  const info = useJSON<Info>('/web/api/info');
  const ref = useRef<HTMLDivElement>(null);
  const [err, setErr] = useState('');
  const url = info.state === 'ok' ? info.data.openapi : null;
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
        });
      },
      (e: unknown) => setErr(String(e)),
    );
    return () => {
      live = false;
      css.remove();
    };
  }, [url]);
  return (
    <section>
      <h1>API reference</h1>
      <p className="muted">
        The OpenAPI document this server serves at <a href={url ?? '/api/v2/openapi.json'}>{url ?? '/api/v2/openapi.json'}</a>.
        Use <em>Authorize</em> with a bearer token to try operations.
      </p>
      {err && <p className="error">{err}</p>}
      <div ref={ref} id="swagger" />
    </section>
  );
}

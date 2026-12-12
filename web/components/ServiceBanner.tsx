'use client';

import { useEffect, useState } from 'react';

import { servicePath, type ServiceState } from '@/lib/adminOps';

// The service mode, for every page: a banner while the service is
// read-only or in maintenance. Read from the API's public
// GET /api/v2/x-htcondor/service at load, every 30 s while the tab is
// shown, and when an admin page changes the mode (the service-changed
// event).

const interval = 30_000;

export const serviceChanged = 'iri-service-changed';

export function ServiceBanner() {
  const [st, setSt] = useState<ServiceState | null>(null);
  useEffect(() => {
    let live = true;
    const load = () => {
      if (document.visibilityState === 'hidden') return;
      fetch(servicePath, { credentials: 'omit', headers: { Accept: 'application/json' } })
        .then((r) => (r.ok ? (r.json() as Promise<ServiceState>) : null))
        .then((s) => live && setSt(s))
        .catch(() => undefined);
    };
    load();
    const t = setInterval(load, interval);
    document.addEventListener('visibilitychange', load);
    window.addEventListener(serviceChanged, load);
    return () => {
      live = false;
      clearInterval(t);
      document.removeEventListener('visibilitychange', load);
      window.removeEventListener(serviceChanged, load);
    };
  }, []);
  if (!st || st.mode === 'normal') return null;
  const what = st.mode === 'maintenance' ? 'in maintenance' : 'read-only';
  return (
    <div className="banner" id="service-banner" data-mode={st.mode} role="status">
      <strong>The service is {what}.</strong> You can look at your jobs and files; submitting, changing or cancelling jobs and
      changing files are refused until it resumes.
      {st.message && <span id="service-message"> {st.message}</span>}
      {st.until && <span> Expected back by {new Date(st.until).toLocaleString()}.</span>}
    </div>
  );
}

'use client';

import Link from 'next/link';
import { useEffect, useState } from 'react';

import { StateBadge, shortID } from '@/components/ActivityTable';
import { fmtTime, loginHref, useJSON, type Row } from '@/lib/api';

interface Detail extends Row {
  job_spec?: unknown;
  notes?: string[];
  hold_reason?: string;
  request?: unknown;
  output?: unknown;
}

function usePathParams(): [string, string] | null {
  const [p, setP] = useState<[string, string] | null>(null);
  useEffect(() => {
    const parts = window.location.pathname.split('/').filter(Boolean);
    setP(parts.length === 3 ? [decodeURIComponent(parts[1]), decodeURIComponent(parts[2])] : ['', '']);
  }, []);
  return p;
}

export default function DetailPage() {
  const where = usePathParams();
  const path = where && where[0] ? `/web/api/activity/${encodeURIComponent(where[0])}/${encodeURIComponent(where[1])}` : null;
  const d = useJSON<Detail>(path);
  if (where && !where[0]) return <p className="error">No such page.</p>;
  if (!where || d.state === 'loading') return <p>Loading…</p>;
  if (d.state === 'error') {
    if (d.error.status === 401)
      return (
        <p>
          <a className="button" href={loginHref()}>
            Log in
          </a>{' '}
          to see this.
        </p>
      );
    return (
      <section>
        <p className="error" id="detail-error">
          {d.error.message}
        </p>
        <Link href="/activity">Back to your activity</Link>
      </section>
    );
  }
  const r = d.data;
  return (
    <section>
      <p className="muted">
        <Link href="/activity">Activity</Link> / {r.kind}
      </p>
      <h1 id="detail-title">
        {r.kind === 'job' ? 'Job' : 'Task'} {shortID(r)} <StateBadge state={r.state} />
      </h1>
      <table className="small" id="detail">
        <tbody>
          <tr><th>ID</th><td className="mono">{r.id}</td></tr>
          {r.name && <tr><th>Name</th><td>{r.name}</td></tr>}
          {r.operation && <tr><th>Operation</th><td><code>{r.operation}</code></td></tr>}
          {r.path && <tr><th>Path</th><td className="mono">{r.path}</td></tr>}
          {r.resource && <tr><th>Resource</th><td>{r.resource}</td></tr>}
          <tr><th>State</th><td>{r.state}{r.message ? ` — ${r.message}` : ''}</td></tr>
          {r.exit_code !== undefined && <tr><th>Exit code</th><td>{r.exit_code}</td></tr>}
          {r.hold_reason && <tr><th>Hold reason</th><td>{r.hold_reason}</td></tr>}
          <tr><th>Submitted</th><td>{fmtTime(r.submitted)}</td></tr>
          <tr><th>Started</th><td>{fmtTime(r.started)}</td></tr>
          <tr><th>Finished</th><td>{fmtTime(r.finished)}</td></tr>
          <tr><th>Where</th><td>{r.in_queue ? 'in the queue' : 'history'}</td></tr>
          {r.notes && <tr><th>Notes</th><td>{r.notes.join('; ')}</td></tr>}
        </tbody>
      </table>
      {r.job_spec !== undefined && (
        <>
          <h2>Job specification</h2>
          <pre id="job-spec">{JSON.stringify(r.job_spec, null, 2)}</pre>
        </>
      )}
      {r.request !== undefined && (
        <>
          <h2>Request</h2>
          <pre id="task-request">{JSON.stringify(r.request, null, 2)}</pre>
        </>
      )}
      {r.kind === 'task' && (
        <>
          <h2>Result</h2>
          {r.output === undefined ? (
            <p className="empty">{r.result || 'No result yet.'}</p>
          ) : (
            <pre id="task-output">{typeof r.output === 'string' ? r.output : JSON.stringify(r.output, null, 2)}</pre>
          )}
        </>
      )}
    </section>
  );
}

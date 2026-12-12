'use client';

import Link from 'next/link';
import { useEffect, useState } from 'react';

import { StateBadge, shortID } from '@/components/ActivityTable';
import { fmtTime, loginHref, useJSON, useSession, type Row } from '@/lib/api';
import { useEvents } from '@/lib/events';
import { useFacility } from '@/lib/facility';
import { usePathParams } from '@/lib/path';
import { apiJSON } from '@/lib/token';

const cancellable = new Set(['new', 'queued', 'active', 'held']);

/** The job or task as the IRI API answers it, as the user. */
function useFromAPI(kind: string, id: string, version: number): { path: string; data: unknown; problem: string } | null {
  const info = useFacility();
  const computes = info.state === 'ok' ? info.data.resources.filter((r) => r.kind === 'compute').map((r) => r.id) : null;
  const [v, setV] = useState<{ path: string; data: unknown; problem: string } | null>(null);
  const key = computes?.join(',');
  useEffect(() => {
    if (!kind || !id || key === undefined) return;
    let live = true;
    (async () => {
      const paths =
        kind === 'task'
          ? [`/api/v2/task/${encodeURIComponent(id)}`]
          : (key ? key.split(',') : []).map((r) => `/api/v2/compute/status/${encodeURIComponent(r)}/${encodeURIComponent(id)}?include_spec=true`);
      let last = { path: paths[0] ?? '', data: null as unknown, problem: 'No compute resource.' };
      for (const p of paths) {
        const a = await apiJSON<unknown>(p);
        last = { path: p, data: a.data, problem: a.problem };
        if (a.ok) break;
      }
      if (live) setV(last);
    })();
    return () => {
      live = false;
    };
  }, [kind, id, key, version]);
  return v;
}

interface Detail extends Row {
  job_spec?: unknown;
  notes?: string[];
  hold_reason?: string;
  request?: unknown;
  output?: unknown;
}

export default function DetailPage() {
  const where = usePathParams('activity');
  const path = where && where[0] ? `/web/api/activity/${encodeURIComponent(where[0])}/${encodeURIComponent(where[1])}` : null;
  const [version, setVersion] = useState(0);
  const d = useJSON<Detail>(path, version);
  const { session } = useSession();
  const kind = where?.[0] ?? '';
  const id = where?.[1] ?? '';
  // Read again when the stream says this job or task changed.
  const live = useEvents(
    (e) => {
      if (e.type === 'reset' || (e.type === 'row' && e.row?.kind === kind && e.row?.id === id) || (e.type === 'gone' && e.kind === kind && e.id === id))
        setVersion((v) => v + 1);
    },
    !!session && !!id,
  );
  const api = useFromAPI(kind, id, version);
  const [problem, setProblem] = useState('');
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
    // A job just submitted reaches the activity a moment later: the
    // stream says when.
    return (
      <section>
        <p className="error" id="detail-error">
          {d.error.message}
        </p>
        <p className="muted">
          <span id="live" data-live={live ? 'on' : 'off'}>
            {live ? 'Updates live.' : ''}
          </span>
        </p>
        <Link href="/activity">Back to your activity</Link>
      </section>
    );
  }
  const r = d.data;
  const cancel = async () => {
    if (!api?.path) return;
    const res = api.path.split('/')[5];
    const a = await apiJSON(`/api/v2/compute/cancel/${res}/${encodeURIComponent(r.id)}`, { method: 'DELETE' });
    if (!a.ok) setProblem(a.problem);
    else setVersion((v) => v + 1);
  };
  return (
    <section>
      <p className="muted">
        <Link href="/activity">Activity</Link> / {r.kind}
      </p>
      <h1 id="detail-title">
        {r.kind === 'job' ? 'Job' : 'Task'} {shortID(r)} <StateBadge state={r.state} />
      </h1>
      <p className="muted">
        <span id="live" data-live={live ? 'on' : 'off'}>
          {live ? 'Updates live.' : ''}
        </span>
        {r.test && <span className="state test-mark">test</span>}
        {r.kind === 'job' && cancellable.has(r.state) && api?.data != null && (
          <>
            {' '}
            <button id="cancel" type="button" onClick={() => void cancel()}>
              Cancel job
            </button>
          </>
        )}
      </p>
      {problem && (
        <p className="error" id="detail-problem">
          {problem}
        </p>
      )}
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
      <details id="api-answer">
        <summary>
          From the IRI API: <code>GET {api?.path ?? '…'}</code>
        </summary>
        {api == null ? <p>Loading…</p> : api.problem ? <p className="error">{api.problem}</p> : <pre>{JSON.stringify(api.data, null, 2)}</pre>}
      </details>
    </section>
  );
}

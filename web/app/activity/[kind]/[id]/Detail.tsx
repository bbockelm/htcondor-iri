'use client';

import Link from 'next/link';
import { useEffect, useState } from 'react';

import { StateBadge, shortID } from '@/components/ActivityTable';
import { JobSpecView } from '@/components/JobSpecView';
import { Disclosure, PageHead, Panel, Spinner } from '@/components/ui';
import { fmtDuration, fmtTime, loginHref, useJSON, useSession, type Row } from '@/lib/api';
import { useEvents } from '@/lib/events';
import { useFacility } from '@/lib/facility';
import { usePathParams } from '@/lib/path';
import { apiJSON } from '@/lib/token';

const cancellable = new Set(['new', 'queued', 'active', 'held']);

/** How long a job just submitted may take to reach the activity list. */
const appearWithin = 3 * 60_000;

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

/** Whether this page was opened right after a submit (?submitted=<ms>), and still within the wait. */
function useJustSubmitted(): boolean {
  const [v, setV] = useState(false);
  useEffect(() => {
    const at = Number(new URLSearchParams(window.location.search).get('submitted'));
    if (!at) return;
    const left = at + appearWithin - Date.now();
    if (left <= 0) return;
    setV(true);
    const t = setTimeout(() => setV(false), left);
    return () => clearTimeout(t);
  }, []);
  return v;
}

export default function DetailPage() {
  const where = usePathParams('activity');
  const path = where && where[0] ? `/web/api/activity/${encodeURIComponent(where[0])}/${encodeURIComponent(where[1])}` : null;
  const [version, setVersion] = useState(0);
  const d = useJSON<Detail>(path, version);
  const { session } = useSession();
  const kind = where?.[0] ?? '';
  const id = where?.[1] ?? '';
  const justSubmitted = useJustSubmitted();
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
  const waiting = justSubmitted && d.state === 'error' && d.error.status === 404;
  // A job just submitted reaches the activity list a moment later: read
  // again every 1.5 s until it is there, besides what the stream says.
  useEffect(() => {
    if (!waiting) return;
    const t = setTimeout(() => setVersion((v) => v + 1), 1_500);
    return () => clearTimeout(t);
  }, [waiting, d]);

  if (where && !where[0]) return <p className="error">No such page.</p>;
  const noun = kind === 'task' ? 'Task' : 'Job';
  const crumbs = (
    <>
      <Link href="/activity">Activity</Link> / {kind || '…'}
    </>
  );
  const liveMark = (
    <span className="live" id="live" data-live={live ? 'on' : 'off'}>
      {live ? 'Updates live' : 'Not live'}
    </span>
  );
  if (!where || d.state === 'loading' || waiting) {
    if (!waiting) return <p className="muted">Loading…</p>;
    return (
      <section>
        <PageHead crumbs={crumbs} title={`${noun} ${id}`}>
          <span className="state state-submitting">submitted</span>
          {liveMark}
        </PageHead>
        <Panel id="detail-pending">
          <div className="statusline">
            <Spinner label="waiting" />
            <span>
              Submitted. Waiting for {kind} <span className="mono">{id}</span> to appear in your activity; this page fills in
              when it does.
            </span>
          </div>
        </Panel>
      </section>
    );
  }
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
        <PageHead crumbs={crumbs} title={`${noun} ${id}`}>
          {liveMark}
        </PageHead>
        <p className="notice bad" id="detail-error">
          {d.error.message}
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
  const ran = r.started && (r.finished || Date.now() / 1000) - r.started;
  return (
    <section>
      <PageHead
        crumbs={crumbs}
        title={
          <span id="detail-title">
            {noun} {shortID(r)} <StateBadge state={r.state} />
          </span>
        }
      >
        {r.test && <span className="state test-mark">test</span>}
        {liveMark}
        {r.kind === 'job' && cancellable.has(r.state) && api?.data != null && (
          <button id="cancel" type="button" className="danger" onClick={() => void cancel()}>
            Cancel job
          </button>
        )}
      </PageHead>
      {problem && (
        <p className="notice bad" id="detail-problem">
          {problem}
        </p>
      )}
      {r.hold_reason && (
        <p className="notice" id="hold-reason">
          Held: {r.hold_reason}
        </p>
      )}
      <div className="grid cols-2">
        <Panel title="Summary">
          <dl className="facts" id="detail">
            <div>
              <dt>ID</dt>
              <dd className="mono">{r.id}</dd>
            </div>
            {r.name && (
              <div>
                <dt>Name</dt>
                <dd>{r.name}</dd>
              </div>
            )}
            {r.operation && (
              <div>
                <dt>Operation</dt>
                <dd>
                  <code>{r.operation}</code>
                </dd>
              </div>
            )}
            {r.path && (
              <div>
                <dt>Path</dt>
                <dd className="mono">{r.path}</dd>
              </div>
            )}
            {r.resource && (
              <div>
                <dt>Resource</dt>
                <dd>{r.resource}</dd>
              </div>
            )}
            <div>
              <dt>State</dt>
              <dd>
                {r.state}
                {r.message ? ` — ${r.message}` : ''}
              </dd>
            </div>
            {r.exit_code !== undefined && (
              <div>
                <dt>Exit code</dt>
                <dd className="num">{r.exit_code}</dd>
              </div>
            )}
            <div>
              <dt>Submitted</dt>
              <dd>{fmtTime(r.submitted) || '—'}</dd>
            </div>
            <div>
              <dt>Started</dt>
              <dd>{fmtTime(r.started) || '—'}</dd>
            </div>
            <div>
              <dt>Finished</dt>
              <dd>{fmtTime(r.finished) || '—'}</dd>
            </div>
            {ran ? (
              <div>
                <dt>Ran for</dt>
                <dd>{fmtDuration(ran)}</dd>
              </div>
            ) : null}
            <div>
              <dt>Where</dt>
              <dd>{r.in_queue ? 'in the queue' : 'history'}</dd>
            </div>
            {r.notes && (
              <div>
                <dt>Notes</dt>
                <dd>
                  <ul>
                    {r.notes.map((n, i) => (
                      <li key={i}>{n}</li>
                    ))}
                  </ul>
                </dd>
              </div>
            )}
          </dl>
        </Panel>
        {r.job_spec !== undefined && (
          <Panel title="Job specification">
            <JobSpecView spec={r.job_spec} id="job-spec-view" />
          </Panel>
        )}
        {r.kind === 'task' && (
          <Panel title="Result">
            {r.output === undefined ? (
              <p className="empty">{r.result || 'No result yet.'}</p>
            ) : (
              <pre id="task-output">{typeof r.output === 'string' ? r.output : JSON.stringify(r.output, null, 2)}</pre>
            )}
          </Panel>
        )}
      </div>
      {r.job_spec !== undefined && (
        <Disclosure summary="Job specification as JSON" id="job-spec-json">
          <pre id="job-spec">{JSON.stringify(r.job_spec, null, 2)}</pre>
        </Disclosure>
      )}
      {r.request !== undefined && (
        <Disclosure summary="Request as JSON" id="task-request-json">
          <pre id="task-request">{JSON.stringify(r.request, null, 2)}</pre>
        </Disclosure>
      )}
      <Disclosure summary="From the IRI API" aside={<code>GET {api?.path ?? '…'}</code>} id="api-answer">
        {api == null ? <p>Loading…</p> : api.problem ? <p className="error">{api.problem}</p> : <pre>{JSON.stringify(api.data, null, 2)}</pre>}
      </Disclosure>
    </section>
  );
}

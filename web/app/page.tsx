'use client';

import Link from 'next/link';
import { useEffect, useState } from 'react';

import { StateBadge, shortID } from '@/components/ActivityTable';
import { PageHead, Panel } from '@/components/ui';
import { fmtShort, fmtTime, loginHref, useJSON, useSession, type Info, type Row } from '@/lib/api';
import { fmtUnits, unitName, useAccounts, type Allocation } from '@/lib/account';
import { servicePath, type ServiceState } from '@/lib/adminOps';
import { useLiveActivity } from '@/lib/events';

const loginErrors: Record<string, string> = {
  expired: 'The login took too long or was started in another browser. Please log in again.',
  denied: 'The identity provider did not sign you in.',
  unmapped: 'Your identity is not mapped to an account at this facility. Ask the facility to add it.',
  failed: 'The login could not be completed. Please try again.',
  unavailable: 'The identity provider cannot be reached right now.',
};

interface ResourceStatus {
  id: string;
  name: string;
  group?: string;
  current_status: string;
  description?: string;
}

interface Incident {
  id: string;
  name?: string;
  description?: string;
  status: string;
  start: string;
  end?: string | null;
  resolution?: string;
}

/** The resources' status and the incidents not yet over, from the API (public). */
function useStatus() {
  const [v, setV] = useState<{ resources: ResourceStatus[]; incidents: Incident[]; service: ServiceState | null; problem?: string } | null>(null);
  useEffect(() => {
    let live = true;
    const get = async <T,>(p: string): Promise<T> => {
      const r = await fetch(p, { headers: { Accept: 'application/json' }, credentials: 'omit' });
      if (!r.ok) throw new Error(`${p}: ${r.status}`);
      return (await r.json()) as T;
    };
    Promise.all([
      get<ResourceStatus[]>('/api/v2/status/resources'),
      get<Incident[]>('/api/v2/status/incidents').catch(() => [] as Incident[]),
      get<ServiceState>(servicePath).catch(() => null),
    ]).then(
      ([resources, incidents, service]) => {
        const now = Date.now();
        const open = incidents.filter((i) => (!i.end || Date.parse(i.end) > now) && i.resolution !== 'completed');
        if (live) setV({ resources, incidents: open, service });
      },
      (e: unknown) => live && setV({ resources: [], incidents: [], service: null, problem: String(e instanceof Error ? e.message : e) }),
    );
    return () => {
      live = false;
    };
  }, []);
  return v;
}

function FacilityStatus() {
  const st = useStatus();
  const down = st?.resources.filter((r) => r.current_status !== 'up').length ?? 0;
  return (
    <Panel title="Facility status" id="home-status" aside={st && !st.problem ? (down ? `${down} not up` : 'All resources up') : undefined}>
      {st === null ? (
        <p className="muted">Loading…</p>
      ) : st.problem ? (
        <p className="error">The status cannot be read: {st.problem}</p>
      ) : (
        <>
          <ul className="status-list">
            {st.service && (
              <li id="home-mode" data-mode={st.service.mode}>
                <span className="name">Service</span>
                <span className="muted small-text">
                  {st.service.mode === 'normal' ? 'accepting work' : st.service.message || 'submitting and changing are refused for now'}
                  {st.service.mode !== 'normal' && st.service.until ? ` (until ${fmtTime(Date.parse(st.service.until) / 1000)})` : ''}
                </span>
                <StateBadge state={st.service.mode} />
              </li>
            )}
            {st.resources.map((r) => (
              <li key={r.id} data-resource={r.name}>
                <span className="name">{r.name}</span>
                <span className="muted small-text">{r.group}</span>
                <StateBadge state={r.current_status} />
              </li>
            ))}
          </ul>
          {st.incidents.length > 0 && (
            <div className="notice" id="home-incidents">
              {st.incidents.map((i) => (
                <div key={i.id}>
                  <strong>{i.name ?? 'Incident'}</strong> <StateBadge state={i.status} />{' '}
                  <span className="small-text">
                    since {fmtTime(Date.parse(i.start) / 1000)}
                    {i.end ? `, until ${fmtTime(Date.parse(i.end) / 1000)}` : ''}
                  </span>
                  {i.description && <div className="small-text">{i.description}</div>}
                </div>
              ))}
            </div>
          )}
        </>
      )}
    </Panel>
  );
}

function meterTone(a: Allocation): string {
  if (!a.allocation) return '';
  const left = (a.remaining ?? 0) / a.allocation;
  return left <= 0.05 ? ' critical' : left <= 0.2 ? ' warn' : '';
}

function Allocations({ enabled }: { enabled: boolean }) {
  const acc = useAccounts(enabled);
  return (
    <Panel title="Your allocations" id="home-allocations" aside={acc?.allocations[0]?.unit ? unitName(acc.allocations[0].unit) : undefined}>
      {acc === null ? (
        <p className="muted">Loading…</p>
      ) : acc.allocations.length === 0 ? (
        <p className="empty">
          {acc.problem
            ? `Allocations cannot be read: ${acc.problem}`
            : acc.projects.length
              ? `Your projects (${acc.projects.join(', ')}) have no allocations here.`
              : 'You have no projects at this facility.'}
        </p>
      ) : (
        <table className="alloc">
          <thead>
            <tr>
              <th>Project</th>
              <th className="num-col">Used</th>
              <th className="num-col">Left</th>
              <th className="num-col wide-only">Reserved</th>
              <th className="num-col wide-only">Allocation</th>
            </tr>
          </thead>
          <tbody>
            {acc.allocations.map((a) => {
              const used = a.allocation ? Math.min(1, (a.usage ?? 0) / a.allocation) : 0;
              return (
                <tr key={a.project + a.id + a.unit} data-project={a.project}>
                  <td>
                    <div>{a.project}</div>
                    {a.allocation ? (
                      <div className={'meter' + meterTone(a)} title={`${Math.round(used * 100)}% used`}>
                        <span style={{ width: `${used * 100}%` }} />
                      </div>
                    ) : null}
                    {a.mine !== undefined && a.mine !== a.usage && <div className="muted small-text">you: {fmtUnits(a.mine)}</div>}
                  </td>
                  <td className="num-col num">{fmtUnits(a.usage)}</td>
                  <td className="num-col num">{fmtUnits(a.remaining)}</td>
                  <td className="num-col num wide-only">{fmtUnits(a.reserved)}</td>
                  <td className="num-col num wide-only">{fmtUnits(a.allocation)}</td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
    </Panel>
  );
}

function YourJobs({ enabled }: { enabled: boolean }) {
  const { list, rows, live } = useLiveActivity('/web/api/activity', enabled);
  const jobs = rows.filter((r) => r.kind === 'job');
  const count = (f: (r: Row) => boolean) => jobs.filter(f).length;
  const day = Date.now() / 1000 - 86400;
  const tiles = [
    { id: 'running', label: 'Running', n: count((r) => r.in_queue && r.state === 'active') },
    { id: 'waiting', label: 'Waiting', n: count((r) => r.in_queue && (r.state === 'queued' || r.state === 'new')) },
    { id: 'held', label: 'Held', n: count((r) => r.in_queue && r.state === 'held') },
    { id: 'done', label: 'Done today', n: count((r) => !r.in_queue && r.state === 'completed' && (r.finished ?? 0) >= day) },
    { id: 'failed', label: 'Failed today', n: count((r) => !r.in_queue && r.state === 'failed' && (r.finished ?? 0) >= day) },
  ];
  const recent = jobs
    .filter((r) => !r.in_queue)
    .sort((a, b) => (b.finished ?? 0) - (a.finished ?? 0))
    .slice(0, 6);
  return (
    <Panel
      title="Your jobs"
      id="home-jobs"
      aside={
        <span className="live" data-live={live ? 'on' : 'off'}>
          {live ? 'Updates live' : list.state === 'error' ? 'Unavailable' : 'Not live'}
        </span>
      }
    >
      {list.state === 'error' ? (
        <p className="empty">Your activity cannot be read: {list.error.message}</p>
      ) : (
        <>
          <div className="stats">
            {tiles.map((t) => (
              <Link key={t.id} href="/activity" className="stat" data-stat={t.id}>
                <div className="label">{t.label}</div>
                <div className="value">{list.state === 'ok' ? t.n : '…'}</div>
              </Link>
            ))}
          </div>
          <div className="section-head">
            <h2>Recently finished</h2>
            <Link href="/activity" className="small-text">
              All activity →
            </Link>
          </div>
          {list.state === 'ok' && recent.length === 0 ? (
            <p className="empty">No jobs finished in the last {list.data.window_days} days.</p>
          ) : (
            <ul className="recent" id="home-recent">
              {recent.map((r) => (
                <li key={r.id}>
                  <Link href={`/activity/job/${encodeURIComponent(r.id)}`} className="mono">
                    {shortID(r)}
                  </Link>
                  <span className="what">{r.name || <span className="muted">(no name)</span>}</span>
                  <StateBadge state={r.state} />
                  <span className="muted small-text nowrap" title={fmtTime(r.finished)}>
                    {r.leaving ? 'just now' : fmtShort(r.finished)}
                  </span>
                </li>
              ))}
            </ul>
          )}
        </>
      )}
    </Panel>
  );
}

export default function Home() {
  const info = useJSON<Info>('/web/api/info');
  const { loading, session } = useSession();
  const [loginError, setLoginError] = useState('');
  useEffect(() => {
    const code = new URLSearchParams(window.location.search).get('login_error');
    if (code) setLoginError(loginErrors[code] ?? loginErrors.failed);
  }, []);
  const facility = info.state === 'ok' ? info.data.facility : '';
  const about = (
    <p className="muted small-text" id="home-about">
      This is the web interface of the IRI Facility API for an HTCondor access point. Programs reach the API at <code>/api/v2</code> with a
      bearer token; see the <Link href="/docs">documentation</Link> and the <Link href="/api-reference">API reference</Link>.
    </p>
  );
  return (
    <section>
      <PageHead
        title={facility || 'IRI Facility API'}
        lede={
          session ? (
            <>
              Signed in as <strong>{session.user}</strong>.
            </>
          ) : undefined
        }
      />
      {loginError && (
        <p className="notice bad" id="login-error">
          {loginError}
        </p>
      )}
      {loading ? null : session ? (
        <>
          <div className="actions home-links">
            <Link href="/submit" className="button">
              Submit a job
            </Link>
            <Link href="/files" className="button secondary">
              Browse files
            </Link>
            <Link href="/activity" className="button secondary">
              Your activity
            </Link>
          </div>
          <div className="grid cols-2 home-top">
            <YourJobs enabled />
            <div>
              <FacilityStatus />
              <Allocations enabled />
            </div>
          </div>
          {/* The server's own usage numbers: what is running for you now and what ran recently. */}
          <section id="home-metrics" />
          {about}
        </>
      ) : (
        <>
          <div className="panel plain intro">
            <p>Log in to submit jobs, follow them live, and manage your files at {facility || 'this facility'}.</p>
            <a className="button" id="login-main" href={loginHref('/activity')}>
              Log in{info.state === 'ok' && info.data.provider ? ` with ${info.data.provider}` : ''}
            </a>
          </div>
          <FacilityStatus />
          {about}
        </>
      )}
    </section>
  );
}

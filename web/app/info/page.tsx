'use client';

import { useEffect, useState, type ReactNode } from 'react';

import { PageHead, Panel } from '@/components/ui';
import { fmtDuration, fmtTime, loginHref, useJSON, useSession, type ServerInfo } from '@/lib/api';
import { fmtBytes } from '@/lib/facility';

// The server info page: the server's version and build, the facility and
// schedd it serves, and how up to date the job lists of the other pages
// are. Administrators also see htcondordb's own report.

const backends: Record<string, string> = { AP: 'HTCondor Access Point', CE: 'HTCondor-CE' };
const topologies: Record<string, string> = { COLOCATED: "On the schedd's host", REMOTE: 'On a host of its own' };

const jobListBadge: Record<ServerInfo['job_list']['state'], [string, string]> = {
  current: ['up', 'Up to date'],
  behind: ['degraded', 'Behind'],
  unknown: ['unknown', 'Unknown'],
  unavailable: ['down', 'Unavailable'],
  none: ['unknown', 'None'],
};

export default function Info() {
  const { loading, session } = useSession();
  // Read again every minute: the uptime and the job lists' lag change.
  const [tick, setTick] = useState(0);
  useEffect(() => {
    const t = setInterval(() => setTick((n) => n + 1), 60_000);
    return () => clearInterval(t);
  }, []);
  const info = useJSON<ServerInfo>(session ? '/web/api/server' : null, tick);

  if (loading) return <p className="muted">Loading…</p>;
  if (!session)
    return (
      <p>
        <a className="button" href={loginHref('/info')}>
          Log in
        </a>{' '}
        to see this server&apos;s version and status.
      </p>
    );
  if (info.state === 'loading') return <p className="muted">Loading…</p>;
  if (info.state === 'error')
    return (
      <section>
        <PageHead title="Server info" />
        <p className="notice bad" id="info-error">
          {info.error.message}
        </p>
      </section>
    );
  const d = info.data;
  const jl = d.job_list;
  const [badgeClass, badgeText] = jobListBadge[jl.state] ?? jobListBadge.unknown;
  const behind = jl.seconds_behind !== undefined ? fmtDuration(jl.seconds_behind) : '';
  return (
    <section>
      <PageHead title="Server info" lede="This IRI server's version, the facility and schedd it serves, and how up to date the lists of jobs on these pages are." />
      {jl.state === 'behind' && (
        <p className="notice" id="job-list-behind">
          The lists of jobs on these pages are {behind ? `${behind} ` : ''}behind the queue. A job submitted or changed in that time may not show in My
          activity yet, though it is in the queue; it shows once the lists catch up.
        </p>
      )}
      <div className="grid cols-2">
        <Panel title="Server" id="server">
          <dl className="facts">
            <Fact label="Version">
              <code id="server-version">{d.version || '—'}</code>
            </Fact>
            {d.commit && (
              <Fact label="Commit">
                <code title={d.commit}>{d.commit.slice(0, 12)}</code>
                {d.modified && ' (with uncommitted changes)'}
                {d.commit_time ? <span className="muted">, {fmtTime(d.commit_time)}</span> : null}
              </Fact>
            )}
            <Fact label="Go">{d.go_version}</Fact>
            {d.started_at ? <Fact label="Started">{fmtTime(d.started_at)}</Fact> : null}
            {d.uptime_seconds !== undefined && d.started_at ? <Fact label="Up for">{fmtDuration(d.uptime_seconds)}</Fact> : null}
          </dl>
        </Panel>
        <Panel title="Facility" id="facility">
          <dl className="facts">
            <Fact label="Facility">{d.facility || '—'}</Fact>
            {d.backend && <Fact label="Kind">{backends[d.backend] ?? d.backend}</Fact>}
            {d.topology && <Fact label="Runs">{topologies[d.topology] ?? d.topology}</Fact>}
            <Fact label="Schedd">
              {d.schedd?.name ? <code id="schedd-name">{d.schedd.name}</code> : d.errors.schedd ? 'Cannot be reached right now' : '—'}
            </Fact>
            {d.schedd?.htcondor_version && <Fact label="HTCondor">{d.schedd.htcondor_version}</Fact>}
          </dl>
        </Panel>
      </div>
      <Panel
        title="Job lists"
        id="job-list"
        aside={
          <span className={`state state-${badgeClass}`} id="job-list-state" data-state={jl.state}>
            {badgeText}
          </span>
        }
      >
        <p style={{ margin: 0 }}>
          {jl.state === 'current' && `When last checked, the lists of jobs on these pages were ${behind || 'not'} behind the queue.`}
          {jl.state === 'behind' &&
            `When last checked, the lists of jobs on these pages were ${behind ? behind + ' ' : ''}behind the queue; up to ${fmtDuration(jl.behind_after_seconds)} counts as up to date.`}
          {jl.state === 'unknown' && 'This server cannot tell how up to date its lists of jobs are.'}
          {jl.state === 'unavailable' && 'The lists of jobs cannot be read right now: My activity and the dashboards are unavailable.'}
          {jl.state === 'none' && 'This server keeps no lists of jobs: My activity and the dashboards are unavailable.'}
        </p>
      </Panel>
      {d.mirror && <MirrorPanel m={d.mirror} schedd={d.schedd?.name} />}
    </section>
  );
}

function MirrorPanel({ m, schedd }: { m: NonNullable<ServerInfo['mirror']>; schedd?: string }) {
  return (
    <Panel title="htcondordb (administrators)" id="mirror">
      {m.error && (
        <p className="notice bad" id="mirror-error">
          {m.error}
        </p>
      )}
      {m.other_schedd && (
        <p className="notice bad" id="mirror-other-schedd">
          htcondordb copies the schedd <code>{m.schedd}</code>, not this server&apos;s <code>{schedd}</code>: the pages list another schedd&apos;s jobs.
          Point <code>IRI_HTCONDORDB_ADDRESS</code> at the htcondordb on the schedd&apos;s host.
        </p>
      )}
      {!m.error && (
        <dl className="facts">
          {m.name && <Fact label="htcondordb">{m.name}</Fact>}
          {m.address && (
            <Fact label="Address">
              <code>{m.address}</code>
            </Fact>
          )}
          <Fact label="Copies">
            {m.schedd ? <code>{m.schedd}</code> : 'Not reported'}
            {m.schedd_address && (
              <>
                {' '}
                at <code>{m.schedd_address}</code>
              </>
            )}
          </Fact>
          <Fact label="Job queue log">
            {m.bytes_behind === undefined ? 'Lag in bytes not reported' : m.bytes_behind === 0 ? 'Read to the end' : `${fmtBytes(m.bytes_behind)} unread`}
          </Fact>
          <Fact label="History">
            {m.history ? (
              <>
                {fmtDuration(m.history.seconds_behind)} behind
                {m.history.bytes_behind !== undefined && m.history.bytes_behind > 0 && `, ${fmtBytes(m.history.bytes_behind)} unread`}
                {m.history.gap && <span className="error"> — reports history it may have missed</span>}
              </>
            ) : (
              'Not reported'
            )}
          </Fact>
        </dl>
      )}
      {!m.error && (
        <p className="muted small-text" style={{ marginBottom: 0 }}>
          As htcondordb last advertised itself to the collector. <code>htcondor-iri self-test</code> checks the same.
        </p>
      )}
    </Panel>
  );
}

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div>
      <dt>{label}</dt>
      <dd>{children}</dd>
    </div>
  );
}

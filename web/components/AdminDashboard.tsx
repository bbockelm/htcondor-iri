'use client';

import { useState } from 'react';

import { useJSON } from '@/lib/api';

import type { Recent } from './Dashboard';
import {
  BarChart,
  chartColors,
  Charts,
  fmtCount,
  fmtHours,
  fmtPercent,
  Head,
  styles,
  Tile,
  Tiles,
  WindowToggle,
  type Window,
} from './DashboardParts';

// The site's numbers for administrators (/web/api/admin/dashboard): what
// the server and the site are doing now, and what they did recently.
// Self-contained; it renders nothing for a non-administrator.

interface Probe {
  up: boolean;
  seconds: number;
  at: number;
}

interface AdminRecent extends Recent {
  requests: number;
  server_errors: number;
  client_errors: number;
  auth_refused: number;
  rate_limited: number;
  jobs_submitted: number;
  tasks_submitted: number;
  logins: number;
  tokens_minted: number;
  active_users: number;
}

interface AdminHour {
  t: number;
  requests: number;
  server_errors: number;
  rate_limited: number;
  jobs_submitted: number;
  jobs_completed: number;
  jobs_failed: number;
}

export interface AdminDashboardData {
  as_of: number;
  now: {
    jobs_queued: number;
    jobs_running: number;
    jobs_held: number;
    tasks_in_flight: number;
    rate_minutes: number;
    requests_per_minute: number;
    error_percent: number;
    requests_in_flight: number;
    web_sessions: number;
    event_streams: number;
    users_with_work: number;
  };
  backends: Record<string, Probe>;
  recent: AdminRecent[];
  hourly: AdminHour[];
  instances: { instance: string; updated: number; running: boolean }[];
  truncated: boolean;
  errors: Record<string, string>;
}

// The parts the route names in errors.
const errorNames: Record<string, string> = { history: 'jobs from htcondordb', counts: 'request counts' };

function ms(seconds: number): string {
  return seconds < 1 ? `${Math.max(1, Math.round(seconds * 1000))} ms` : `${seconds.toFixed(1)} s`;
}

/** The admin page's dashboard section; version reloads it. */
export function AdminDashboard({ version = 0 }: { version?: number }) {
  const d = useJSON<AdminDashboardData>('/web/api/admin/dashboard', version);
  const [win, setWin] = useState<Window>('24h');
  if (d.state === 'loading') return null;
  if (d.state === 'error') {
    if (d.error.status === 401 || d.error.status === 403) return null;
    return (
      <section className={styles.section} id="admin-dashboard">
        <p className={styles.error}>The site's numbers cannot be read right now.</p>
      </section>
    );
  }
  const { now, backends, recent, hourly, truncated, errors } = d.data;
  const r = recent.find((x) => x.window === win) ?? recent[0];
  const hours = win === '24h' ? hourly.slice(-24) : hourly;
  const times = hours.map((h) => h.t);
  const unavailable = Object.keys(errors);
  return (
    <section className={styles.section} id="admin-dashboard" aria-label="Site dashboard">
      <Head title="Now" note={`Request rates: this server, last ${now.rate_minutes} minutes`} />
      <Tiles>
        <Tile id="requests_per_minute" label="Requests per minute" value={fmtHours(now.requests_per_minute)} />
        <Tile id="error_percent" label="Server errors" value={fmtPercent(now.error_percent)} bad={now.error_percent > 0} />
        <Tile id="requests_in_flight" label="Requests in progress" value={fmtCount(now.requests_in_flight)} />
        <Tile id="web_sessions" label="Web logins" value={fmtCount(now.web_sessions)} sub={`${fmtCount(now.event_streams)} live ${now.event_streams === 1 ? 'stream' : 'streams'}`} />
        <Tile id="jobs_running" label="Jobs running" value={fmtCount(now.jobs_running)} />
        <Tile id="jobs_queued" label="Jobs queued" value={fmtCount(now.jobs_queued)} />
        <Tile id="jobs_held" label="Jobs held" value={fmtCount(now.jobs_held)} bad={now.jobs_held > 0} />
        <Tile id="tasks_in_flight" label="File operations in progress" value={fmtCount(now.tasks_in_flight)} />
        <Tile id="users_with_work" label="Users with work queued" value={fmtCount(now.users_with_work)} />
      </Tiles>
      <div className={styles.backends} id="backend-probes">
        {Object.entries(backends).map(([name, p]) => (
          <span key={name} data-backend={name}>
            {name}: <span className={`state state-${p.up ? 'up' : 'down'}`}>{p.up ? 'up' : 'down'}</span>{' '}
            <span className="muted">{p.up ? ms(p.seconds) : ''}</span>
          </span>
        ))}
      </div>
      <Head
        title="Recently"
        note={
          unavailable.length > 0
            ? `Unavailable right now: ${unavailable.map((k) => errorNames[k] ?? k).join(', ')}.`
            : truncated
              ? 'More jobs matched than one read takes: the job counts are of the newest.'
              : undefined
        }
      >
        <WindowToggle value={win} onChange={setWin} />
      </Head>
      <Tiles>
        <Tile id="requests" label="Requests" value={fmtCount(r.requests)} sub={`${fmtCount(r.client_errors)} client errors`} />
        <Tile id="server_errors" label="Server errors" value={fmtCount(r.server_errors)} bad={r.server_errors > 0} />
        <Tile id="auth_refused" label="Tokens refused" value={fmtCount(r.auth_refused)} />
        <Tile id="rate_limited" label="Rate-limited requests" value={fmtCount(r.rate_limited)} />
        <Tile id="jobs_submitted" label="Jobs submitted" value={fmtCount(r.jobs_submitted)} sub={`${fmtCount(r.tasks_submitted)} file operations`} />
        <Tile id="jobs_completed" label="Jobs completed" value={fmtCount(r.jobs_completed)} />
        <Tile
          id="jobs_failed"
          label="Jobs failed"
          value={fmtCount(r.jobs_failed)}
          sub={r.jobs_canceled > 0 ? `${fmtCount(r.jobs_canceled)} canceled` : undefined}
          bad={r.jobs_failed > 0}
        />
        <Tile id="core_hours" label="Core-hours used" value={fmtHours(r.core_hours)} />
        <Tile id="active_users" label="Active users" value={fmtCount(r.active_users)} sub={`${fmtCount(r.logins)} web logins`} />
      </Tiles>
      <Charts>
        <BarChart
          id="chart-requests"
          title="Requests per hour"
          times={times}
          span={3600}
          series={[
            { name: 'Answered', color: chartColors.main, values: hours.map((h) => Math.max(0, h.requests - h.server_errors)) },
            { name: 'Server errors', color: chartColors.bad, values: hours.map((h) => h.server_errors) },
          ]}
        />
        <BarChart
          id="chart-jobs"
          title="Jobs finished per hour"
          times={times}
          span={3600}
          series={[
            { name: 'Completed', color: chartColors.main, values: hours.map((h) => h.jobs_completed) },
            { name: 'Failed', color: chartColors.bad, values: hours.map((h) => h.jobs_failed) },
          ]}
        />
      </Charts>
    </section>
  );
}

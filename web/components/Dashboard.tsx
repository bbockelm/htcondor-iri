'use client';

import { useState } from 'react';

import { useJSON } from '@/lib/api';

import {
  BarChart,
  chartColors,
  Charts,
  fmtBytes,
  fmtCount,
  fmtHours,
  Head,
  styles,
  Tile,
  Tiles,
  WindowToggle,
  type Window,
} from './DashboardParts';

// The logged-in user's own numbers (/web/api/dashboard): what is running
// for them now, and what finished for them recently. Self-contained: it
// renders nothing until the route answers, and a short note if it fails.

export interface Recent {
  window: Window;
  seconds: number;
  jobs_completed: number;
  jobs_failed: number;
  jobs_canceled: number;
  tasks_completed: number;
  tasks_failed: number;
  core_hours: number;
  node_hours: number;
  input_bytes: number;
  output_bytes: number;
}

export interface Slot {
  t: number;
  completed: number;
  failed: number;
  core_hours: number;
}

export interface Transfers {
  window: Window;
  uploads: number;
  bytes_uploaded: number;
  downloads: number;
  bytes_downloaded: number;
}

export interface UserDashboard {
  user: string;
  as_of: number;
  now: { jobs_queued: number; jobs_running: number; jobs_held: number; tasks_in_flight: number };
  recent: Recent[];
  hourly: Slot[];
  daily: Slot[];
  truncated: boolean;
  /** Files moved through the API's upload and download operations. */
  transfers?: Transfers[];
}

/** The home page's dashboard section; version reloads it. */
export function Dashboard({ version = 0 }: { version?: number }) {
  const d = useJSON<UserDashboard>('/web/api/dashboard', version);
  const [win, setWin] = useState<Window>('24h');
  if (d.state === 'loading') return null;
  if (d.state === 'error') {
    if (d.error.status === 401) return null;
    return (
      <section className={styles.section} id="dashboard">
        <p className={styles.error}>Your numbers cannot be read right now.</p>
      </section>
    );
  }
  const { now, recent, hourly, daily, truncated, transfers } = d.data;
  const r = recent.find((x) => x.window === win) ?? recent[0];
  const tr = transfers?.find((x) => x.window === win);
  const files = (n: number) => `${fmtCount(n)} ${n === 1 ? 'file' : 'files'}`;
  const slots = win === '24h' ? hourly : daily;
  return (
    <section className={styles.section} id="dashboard" aria-label="Your dashboard">
      <Head title="Now" />
      <Tiles>
        <Tile id="jobs_running" label="Jobs running" value={fmtCount(now.jobs_running)} />
        <Tile id="jobs_queued" label="Jobs queued" value={fmtCount(now.jobs_queued)} />
        <Tile id="jobs_held" label="Jobs held" value={fmtCount(now.jobs_held)} bad={now.jobs_held > 0} />
        <Tile id="tasks_in_flight" label="File operations in progress" value={fmtCount(now.tasks_in_flight)} />
      </Tiles>
      <Head title="Recently" note={truncated ? 'More jobs matched than one read takes: these are the newest.' : undefined}>
        <WindowToggle value={win} onChange={setWin} />
      </Head>
      <Tiles>
        <Tile id="jobs_completed" label="Jobs completed" value={fmtCount(r.jobs_completed)} />
        <Tile
          id="jobs_failed"
          label="Jobs failed"
          value={fmtCount(r.jobs_failed)}
          sub={r.jobs_canceled > 0 ? `${fmtCount(r.jobs_canceled)} canceled` : undefined}
          bad={r.jobs_failed > 0}
        />
        <Tile id="core_hours" label="Core-hours used" value={fmtHours(r.core_hours)} sub={`${fmtHours(r.node_hours)} node-hours`} />
        <Tile id="input_bytes" label="Data sent to jobs" value={fmtBytes(r.input_bytes)} />
        <Tile id="output_bytes" label="Data returned by jobs" value={fmtBytes(r.output_bytes)} />
        {tr && (
          <>
            <Tile id="bytes_uploaded" label="Uploaded through the API" value={fmtBytes(tr.bytes_uploaded)} sub={files(tr.uploads)} />
            <Tile
              id="bytes_downloaded"
              label="Downloaded through the API"
              value={fmtBytes(tr.bytes_downloaded)}
              sub={files(tr.downloads)}
            />
          </>
        )}
        <Tile
          id="tasks_completed"
          label="File operations done"
          value={fmtCount(r.tasks_completed)}
          sub={r.tasks_failed > 0 ? `${fmtCount(r.tasks_failed)} failed` : undefined}
        />
      </Tiles>
      <Charts>
        <BarChart
          id="chart-jobs"
          title={win === '24h' ? 'Jobs finished per hour' : 'Jobs finished per day'}
          times={slots.map((x) => x.t)}
          span={win === '24h' ? 3600 : 86400}
          series={[
            { name: 'Completed', color: chartColors.main, values: slots.map((x) => x.completed) },
            { name: 'Failed', color: chartColors.bad, values: slots.map((x) => x.failed) },
          ]}
        />
        <BarChart
          id="chart-core-hours"
          title={win === '24h' ? 'Core-hours per hour' : 'Core-hours per day'}
          times={slots.map((x) => x.t)}
          span={win === '24h' ? 3600 : 86400}
          series={[{ name: 'Core-hours', color: chartColors.main, values: slots.map((x) => x.core_hours) }]}
          format={fmtHours}
        />
      </Charts>
    </section>
  );
}

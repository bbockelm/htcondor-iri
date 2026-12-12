'use client';

import { useState } from 'react';

import { ActivityTable } from '@/components/ActivityTable';
import { PageHead } from '@/components/ui';
import { loginHref, useSession, type Row } from '@/lib/api';
import { useLiveActivity } from '@/lib/events';

export default function Activity() {
  const { session, loading } = useSession();
  const { list, rows, live } = useLiveActivity('/web/api/activity', !!session);
  const [filter, setFilter] = useState('');
  if (list.state === 'loading' || loading) return <p className="muted">Loading…</p>;
  if (list.state === 'error') {
    if (list.error.status === 401)
      return (
        <p>
          <a className="button" href={loginHref('/activity')}>
            Log in
          </a>{' '}
          to see your activity.
        </p>
      );
    return (
      <section>
        <PageHead title={`Activity of ${session?.user ?? ''}`} />
        <p className="notice bad" id="activity-error">
          {list.error.message}
        </p>
      </section>
    );
  }
  const { user, window_days, truncated } = list.data;
  const pick = (kind: string, inQueue: boolean) => rows.filter((r: Row) => r.kind === kind && r.in_queue === inQueue);
  const section = (id: string, title: string, items: Row[], empty: string, queue = false) => (
    <>
      <div className="section-head">
        <h2>{title}</h2>
        <span className="count">{items.length}</span>
      </div>
      <ActivityTable id={id} rows={items} details filter={filter} empty={empty} queue={queue} />
    </>
  );
  return (
    <section>
      <PageHead
        title={`Activity of ${user}`}
        lede={`Jobs and filesystem tasks you submitted through the IRI API: those in the queue now, and those that finished in the last ${window_days} days. Select an ID for details.`}
      >
        <span className="live" id="live" data-live={live ? 'on' : 'off'}>
          {live ? 'Updates live' : 'Not live'}
        </span>
      </PageHead>
      <div className="toolbar">
        <input
          id="activity-filter"
          className="search"
          type="search"
          placeholder="Filter by ID, name, state, path…"
          aria-label="Filter the tables"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
        <span className="muted small-text">Select a column heading to sort.</span>
      </div>
      {truncated && (
        <p className="notice" id="truncated">
          There are more than this page can show; these are the newest.
        </p>
      )}
      {section('jobs-current', 'Jobs in the queue', pick('job', true), 'No jobs in the queue.', true)}
      {section('jobs-history', 'Job history', pick('job', false), `No jobs finished in the last ${window_days} days.`)}
      {section('tasks-current', 'Filesystem tasks in the queue', pick('task', true), 'No tasks in the queue.', true)}
      {section('tasks-history', 'Filesystem task history', pick('task', false), `No tasks finished in the last ${window_days} days.`)}
    </section>
  );
}

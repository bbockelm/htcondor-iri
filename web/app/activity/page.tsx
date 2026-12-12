'use client';

import { useEffect, useState } from 'react';

import { ActivityTable } from '@/components/ActivityTable';
import { loginHref, useJSON, useSession, type ActivityResponse, type Row } from '@/lib/api';
import { applyEvents, recordEvent, useEvents } from '@/lib/events';

export default function Activity() {
  const [version, setVersion] = useState(0);
  const act = useJSON<ActivityResponse>('/web/api/activity', version);
  const { session } = useSession();
  // Live changes since the list was read; cleared when it is read again.
  const [overlay, setOverlay] = useState(() => new Map<string, Row | null>());
  useEffect(() => setOverlay(new Map()), [act]);
  const live = useEvents(
    (e) => {
      if (e.type === 'reset') setVersion((v) => v + 1);
      else
        setOverlay((prev) => {
          const next = new Map(prev);
          recordEvent(next, e);
          return next;
        });
    },
    !!session,
  );
  if (act.state === 'loading') return <p>Loading…</p>;
  if (act.state === 'error') {
    if (act.error.status === 401)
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
        <h1>Activity of {session?.user}</h1>
        <p className="error" id="activity-error">
          {act.error.message}
        </p>
      </section>
    );
  }
  const { user, window_days, truncated } = act.data;
  const rows = applyEvents(act.data.rows, overlay);
  const pick = (kind: string, inQueue: boolean) => rows.filter((r) => r.kind === kind && r.in_queue === inQueue);
  return (
    <section>
      <h1>Activity of {user}</h1>
      <p className="muted">
        Jobs and filesystem tasks you submitted through the IRI API: those in the queue now, and those that finished in the
        last {window_days} days. Select an id for details.{' '}
        <span className="muted" id="live" data-live={live ? 'on' : 'off'}>
          {live ? 'Updates live.' : ''}
        </span>
      </p>
      {truncated && (
        <p className="notice" id="truncated">
          There are more than this page can show; these are the newest.
        </p>
      )}
      <h2>Jobs in the queue</h2>
      <ActivityTable id="jobs-current" rows={pick('job', true)} details />
      <h2>Job history</h2>
      <ActivityTable id="jobs-history" rows={pick('job', false)} details />
      <h2>Filesystem tasks in the queue</h2>
      <ActivityTable id="tasks-current" rows={pick('task', true)} details />
      <h2>Filesystem task history</h2>
      <ActivityTable id="tasks-history" rows={pick('task', false)} details />
    </section>
  );
}

'use client';

import { ActivityTable } from '@/components/ActivityTable';
import { loginHref, useJSON, useSession, type ActivityResponse } from '@/lib/api';

export default function Activity() {
  const act = useJSON<ActivityResponse>('/web/api/activity');
  const { session } = useSession();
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
  const { rows, user, window_days, truncated } = act.data;
  const pick = (kind: string, inQueue: boolean) => rows.filter((r) => r.kind === kind && r.in_queue === inQueue);
  return (
    <section>
      <h1>Activity of {user}</h1>
      <p className="muted">
        Jobs and filesystem tasks you submitted through the IRI API: those in the queue now, and those that finished in the
        last {window_days} days. Select an id for details.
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

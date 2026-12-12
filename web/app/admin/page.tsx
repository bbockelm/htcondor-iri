'use client';

import Link from 'next/link';
import { useEffect, useRef, useState } from 'react';

import { ActivityTable, StateBadge } from '@/components/ActivityTable';
import { AdminDashboard } from '@/components/AdminDashboard';
import { identitiesPath } from '@/lib/adminOps';
import { loginHref, useJSON, useSession, type ActivityResponse, type Row } from '@/lib/api';
import type { Link as IdentityLink } from '@/lib/identities';
import { apiJSON } from '@/lib/token';
import { useEvents } from '@/lib/events';

interface UserCounts {
  user: string;
  jobs: number;
  tasks: number;
  queued: number;
  active: number;
  completed: number;
  failed: number;
  held: number;
  canceled: number;
}

interface Overview {
  window_days: number;
  activity?: { users: UserCounts[]; recent_failures: Row[]; total: number; truncated?: boolean };
  health?: { name: string; status: string; detail?: string }[];
  resources?: { name: string; kind: string; status: string }[];
  incidents?: {
    id: string;
    name?: string;
    description?: string;
    status: string;
    type: string;
    start: string;
    end?: string;
    resolution: string;
  }[];
  events?: { id: string; name?: string; description?: string; status: string; occurred_at: string }[];
  errors: Record<string, string>;
}

export default function Admin() {
  const [version, setVersion] = useState(0);
  const ov = useJSON<Overview>('/web/api/admin/overview', version);
  const { session } = useSession();
  // Every user's changes: the overview is read again at most every 5 s.
  const pending = useRef<ReturnType<typeof setTimeout> | null>(null);
  useEffect(() => () => clearTimeout(pending.current ?? undefined), []);
  useEvents(
    () => {
      if (pending.current) return;
      pending.current = setTimeout(() => {
        pending.current = null;
        setVersion((v) => v + 1);
      }, 5_000);
    },
    !!session?.admin,
    true,
  );
  const [user, setUser] = useState<string | null>(null);
  // Each account's identity links, counted; null until read or when they
  // cannot be.
  const [links, setLinks] = useState<Record<string, number> | null>(null);
  useEffect(() => {
    if (!session?.admin) return;
    let live = true;
    void apiJSON<{ links: IdentityLink[] }>(identitiesPath).then((a) => {
      if (!live || !a.ok) return;
      const n: Record<string, number> = {};
      for (const l of a.data!.links) n[l.user] = (n[l.user] ?? 0) + 1;
      setLinks(n);
    });
    return () => {
      live = false;
    };
  }, [session?.admin, version]);
  if (ov.state === 'loading') return <p>Loading…</p>;
  if (ov.state === 'error') {
    if (ov.error.status === 401)
      return (
        <p>
          <a className="button" href={loginHref('/admin')}>
            Log in
          </a>{' '}
          to see the admin overview.
        </p>
      );
    if (ov.error.status === 403) return <p className="error" id="forbidden">Your account is not an administrator of this server.</p>;
    return <p className="error">{ov.error.message}</p>;
  }
  const d = ov.data;
  const unavailable = (k: string) => d.errors[k] && <p className="error">Unavailable right now.</p>;
  return (
    <section>
      <h1>Admin overview</h1>
      <p className="muted">IRI jobs and tasks of every user, in the queue or finished in the last {d.window_days} days.</p>
      <p>
        <Link className="button" href="/admin/status" id="manage-status">
          Service mode, incidents and resource status
        </Link>{' '}
        <Link className="button secondary" href="/admin/identities" id="manage-identities">
          Identity links
        </Link>
      </p>
      <AdminDashboard version={version} />
      {d.activity?.truncated && (
        <p className="notice" id="truncated">
          More jobs and tasks matched than one read takes: the counts below are of the newest.
        </p>
      )}

      <h2>Backend health</h2>
      {unavailable('health')}
      <table className="small" id="health">
        <tbody>
          {(d.health ?? []).map((c) => (
            <tr key={c.name}>
              <td>{c.name}</td>
              <td>
                <StateBadge state={c.status} />
              </td>
              <td className="muted">{c.detail}</td>
            </tr>
          ))}
          {(d.resources ?? []).map((r) => (
            <tr key={'r' + r.name + r.kind}>
              <td>
                {r.kind} resource <code>{r.name}</code>
              </td>
              <td>
                <StateBadge state={r.status} />
              </td>
              <td />
            </tr>
          ))}
        </tbody>
      </table>

      <h2>Users</h2>
      {unavailable('activity')}
      {d.activity && (
        <table className="small" id="users">
          <thead>
            <tr>
              <th>User</th>
              <th>Jobs</th>
              <th>Tasks</th>
              <th>Queued</th>
              <th>Active</th>
              <th>Completed</th>
              <th>Failed</th>
              <th>Held</th>
              <th>Canceled</th>
              <th>Linked identities</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {d.activity.users.map((u) => (
              <tr key={u.user} data-user={u.user}>
                <td>{u.user}</td>
                <td>{u.jobs}</td>
                <td>{u.tasks}</td>
                <td>{u.queued}</td>
                <td>{u.active}</td>
                <td>{u.completed}</td>
                <td>{u.failed}</td>
                <td>{u.held}</td>
                <td>{u.canceled}</td>
                <td className="links-count">
                  {links === null ? (
                    ''
                  ) : (
                    <Link href={'/admin/identities?user=' + encodeURIComponent(u.user)}>{links[u.user] ?? 0}</Link>
                  )}
                </td>
                <td>
                  <button onClick={() => setUser(u.user)}>Show</button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {user !== null && <UserActivity user={user} onClose={() => setUser(null)} />}

      <h2>Recent failures</h2>
      {d.activity && <ActivityTable rows={d.activity.recent_failures} showOwner />}

      <h2>Incidents</h2>
      {unavailable('incidents')}
      {d.incidents && d.incidents.length === 0 && <p className="empty">No incidents.</p>}
      {d.incidents && d.incidents.length > 0 && (
        <table className="small" id="incidents">
          <thead>
            <tr>
              <th>Name</th>
              <th>Type</th>
              <th>Status</th>
              <th>Start</th>
              <th>End</th>
              <th>Resolution</th>
            </tr>
          </thead>
          <tbody>
            {d.incidents.map((i) => (
              <tr key={i.id}>
                <td title={i.description}>{i.name}</td>
                <td>{i.type}</td>
                <td>
                  <StateBadge state={i.status} />
                </td>
                <td>{new Date(i.start).toLocaleString()}</td>
                <td>{i.end ? new Date(i.end).toLocaleString() : ''}</td>
                <td>{i.resolution}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}

      <h2>Events</h2>
      {unavailable('events')}
      {d.events && d.events.length === 0 && <p className="empty">No events.</p>}
      {d.events && d.events.length > 0 && (
        <table className="small" id="events">
          <tbody>
            {d.events.map((e) => (
              <tr key={e.id}>
                <td>{new Date(e.occurred_at).toLocaleString()}</td>
                <td>{e.name}</td>
                <td>
                  <StateBadge state={e.status} />
                </td>
                <td className="muted">{e.description}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}

function UserActivity({ user, onClose }: { user: string; onClose: () => void }) {
  const act = useJSON<ActivityResponse>('/web/api/admin/activity?user=' + encodeURIComponent(user));
  return (
    <div className="panel" id="user-activity">
      <h3>
        Activity of {user} <button onClick={onClose}>Close</button>
      </h3>
      {act.state === 'loading' && <p>Loading…</p>}
      {act.state === 'error' && <p className="error">{act.error.message}</p>}
      {act.state === 'ok' && act.data.truncated && (
        <p className="notice">More matched than one read takes; these are the newest.</p>
      )}
      {act.state === 'ok' && <ActivityTable rows={act.data.rows} showOwner />}
    </div>
  );
}

'use client';

import Link from 'next/link';
import { useCallback, useEffect, useState, type FormEvent, type ReactNode } from 'react';

import { StateBadge } from '@/components/ActivityTable';
import { serviceChanged } from '@/components/ServiceBanner';
import { loginHref, useSession } from '@/lib/api';
import { adminOps, runAdminOp, servicePath, type AdminOp, type ServiceState } from '@/lib/adminOps';
import { apiJSON } from '@/lib/token';

// The service mode, incidents, events and resource status, for the
// accounts in IRI_ADMINS. Every list and every change is a call to the
// API with the session token: the same endpoints and checks as any client.

interface Incident {
  id: string;
  name?: string;
  description?: string;
  status: string;
  type: string;
  start: string;
  end?: string | null;
  resolution: string;
}

interface StatusEvent {
  id: string;
  name?: string;
  description?: string;
  status: string;
  occurred_at: string;
}

interface Resource {
  id: string;
  name: string;
  current_status: string;
}

interface Data {
  service: ServiceState;
  incidents: Incident[];
  events: StatusEvent[];
  resources: Resource[];
}

const statuses = ['up', 'degraded', 'down', 'unknown'];
const modes = ['normal', 'read-only', 'maintenance'] as const;
const finished = (i: Incident) => i.resolution === 'completed' || i.resolution === 'cancelled';
const iso = (local: string) => (local ? new Date(local).toISOString() : undefined);

export default function AdminStatus() {
  const { loading, session } = useSession();
  const [data, setData] = useState<Data | null>(null);
  const [loadError, setLoadError] = useState('');
  const [result, setResult] = useState<{ ok: boolean; text: string } | null>(null);
  const [confirm, setConfirm] = useState<{ text: string; run: () => void } | null>(null);

  const reload = useCallback(async () => {
    const [svc, inc, ev, res] = await Promise.all([
      apiJSON<ServiceState>(servicePath),
      apiJSON<Incident[]>('/api/v2/status/incidents'),
      apiJSON<StatusEvent[]>('/api/v2/status/events'),
      apiJSON<Resource[]>('/api/v2/status/resources'),
    ]);
    const bad = [svc, inc, ev, res].find((a) => !a.ok);
    if (bad) {
      setLoadError(bad.problem);
      return;
    }
    setLoadError('');
    setData({ service: svc.data!, incidents: inc.data!, events: ev.data!, resources: res.data! });
  }, []);

  useEffect(() => {
    if (session?.admin) void reload();
  }, [session?.admin, reload]);

  /** Runs op and reloads; the outcome shows in #admin-result. */
  const run = async (op: AdminOp, params: Record<string, string>, body: unknown, done: string) => {
    const a = await runAdminOp<unknown>(op, params, body);
    setResult(a.ok ? { ok: true, text: done } : { ok: false, text: a.problem });
    if (a.ok && op.name === adminOps.setMode.name) window.dispatchEvent(new Event(serviceChanged));
    await reload();
    return a.ok;
  };

  const ask: Ask = (text, act) => setConfirm({ text, run: act });

  if (loading) return <p>Loading…</p>;
  if (!session)
    return (
      <p>
        <a className="button" href={loginHref('/admin/status')}>
          Log in
        </a>{' '}
        to manage the service.
      </p>
    );
  if (!session.admin)
    return (
      <p className="error" id="forbidden">
        Your account is not an administrator of this server.
      </p>
    );

  return (
    <section>
      <h1>Service status and incidents</h1>
      <p className="muted">
        Changes here are calls to the API as {session.user}, recorded in the server&apos;s audit journal. <Link href="/admin">Admin overview</Link>
      </p>
      {result && (
        <p className={result.ok ? 'notice' : 'error'} id={result.ok ? 'admin-result' : 'admin-error'}>
          {result.text}
        </p>
      )}
      {loadError && <p className="error">{loadError}</p>}
      {data && (
        <>
          <ModeForm
            service={data.service}
            onSubmit={(body) =>
              setConfirm({
                text:
                  body.mode === 'normal'
                    ? 'Resume normal service? Every change the API refused will be accepted again.'
                    : `Put the service in ${body.mode}? Every API operation that changes state will answer 503 until it resumes.`,
                run: () => void run(adminOps.setMode, {}, body, `The service is now ${body.mode}.`),
              })
            }
          />
          <Incidents data={data} run={run} ask={ask} />
          <Events data={data} run={run} />
          <Resources data={data} run={run} ask={ask} />
        </>
      )}
      {confirm && (
        <div className="modal" role="dialog" aria-modal="true" aria-labelledby="confirm-text" id="confirm">
          <div className="panel">
            <p id="confirm-text">{confirm.text}</p>
            <button
              id="confirm-yes"
              onClick={() => {
                confirm.run();
                setConfirm(null);
              }}
            >
              Confirm
            </button>{' '}
            <button id="confirm-no" className="secondary" onClick={() => setConfirm(null)}>
              Cancel
            </button>
          </div>
        </div>
      )}
    </section>
  );
}

type Run = (op: AdminOp, params: Record<string, string>, body: unknown, done: string) => Promise<boolean>;
/** Asks for confirmation, then runs act. */
type Ask = (text: string, act: () => void) => void;

function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="form-row">
      <label>{label}</label>
      {children}
    </div>
  );
}

function ModeForm({ service, onSubmit }: { service: ServiceState; onSubmit: (b: { mode: string; message?: string; until?: string }) => void }) {
  const [mode, setMode] = useState<string>(service.mode === 'normal' ? 'read-only' : 'normal');
  const [message, setMessage] = useState('');
  const [until, setUntil] = useState('');
  const submit = (e: FormEvent) => {
    e.preventDefault();
    onSubmit(mode === 'normal' ? { mode } : { mode, message: message || undefined, until: iso(until) });
  };
  return (
    <div className="panel" id="mode">
      <h2>
        Service mode: <span id="current-mode" className={`state state-${service.mode}`}>{service.mode}</span>
      </h2>
      {service.message && <p className="muted">{service.message}</p>}
      {service.since && <p className="muted">Since {new Date(service.since).toLocaleString()}</p>}
      {service.until && <p className="muted">Ends at {new Date(service.until).toLocaleString()}</p>}
      <form onSubmit={submit}>
        <Field label="New mode">
          <select id="mode-select" value={mode} onChange={(e) => setMode(e.target.value)}>
            {modes.map((m) => (
              <option key={m}>{m}</option>
            ))}
          </select>
        </Field>
        {mode !== 'normal' && (
          <>
            <Field label="Message">
              <input id="mode-message" size={60} value={message} onChange={(e) => setMessage(e.target.value)} />
            </Field>
            <Field label="Ends at">
              <input id="mode-until" type="datetime-local" value={until} onChange={(e) => setUntil(e.target.value)} />
            </Field>
          </>
        )}
        <button type="submit" data-admin-op="mode.set" id="mode-set">
          Set mode
        </button>
      </form>
    </div>
  );
}

function Incidents({ data, run, ask }: { data: Data; run: Run; ask: Ask }) {
  const [name, setName] = useState('');
  const [desc, setDesc] = useState('');
  const [type, setType] = useState('unplanned');
  const [status, setStatus] = useState('down');
  const [end, setEnd] = useState('');
  const [resources, setResources] = useState<string[]>([]);
  const [edit, setEdit] = useState<string | null>(null);
  const open = async (e: FormEvent) => {
    e.preventDefault();
    const ok = await run(
      adminOps.openIncident,
      {},
      { name, description: desc, type, status, resources, end: iso(end) },
      `Incident "${name}" opened.`,
    );
    if (ok) {
      setName('');
      setDesc('');
      setResources([]);
    }
  };
  return (
    <>
      <h2>Incidents</h2>
      {data.incidents.length === 0 && <p className="empty">No incidents.</p>}
      {data.incidents.length > 0 && (
        <table className="small" id="incidents">
          <thead>
            <tr>
              <th>Name</th>
              <th>Type</th>
              <th>Status</th>
              <th>Start</th>
              <th>End</th>
              <th>Resolution</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {data.incidents.map((i) => (
              <tr key={i.id} data-incident={i.id}>
                <td title={i.description}>{i.name}</td>
                <td>{i.type}</td>
                <td>
                  <StateBadge state={i.status} />
                </td>
                <td>{new Date(i.start).toLocaleString()}</td>
                <td>{i.end ? new Date(i.end).toLocaleString() : ''}</td>
                <td>{i.resolution}</td>
                <td>
                  {!finished(i) && (
                    <>
                      <button className="secondary" onClick={() => setEdit(edit === i.id ? null : i.id)}>
                        Edit
                      </button>{' '}
                      <button
                        data-admin-op="incident.resolve"
                        onClick={() =>
                          ask(`Resolve "${i.name}" as completed? Its resources' status returns to up.`, () =>
                            void run(adminOps.resolveIncident, { incident_id: i.id }, {}, `Incident "${i.name}" resolved.`),
                          )
                        }
                      >
                        Resolve
                      </button>
                    </>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {edit && <EditIncident incident={data.incidents.find((i) => i.id === edit)!} run={run} onDone={() => setEdit(null)} />}
      <details className="panel" id="open-incident">
        <summary>Open an incident</summary>
        <form onSubmit={open}>
          <Field label="Name">
            <input id="incident-name" required value={name} onChange={(e) => setName(e.target.value)} />
          </Field>
          <Field label="Description">
            <input id="incident-description" size={60} value={desc} onChange={(e) => setDesc(e.target.value)} />
          </Field>
          <Field label="Type">
            <select id="incident-type" value={type} onChange={(e) => setType(e.target.value)}>
              <option>unplanned</option>
              <option>planned</option>
              <option>reservation</option>
            </select>
          </Field>
          <Field label="Status">
            <select id="incident-status" value={status} onChange={(e) => setStatus(e.target.value)}>
              {statuses.map((s) => (
                <option key={s}>{s}</option>
              ))}
            </select>
          </Field>
          <Field label="Expected end">
            <input id="incident-end" type="datetime-local" value={end} onChange={(e) => setEnd(e.target.value)} />
          </Field>
          <Field label="Resources">
            <span>
              {data.resources.map((r) => (
                <label key={r.id} className="check">
                  <input
                    type="checkbox"
                    name="incident-resource"
                    value={r.name}
                    checked={resources.includes(r.id)}
                    onChange={(e) => setResources(e.target.checked ? [...resources, r.id] : resources.filter((x) => x !== r.id))}
                  />{' '}
                  {r.name}
                </label>
              ))}
            </span>
          </Field>
          <button type="submit" data-admin-op="incident.open" id="incident-open">
            Open incident
          </button>
        </form>
      </details>
    </>
  );
}

function EditIncident({ incident, run, onDone }: { incident: Incident; run: Run; onDone: () => void }) {
  const [status, setStatus] = useState(incident.status);
  const [desc, setDesc] = useState(incident.description ?? '');
  const [end, setEnd] = useState('');
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const body: Record<string, unknown> = { status, description: desc };
    if (end) body.end = iso(end);
    if (await run(adminOps.updateIncident, { incident_id: incident.id }, body, `Incident "${incident.name}" updated.`)) onDone();
  };
  return (
    <form className="panel" id="edit-incident" onSubmit={save}>
      <h3>Edit {incident.name}</h3>
      <Field label="Status">
        <select id="edit-status" value={status} onChange={(e) => setStatus(e.target.value)}>
          {statuses.map((s) => (
            <option key={s}>{s}</option>
          ))}
        </select>
      </Field>
      <Field label="Description">
        <input id="edit-description" size={60} value={desc} onChange={(e) => setDesc(e.target.value)} />
      </Field>
      <Field label="Expected end">
        <input id="edit-end" type="datetime-local" value={end} onChange={(e) => setEnd(e.target.value)} />
      </Field>
      <button type="submit" data-admin-op="incident.update" id="incident-update">
        Save
      </button>{' '}
      <button type="button" className="secondary" onClick={onDone}>
        Cancel
      </button>
    </form>
  );
}

function Events({ data, run }: { data: Data; run: Run }) {
  const [resource, setResource] = useState(data.resources[0]?.id ?? '');
  const [status, setStatus] = useState('degraded');
  const [incident, setIncident] = useState('');
  const [desc, setDesc] = useState('');
  const add = async (e: FormEvent) => {
    e.preventDefault();
    const body: Record<string, unknown> = { resource, status, description: desc };
    if (incident) body.incident_id = incident;
    if (await run(adminOps.addEvent, {}, body, 'Event recorded.')) setDesc('');
  };
  return (
    <>
      <h2>Events</h2>
      {data.events.length === 0 && <p className="empty">No events.</p>}
      {data.events.length > 0 && (
        <table className="small" id="events">
          <tbody>
            {data.events.slice(0, 50).map((e) => (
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
      <details className="panel" id="add-event">
        <summary>Record an event</summary>
        <form onSubmit={add}>
          <Field label="Resource">
            <select id="event-resource" value={resource} onChange={(e) => setResource(e.target.value)}>
              {data.resources.map((r) => (
                <option key={r.id} value={r.id}>
                  {r.name}
                </option>
              ))}
            </select>
          </Field>
          <Field label="Status">
            <select id="event-status" value={status} onChange={(e) => setStatus(e.target.value)}>
              {statuses.map((s) => (
                <option key={s}>{s}</option>
              ))}
            </select>
          </Field>
          <Field label="Incident">
            <select id="event-incident" value={incident} onChange={(e) => setIncident(e.target.value)}>
              <option value="">none</option>
              {data.incidents
                .filter((i) => !finished(i))
                .map((i) => (
                  <option key={i.id} value={i.id}>
                    {i.name}
                  </option>
                ))}
            </select>
          </Field>
          <Field label="Description">
            <input id="event-description" size={60} value={desc} onChange={(e) => setDesc(e.target.value)} />
          </Field>
          <button type="submit" data-admin-op="event.add" id="event-add">
            Record event
          </button>
        </form>
      </details>
    </>
  );
}

function Resources({ data, run, ask }: { data: Data; run: Run; ask: Ask }) {
  const [choice, setChoice] = useState<Record<string, string>>({});
  const [reason, setReason] = useState<Record<string, string>>({});
  const overrides = new Map(data.service.resource_status_overrides.map((o) => [o.resource_id, o]));
  return (
    <>
      <h2>Resource status</h2>
      <p className="muted">An override replaces what a resource&apos;s probe and events say until it is cleared. The reason is public.</p>
      <table className="small" id="resources">
        <thead>
          <tr>
            <th>Resource</th>
            <th>Current status</th>
            <th>Override</th>
            <th />
          </tr>
        </thead>
        <tbody>
          {data.resources.map((r) => {
            const o = overrides.get(r.id);
            return (
              <tr key={r.id} data-resource={r.name}>
                <td>{r.name}</td>
                <td>
                  <StateBadge state={r.current_status} />
                </td>
                <td className="muted">{o ? `${o.status}${o.reason ? ': ' + o.reason : ''}` : ''}</td>
                <td>
                  <select
                    aria-label={`status of ${r.name}`}
                    value={choice[r.id] ?? 'down'}
                    onChange={(e) => setChoice({ ...choice, [r.id]: e.target.value })}
                  >
                    {statuses.map((s) => (
                      <option key={s}>{s}</option>
                    ))}
                  </select>{' '}
                  <input
                    aria-label={`reason for ${r.name}`}
                    placeholder="reason"
                    value={reason[r.id] ?? ''}
                    onChange={(e) => setReason({ ...reason, [r.id]: e.target.value })}
                  />{' '}
                  <button
                    data-admin-op="resource-status.set"
                    onClick={() =>
                      void run(
                        adminOps.setResourceStatus,
                        { resource_id: r.id },
                        { status: choice[r.id] ?? 'down', reason: reason[r.id] ?? '' },
                        `${r.name} is now ${choice[r.id] ?? 'down'} until cleared.`,
                      )
                    }
                  >
                    Override
                  </button>{' '}
                  {o && (
                    <button
                      className="secondary"
                      data-admin-op="resource-status.clear"
                      onClick={() =>
                        ask(`Clear the override of ${r.name}? Its probe and events decide its status again.`, () =>
                          void run(adminOps.clearResourceStatus, { resource_id: r.id }, undefined, `${r.name}: override cleared.`),
                        )
                      }
                    >
                      Clear
                    </button>
                  )}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </>
  );
}

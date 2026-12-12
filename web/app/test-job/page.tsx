'use client';

import Link from 'next/link';
import { useEffect, useState } from 'react';

import { StateBadge } from '@/components/ActivityTable';
import { loginHref, useJSON, useSession } from '@/lib/api';

interface Preset {
  id: string;
  title: string;
  param?: string;
  min?: number;
  max?: number;
  default?: number;
  multinode?: boolean;
}

interface Options {
  resources: { id: string; name: string; multinode: boolean }[];
  presets: Preset[];
  projects: string[];
  projects_error?: string;
}

interface Job {
  id: string;
  status?: { state: string; exit_code?: number | null; message?: string | null };
}

/** The API's problem detail, or the web interface's error, as one line. */
interface Problem {
  title?: string;
  detail?: string;
  error?: string;
  status?: number;
}

const terminal = new Set(['completed', 'failed', 'canceled']);

async function send(path: string, csrf: string, body?: unknown): Promise<{ ok: boolean; status: number; data: unknown }> {
  const resp = await fetch(path, {
    method: 'POST',
    credentials: 'same-origin',
    headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf, Accept: 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  let data: unknown = null;
  try {
    data = await resp.json();
  } catch {
    // no body
  }
  return { ok: resp.ok, status: resp.status, data };
}

function problemText(p: Problem | null, status: number): string {
  if (!p) return `The request failed (${status}).`;
  if (p.title && p.detail && p.detail !== p.title) return `${p.title}: ${p.detail}`;
  return p.detail || p.title || p.error || `The request failed (${status}).`;
}

// A small preset job, submitted through the IRI API as the logged-in user,
// to check that the facility runs your work.
export default function TestJob() {
  const { loading, session } = useSession();
  const opts = useJSON<Options>(session ? '/web/api/test-jobs/options' : null);
  const [resource, setResource] = useState('');
  const [preset, setPreset] = useState('hello');
  const [param, setParam] = useState<number | ''>('');
  const [project, setProject] = useState('');
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState('');
  const [job, setJob] = useState<{ resource: string; job: Job } | null>(null);

  const o = opts.state === 'ok' ? opts.data : null;
  const res = o?.resources.find((r) => r.id === resource) ?? o?.resources[0];
  const presets = (o?.presets ?? []).filter((p) => !p.multinode || res?.multinode);
  const p = presets.find((x) => x.id === preset) ?? presets[0];

  // Follows the job until it ends.
  const state = job?.job.status?.state ?? '';
  useEffect(() => {
    if (!job || terminal.has(state)) return;
    const t = setTimeout(async () => {
      const resp = await fetch(`/web/api/test-jobs/${encodeURIComponent(job.resource)}/${encodeURIComponent(job.job.id)}`, {
        credentials: 'same-origin',
        headers: { Accept: 'application/json' },
      });
      if (resp.ok) setJob({ resource: job.resource, job: (await resp.json()) as Job });
    }, 2000);
    return () => clearTimeout(t);
  }, [job, state]);

  if (loading) return <p>Loading…</p>;
  if (!session)
    return (
      <p>
        <a className="button" href={loginHref()}>
          Log in
        </a>{' '}
        to submit a test job.
      </p>
    );
  if (opts.state === 'loading') return <p>Loading…</p>;
  if (opts.state === 'error') return <p className="error">{opts.error.message}</p>;

  const submit = async () => {
    if (!res || !p) return;
    setBusy(true);
    setProblem('');
    setJob(null);
    const body: Record<string, unknown> = { resource: res.id, preset: p.id };
    if (p.param) body.param = param === '' ? p.default : param;
    if (project) body.project = project;
    const r = await send('/web/api/test-jobs', session.csrf_token, body);
    setBusy(false);
    if (!r.ok) setProblem(problemText(r.data as Problem | null, r.status));
    else setJob({ resource: res.id, job: r.data as Job });
  };
  const cancel = async () => {
    if (!job) return;
    const r = await send(
      `/web/api/test-jobs/${encodeURIComponent(job.resource)}/${encodeURIComponent(job.job.id)}/cancel`,
      session.csrf_token,
    );
    if (!r.ok) setProblem(problemText(r.data as Problem | null, r.status));
  };

  return (
    <section>
      <h1>Test a job</h1>
      <p className="muted">
        Submit a small job as <strong>{session.user}</strong> to check that the facility runs your work. It goes through the IRI
        API like any client&apos;s job: the same checks, limits and allocation, and it is marked as a test job.
      </p>
      {o!.resources.length === 0 ? (
        <p className="empty">This facility has no compute resource.</p>
      ) : (
        <form
          id="test-job-form"
          onSubmit={(e) => {
            e.preventDefault();
            void submit();
          }}
        >
          <div className="form-row">
            <label htmlFor="tj-resource">Resource</label>
            <select id="tj-resource" value={res?.id} onChange={(e) => setResource(e.target.value)}>
              {o!.resources.map((r) => (
                <option key={r.id} value={r.id}>
                  {r.name}
                </option>
              ))}
            </select>
          </div>
          <div className="form-row">
            <label htmlFor="tj-preset">Job</label>
            <select
              id="tj-preset"
              value={p?.id}
              onChange={(e) => {
                setPreset(e.target.value);
                setParam('');
              }}
            >
              {presets.map((x) => (
                <option key={x.id} value={x.id}>
                  {x.title}
                </option>
              ))}
            </select>
          </div>
          {p?.param && (
            <div className="form-row">
              <label htmlFor="tj-param">{p.param.charAt(0).toUpperCase() + p.param.slice(1)}</label>
              <input
                id="tj-param"
                type="number"
                min={p.min}
                max={p.max}
                placeholder={String(p.default)}
                value={param}
                onChange={(e) => setParam(e.target.value === '' ? '' : Number(e.target.value))}
              />
              <span className="muted">
                {p.min} to {p.max}
              </span>
            </div>
          )}
          <div className="form-row">
            <label htmlFor="tj-project">Project</label>
            <select id="tj-project" value={project} onChange={(e) => setProject(e.target.value)}>
              <option value="">(none)</option>
              {o!.projects.map((x) => (
                <option key={x} value={x}>
                  {x}
                </option>
              ))}
            </select>
            {o!.projects_error && <span className="muted">Your projects cannot be read: {o!.projects_error}</span>}
          </div>
          <div className="form-row">
            <button id="tj-submit" type="submit" disabled={busy}>
              Submit test job
            </button>
          </div>
        </form>
      )}
      {problem && (
        <p className="error" id="tj-error">
          {problem}
        </p>
      )}
      {job && (
        <div className="panel" id="tj-job">
          <h2>
            Job <span className="mono">{job.job.id}</span> <StateBadge state={state || 'new'} />
          </h2>
          {job.job.status?.exit_code != null && <p id="tj-exit">Exit code {job.job.status.exit_code}</p>}
          {job.job.status?.message && <p className="muted">{job.job.status.message}</p>}
          <p>
            <Link id="tj-activity" href={`/activity/job/${job.job.id}`}>
              See it in your activity
            </Link>
            {!terminal.has(state) && (
              <>
                {' '}
                <button id="tj-cancel" type="button" onClick={() => void cancel()}>
                  Cancel
                </button>
              </>
            )}
          </p>
        </div>
      )}
    </section>
  );
}

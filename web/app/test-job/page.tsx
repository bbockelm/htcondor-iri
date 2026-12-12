'use client';

import Link from 'next/link';
import { useEffect, useState } from 'react';

import { StateBadge } from '@/components/ActivityTable';
import { loginHref, useSession } from '@/lib/api';
import { useEvents } from '@/lib/events';
import { useFacility, useHome, useProjects } from '@/lib/facility';
import { presets as allPresets, testJobHeader } from '@/lib/presets';
import { apiJSON, jsonBody } from '@/lib/token';

interface Job {
  id: string;
  status?: { state: string; exit_code?: number | null; message?: string | null };
}

const terminal = new Set(['completed', 'failed', 'canceled']);

// A small preset job, submitted to the IRI API with the session token as
// the logged-in user, to check that the facility runs your work.
export default function TestJob() {
  const { loading, session } = useSession();
  const info = useFacility();
  const facility = info.state === 'ok' ? info.data : null;
  const computes = facility?.resources.filter((r) => r.kind === 'compute') ?? [];
  const projects = useProjects(!!session);
  const home = useHome(facility?.resources, !!session);
  const [resource, setResource] = useState('');
  const [preset, setPreset] = useState('hello');
  const [param, setParam] = useState<number | ''>('');
  const [project, setProject] = useState('');
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState('');
  const [job, setJob] = useState<{ resource: string; job: Job } | null>(null);

  const res = computes.find((r) => r.id === resource) ?? computes[0];
  const presets = allPresets.filter((p) => !p.multinode || res?.multinode);
  const p = presets.find((x) => x.id === preset) ?? presets[0];

  // Follows the job through the live updates, and the API now and then.
  const state = job?.job.status?.state ?? '';
  const [version, setVersion] = useState(0);
  useEvents(
    (e) => {
      if (!job) return;
      if (e.type === 'reset') setVersion((v) => v + 1);
      else if (e.type === 'row' && e.row?.kind === 'job' && e.row.id === job.job.id)
        setJob({ resource: job.resource, job: { id: job.job.id, status: { state: e.row.state, exit_code: e.row.exit_code ?? null, message: e.row.message ?? null } } });
    },
    !!session && !!job && !terminal.has(state),
  );
  // Read the job once the stream is up: it may have changed before.
  const jobId = job?.job.id;
  useEffect(() => {
    if (jobId) setVersion((v) => v + 1);
  }, [jobId]);
  useEffect(() => {
    if (!job || version === 0) return;
    let live = true;
    apiJSON<Job>(`/api/v2/compute/status/${encodeURIComponent(job.resource)}/${encodeURIComponent(job.job.id)}`).then(
      (a) => live && a.ok && a.data && setJob({ resource: job.resource, job: a.data }),
    );
    return () => {
      live = false;
    };
  }, [version]);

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
  if (info.state === 'loading') return <p>Loading…</p>;
  if (info.state === 'error') return <p className="error">{info.error.message}</p>;

  const submit = async () => {
    if (!res || !p) return;
    setBusy(true);
    setProblem('');
    setJob(null);
    const spec = p.spec(param === '' ? (p.default ?? 0) : param, facility!.facility);
    if (home) spec.directory = home;
    if (project) spec.attributes = { ...spec.attributes, account: project };
    const a = await apiJSON<Job>(
      `/api/v2/compute/job/${encodeURIComponent(res.id)}`,
      jsonBody('POST', spec, { [testJobHeader]: '1' }),
    );
    setBusy(false);
    if (!a.ok) setProblem(a.problem);
    else setJob({ resource: res.id, job: a.data! });
  };
  const cancel = async () => {
    if (!job) return;
    const a = await apiJSON(`/api/v2/compute/cancel/${encodeURIComponent(job.resource)}/${encodeURIComponent(job.job.id)}`, {
      method: 'DELETE',
    });
    if (!a.ok) setProblem(a.problem);
  };

  return (
    <section>
      <h1>Test a job</h1>
      <p className="muted">
        Submit a small job as <strong>{session.user}</strong> to check that the facility runs your work. It goes to the IRI API
        like any client&apos;s job: the same checks, limits and allocation, and it is marked as a test job.
      </p>
      {computes.length === 0 ? (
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
              {computes.map((r) => (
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
              {projects.map((x) => (
                <option key={x} value={x}>
                  {x}
                </option>
              ))}
            </select>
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

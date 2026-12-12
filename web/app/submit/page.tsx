'use client';

import { useRouter } from 'next/navigation';
import { useEffect, useMemo, useState } from 'react';

import { loginHref, useSession } from '@/lib/api';
import { fmtBytes, useFacility, useHome, useProjects } from '@/lib/facility';
import { join, ls, upload } from '@/lib/fs';
import { presets as allPresets, testJobHeader, type JobSpec } from '@/lib/presets';
import { apiJSON, jsonBody } from '@/lib/token';

interface APIResource {
  id: string;
  name: string;
  description?: string;
  attributes?: Record<string, unknown> | null;
}

interface Form {
  name: string;
  executable: string;
  args: string; // one per line
  env: string; // KEY=VALUE per line
  directory: string;
  duration: string;
  nodes: string;
  procs: string;
  cores: string;
  memory: string; // MiB
  queue: string;
  project: string;
  stdout: string;
  stderr: string;
}

const empty: Form = {
  name: '', executable: '', args: '', env: '', directory: '', duration: '', nodes: '', procs: '', cores: '', memory: '',
  queue: '', project: '', stdout: '', stderr: '',
};

const mib = 1 << 20;
const int = (s: string) => (s.trim() === '' ? undefined : Number(s));

/** The JobSpec the form describes: only the fields given. */
function specOf(f: Form): JobSpec {
  const spec: JobSpec = {};
  if (f.name.trim()) spec.name = f.name.trim();
  if (f.executable.trim()) spec.executable = f.executable.trim();
  const args = f.args.split('\n').filter((l) => l !== '');
  if (args.length) spec.arguments = args;
  const env: Record<string, string> = {};
  for (const line of f.env.split('\n')) {
    const i = line.indexOf('=');
    if (i > 0) env[line.slice(0, i).trim()] = line.slice(i + 1);
  }
  if (Object.keys(env).length) spec.environment = env;
  if (f.directory.trim()) spec.directory = f.directory.trim();
  if (f.stdout.trim()) spec.stdout_path = f.stdout.trim();
  if (f.stderr.trim()) spec.stderr_path = f.stderr.trim();
  const res: NonNullable<JobSpec['resources']> = {};
  if (int(f.nodes) !== undefined) res.node_count = int(f.nodes);
  if (int(f.procs) !== undefined) res.process_count = int(f.procs);
  if (int(f.cores) !== undefined) res.cpu_cores_per_process = int(f.cores);
  if (int(f.memory) !== undefined) res.memory = int(f.memory)! * mib;
  if (Object.keys(res).length) spec.resources = res;
  const attrs: NonNullable<JobSpec['attributes']> = {};
  if (int(f.duration) !== undefined) attrs.duration = int(f.duration);
  if (f.queue.trim()) attrs.queue_name = f.queue.trim();
  if (f.project) attrs.account = f.project;
  if (Object.keys(attrs).length) spec.attributes = attrs;
  return spec;
}

/** The form for a JobSpec (a preset's). */
function formOf(spec: JobSpec, keep: Form): Form {
  return {
    ...keep,
    name: spec.name ?? '',
    executable: spec.executable ?? '',
    args: (spec.arguments ?? []).join('\n'),
    env: Object.entries(spec.environment ?? {}).map(([k, v]) => `${k}=${v}`).join('\n'),
    duration: spec.attributes?.duration?.toString() ?? '',
    nodes: spec.resources?.node_count?.toString() ?? '',
    procs: spec.resources?.process_count?.toString() ?? '',
    cores: spec.resources?.cpu_cores_per_process?.toString() ?? '',
    memory: spec.resources?.memory ? String(spec.resources.memory / mib) : '',
    stdout: spec.stdout_path ?? '',
    stderr: spec.stderr_path ?? '',
  };
}

// Submit a job to the IRI API as the logged-in user: a form for the
// JobSpec, with presets, input files uploaded into the job's directory
// first, and a preview of the exact JSON sent. Then the job's live page.
export default function Submit() {
  const router = useRouter();
  const { loading, session } = useSession();
  const info = useFacility();
  const facility = info.state === 'ok' ? info.data : null;
  const computes = facility?.resources.filter((r) => r.kind === 'compute') ?? [];
  const fsID = facility?.resources.find((r) => r.kind === 'filesystem')?.id ?? '';
  const projects = useProjects(!!session);
  const home = useHome(facility?.resources, !!session);
  const [resource, setResource] = useState('');
  const [preset, setPreset] = useState('');
  const [param, setParam] = useState<number | ''>('');
  const [test, setTest] = useState(false);
  const [form, setForm] = useState<Form>(empty);
  const [inputs, setInputs] = useState<File[]>([]);
  const [progress, setProgress] = useState<Record<string, string>>({});
  const [problem, setProblem] = useState('');
  const [busy, setBusy] = useState(false);
  const [apiRes, setApiRes] = useState<APIResource[]>([]);
  // Input files already in the directory, waiting for leave to replace them.
  const [replace, setReplace] = useState<string[] | null>(null);

  const res = computes.find((r) => r.id === resource) ?? computes[0];
  const presets = allPresets.filter((p) => !p.multinode || res?.multinode);
  const p = presets.find((x) => x.id === preset);
  const described = apiRes.find((r) => r.id === res?.id);

  useEffect(() => {
    if (!session) return;
    apiJSON<APIResource[]>('/api/v2/compute/resources').then((a) => a.ok && setApiRes(a.data ?? []));
  }, [session]);
  // The directory defaults to the user's home.
  useEffect(() => {
    if (home) setForm((f) => (f.directory ? f : { ...f, directory: home }));
  }, [home]);
  // A preset fills the form.
  useEffect(() => {
    if (!p || !facility) return;
    const spec = p.spec(param === '' ? (p.default ?? 0) : param, facility.facility);
    setForm((f) => formOf(spec, f));
    setTest(true);
  }, [p, param, facility]);

  const spec = useMemo(() => specOf(form), [form]);
  const set = (k: keyof Form) => (e: { target: { value: string } }) => setForm((f) => ({ ...f, [k]: e.target.value }));

  if (loading) return <p>Loading…</p>;
  if (!session)
    return (
      <p>
        <a className="button" href={loginHref()}>
          Log in
        </a>{' '}
        to submit a job.
      </p>
    );
  if (info.state !== 'ok') return <p>Loading…</p>;
  const limit = facility!.limits.upload;

  const submit = async (replaceOK = false) => {
    if (!res) return;
    setProblem('');
    setReplace(null);
    const big = inputs.find((f) => limit && f.size > limit);
    if (big) {
      setProblem(`${big.name} is ${fmtBytes(big.size)}, over the upload limit of ${fmtBytes(limit)}.`);
      return;
    }
    if (inputs.length && (!fsID || !form.directory)) {
      setProblem('Input files need a directory on a filesystem resource.');
      return;
    }
    setBusy(true);
    try {
      if (inputs.length && !replaceOK) {
        const there = new Set((await ls(fsID, form.directory).catch(() => [])).map((e) => e.name));
        const clash = inputs.map((f) => f.name).filter((n) => there.has(n));
        if (clash.length) {
          setReplace(clash);
          setBusy(false);
          return;
        }
      }
      for (const f of inputs) {
        setProgress((pr) => ({ ...pr, [f.name]: 'sending' }));
        await upload(fsID, join(form.directory, f.name), f, (x) => setProgress((pr) => ({ ...pr, [f.name]: `sending ${Math.round(x * 100)}%` })), (st) =>
          setProgress((pr) => ({ ...pr, [f.name]: st })),
        );
        setProgress((pr) => ({ ...pr, [f.name]: 'uploaded' }));
      }
      const a = await apiJSON<{ id: string }>(
        `/api/v2/compute/job/${encodeURIComponent(res.id)}`,
        jsonBody('POST', spec, test ? { [testJobHeader]: '1' } : {}),
      );
      if (!a.ok) throw new Error(a.problem);
      router.push(`/activity/job/${a.data!.id}`);
    } catch (e) {
      setProblem(e instanceof Error ? e.message : String(e));
      setBusy(false);
    }
  };

  const field = (k: keyof Form, label: string, props: Record<string, unknown> = {}) => (
    <div className="form-row">
      <label htmlFor={'js-' + k}>{label}</label>
      <input id={'js-' + k} value={form[k]} onChange={set(k)} {...props} />
    </div>
  );

  return (
    <section>
      <h1>Submit a job</h1>
      <p className="muted">
        As <strong>{session.user}</strong>, to the IRI API: the JSON below is exactly what is sent. A preset fills the form with a
        small test job.
      </p>
      {computes.length === 0 ? (
        <p className="empty">This facility has no compute resource.</p>
      ) : (
        <form
          id="submit-form"
          onSubmit={(e) => {
            e.preventDefault();
            void submit();
          }}
        >
          <div className="form-row">
            <label htmlFor="js-resource">Resource</label>
            <select id="js-resource" value={res?.id} onChange={(e) => setResource(e.target.value)}>
              {computes.map((r) => (
                <option key={r.id} value={r.id}>
                  {r.name}
                </option>
              ))}
            </select>
            <span className="muted" id="js-resource-info">
              {described?.description}
              {described?.attributes && Object.keys(described.attributes).length > 0 && (
                <> · {Object.entries(described.attributes).map(([k, v]) => `${k}: ${JSON.stringify(v)}`).join(', ')}</>
              )}
            </span>
          </div>
          <div className="form-row">
            <label htmlFor="js-preset">Preset</label>
            <select
              id="js-preset"
              value={preset}
              onChange={(e) => {
                setPreset(e.target.value);
                setParam('');
                if (!e.target.value) setTest(false);
              }}
            >
              <option value="">(none)</option>
              {presets.map((x) => (
                <option key={x.id} value={x.id}>
                  {x.title}
                </option>
              ))}
            </select>
            {p?.param && (
              <>
                <input
                  id="js-param"
                  type="number"
                  aria-label={p.param}
                  min={p.min}
                  max={p.max}
                  placeholder={String(p.default)}
                  value={param}
                  onChange={(e) => setParam(e.target.value === '' ? '' : Number(e.target.value))}
                />
                <span className="muted">
                  {p.param}, {p.min} to {p.max}
                </span>
              </>
            )}
          </div>
          {field('name', 'Name')}
          {field('executable', 'Executable', { required: true, placeholder: '/bin/echo' })}
          <div className="form-row">
            <label htmlFor="js-args">Arguments</label>
            <textarea id="js-args" rows={3} value={form.args} onChange={set('args')} placeholder="one per line" />
          </div>
          <div className="form-row">
            <label htmlFor="js-env">Environment</label>
            <textarea id="js-env" rows={2} value={form.env} onChange={set('env')} placeholder="NAME=value, one per line" />
          </div>
          {field('directory', 'Directory')}
          {field('duration', 'Duration (s)', { type: 'number', min: 1 })}
          {field('nodes', 'Nodes', { type: 'number', min: 1 })}
          {field('procs', 'Processes', { type: 'number', min: 1 })}
          {field('cores', 'Cores per process', { type: 'number', min: 1 })}
          {field('memory', 'Memory (MiB)', { type: 'number', min: 1 })}
          {field('queue', 'Queue')}
          <div className="form-row">
            <label htmlFor="js-project">Project</label>
            <select id="js-project" value={form.project} onChange={set('project')}>
              <option value="">(none)</option>
              {projects.map((x) => (
                <option key={x} value={x}>
                  {x}
                </option>
              ))}
            </select>
          </div>
          {field('stdout', 'Standard output')}
          {field('stderr', 'Standard error')}
          <div className="form-row">
            <label htmlFor="js-inputs">Input files</label>
            <input id="js-inputs" type="file" multiple onChange={(e) => setInputs(Array.from(e.target.files ?? []))} />
            <span className="muted">uploaded into the directory first; up to {fmtBytes(limit)} each</span>
          </div>
          {inputs.length > 0 && (
            <ul id="js-input-progress">
              {inputs.map((f) => (
                <li key={f.name} data-file={f.name}>
                  {f.name} ({fmtBytes(f.size)}) <span className="muted">{progress[f.name] ?? ''}</span>
                </li>
              ))}
            </ul>
          )}
          <div className="form-row">
            <label htmlFor="js-test">Test job</label>
            <input id="js-test" type="checkbox" checked={test} onChange={(e) => setTest(e.target.checked)} />
            <span className="muted">marked as a test job; at most {5} at once</span>
          </div>
          <h2>JobSpec</h2>
          <pre id="js-preview">{`POST /api/v2/compute/job/${res?.id ?? ''}${test ? `\n${testJobHeader}: 1` : ''}\n\n${JSON.stringify(spec, null, 2)}`}</pre>
          <div className="form-row">
            <button id="js-submit" type="submit" disabled={busy}>
              Submit
            </button>
          </div>
        </form>
      )}
      {replace && (
        <div className="notice" id="js-overwrite">
          Already in {form.directory}: <span className="mono">{replace.join(', ')}</span>. Uploading replaces them.{' '}
          <button id="js-overwrite-yes" type="button" onClick={() => void submit(true)}>
            Replace and submit
          </button>{' '}
          <button id="js-overwrite-no" type="button" onClick={() => setReplace(null)}>
            Cancel
          </button>
        </div>
      )}
      {problem && (
        <p className="error" id="js-error">
          {problem}
        </p>
      )}
    </section>
  );
}

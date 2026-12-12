'use client';

import { useRouter } from 'next/navigation';
import { useEffect, useMemo, useState } from 'react';

import { DirectoryPicker } from '@/components/DirectoryPicker';
import { DropZone } from '@/components/DropZone';
import { KeyValueEditor, ListEditor, newItem, newPair, pairProblems, type Item, type Pair } from '@/components/Editors';
import { Disclosure, Field, PageHead, Panel, Spinner } from '@/components/ui';
import { fmtDuration, loginHref, useSession } from '@/lib/api';
import { fmtUnits, unitName, useAccounts } from '@/lib/account';
import { fmtBytes, fmtLimit, useFacility, useHome } from '@/lib/facility';
import { join, ls, upload } from '@/lib/fs';
import { presets as allPresets, testJobHeader, type JobSpec } from '@/lib/presets';
import { apiJSON, jsonBody } from '@/lib/token';

interface APIResource {
  id: string;
  name: string;
  description?: string;
}

interface Form {
  name: string;
  executable: string;
  args: Item[];
  env: Pair[];
  directory: string;
  duration: string; // seconds
  nodes: string;
  procs: string;
  cores: string;
  memory: string; // MiB
  queue: string;
  project: string;
  stdout: string;
  stderr: string;
}

const empty = (): Form => ({
  name: '', executable: '', args: [], env: [], directory: '', duration: '', nodes: '', procs: '', cores: '', memory: '',
  queue: '', project: '', stdout: '', stderr: '',
});

const mib = 1 << 20;
const int = (s: string) => (s.trim() === '' ? undefined : Number(s));

/** The JobSpec the form describes: only the fields given. */
function specOf(f: Form): JobSpec {
  const spec: JobSpec = {};
  if (f.name.trim()) spec.name = f.name.trim();
  if (f.executable.trim()) spec.executable = f.executable.trim();
  if (f.args.length) spec.arguments = f.args.map((a) => a.value);
  const env: Record<string, string> = {};
  for (const p of f.env) if (p.name.trim()) env[p.name.trim()] = p.value;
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

/** The form for a JobSpec (a preset's), keeping where and as whom it runs. */
function formOf(spec: JobSpec, keep: Form): Form {
  return {
    ...keep,
    name: spec.name ?? '',
    executable: spec.executable ?? '',
    args: (spec.arguments ?? []).map((a) => newItem(a)),
    env: Object.entries(spec.environment ?? {}).map(([k, v]) => newPair(k, v)),
    duration: spec.attributes?.duration?.toString() ?? '',
    nodes: spec.resources?.node_count?.toString() ?? '',
    procs: spec.resources?.process_count?.toString() ?? '',
    cores: spec.resources?.cpu_cores_per_process?.toString() ?? '',
    memory: spec.resources?.memory ? String(spec.resources.memory / mib) : '',
    stdout: spec.stdout_path ?? '',
    stderr: spec.stderr_path ?? '',
  };
}

/** What the Advanced section holds, and how much of it is set. */
function advancedSummary(f: Form): string {
  const set = [f.nodes && 'nodes', f.procs && 'processes', f.env.length && 'environment', f.stdout && 'standard output', f.stderr && 'standard error'].filter(Boolean);
  return set.length ? `set: ${set.join(', ')}` : 'nodes, processes, environment, output files';
}

/** A whole number from min up, or empty when optional. */
function wholeProblem(v: string, min: number, max?: number): string | undefined {
  if (v.trim() === '') return undefined;
  const n = Number(v);
  if (!Number.isInteger(n)) return 'Enter a whole number.';
  if (n < min) return `At least ${min}.`;
  if (max !== undefined && n > max) return `At most ${max}.`;
  return undefined;
}

// Submit a job to the IRI API as the logged-in user: examples first, then
// what to run, then the resources it needs, with the rarer inputs under
// Advanced. Input files are uploaded into the job's directory first.
export default function Submit() {
  const router = useRouter();
  const { loading, session } = useSession();
  const info = useFacility();
  const facility = info.state === 'ok' ? info.data : null;
  const computes = facility?.resources.filter((r) => r.kind === 'compute') ?? [];
  const fsRes = facility?.resources.find((r) => r.kind === 'filesystem');
  const accounts = useAccounts(!!session);
  const home = useHome(facility?.resources, !!session);
  const [resource, setResource] = useState('');
  const [preset, setPreset] = useState('');
  const [param, setParam] = useState<number | ''>('');
  const [test, setTest] = useState(false);
  const [form, setForm] = useState<Form>(empty);
  const [inputs, setInputs] = useState<File[]>([]);
  const [progress, setProgress] = useState<Record<string, string>>({});
  const [problem, setProblem] = useState('');
  const [busy, setBusy] = useState('');
  const [tried, setTried] = useState(false);
  const [picking, setPicking] = useState(false);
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
  const limit = facility?.limits.upload ?? 0;

  // What is wrong with the form, by field.
  const problems = useMemo(() => {
    const out: Partial<Record<keyof Form | 'inputs', string>> = {};
    if (!form.executable.trim()) out.executable = 'Give the program to run.';
    const whole: [keyof Form, number, number?][] = [['duration', 1], ['nodes', 1], ['procs', 1], ['cores', 1], ['memory', 1]];
    for (const [k, min, max] of whole) {
      const m = wholeProblem(form[k] as string, min, max);
      if (m) out[k] = m;
    }
    if (!out.nodes && res && !res.multinode && Number(form.nodes) > 1) out.nodes = 'This resource runs single-node jobs.';
    if (pairProblems(form.env).size) out.env = 'Fix the variables marked above.';
    const big = inputs.find((f) => limit && f.size > limit);
    if (big) out.inputs = `${big.name} is ${fmtBytes(big.size)}, over the upload limit of ${fmtBytes(limit)}.`;
    else if (inputs.length && (!fsRes || !form.directory)) out.inputs = 'Input files need a working directory on a filesystem resource.';
    return out;
  }, [form, inputs, limit, fsRes, res]);
  const shown = (k: keyof typeof problems) => (tried || k === 'inputs' || k === 'env' || (k !== 'executable' && form[k as keyof Form] !== '') ? problems[k] : undefined);

  if (loading) return <p className="muted">Loading…</p>;
  if (!session)
    return (
      <p>
        <a className="button" href={loginHref()}>
          Log in
        </a>{' '}
        to submit a job.
      </p>
    );
  if (info.state !== 'ok') return <p className="muted">Loading…</p>;

  const submit = async (replaceOK = false) => {
    if (!res) return;
    setTried(true);
    setProblem('');
    setReplace(null);
    if (Object.keys(problems).length) {
      setProblem('Check the fields marked above.');
      return;
    }
    setBusy('Checking the directory…');
    try {
      if (inputs.length && !replaceOK) {
        const there = new Set((await ls(fsRes!.id, form.directory).catch(() => [])).map((e) => e.name));
        const clash = inputs.map((f) => f.name).filter((n) => there.has(n));
        if (clash.length) {
          setReplace(clash);
          setBusy('');
          return;
        }
      }
      for (const f of inputs) {
        setBusy(`Uploading ${f.name}…`);
        setProgress((pr) => ({ ...pr, [f.name]: 'sending' }));
        await upload(
          fsRes!.id,
          join(form.directory, f.name),
          f,
          (x) => setProgress((pr) => ({ ...pr, [f.name]: `sending ${Math.round(x * 100)}%` })),
          (st) => setProgress((pr) => ({ ...pr, [f.name]: st })),
        );
        setProgress((pr) => ({ ...pr, [f.name]: 'uploaded' }));
      }
      setBusy('Submitting…');
      const a = await apiJSON<{ id: string }>(
        `/api/v2/compute/job/${encodeURIComponent(res.id)}`,
        jsonBody('POST', spec, test ? { [testJobHeader]: '1' } : {}),
      );
      if (!a.ok) throw new Error(a.problem);
      router.push(`/activity/job/${a.data!.id}?submitted=${Date.now()}`);
    } catch (e) {
      setProblem(e instanceof Error ? e.message : String(e));
      setBusy('');
    }
  };

  const allocFor = (project: string) => accounts?.allocations.find((a) => a.project === project);
  const projectHelp = () => {
    const a = form.project && allocFor(form.project);
    if (a)
      return `Charged to ${form.project}: ${fmtUnits(a.remaining)} of ${fmtUnits(a.allocation)} ${unitName(a.unit)} left.`;
    if (accounts && accounts.projects.length === 0) return 'You have no projects here; the job runs without one.';
    return 'The project the job is charged to. Without one, the facility’s default applies.';
  };
  const queueField = () => {
    if (!res) return null;
    if (res.batch_queue)
      return (
        <Field label="Queue" help="This resource submits to one batch queue; choose another resource for another queue.">
          <div className="control">
            <input id="js-queue" value={res.batch_queue} readOnly aria-readonly="true" />
          </div>
        </Field>
      );
    const names = res.queues ?? [];
    if (res.any_queue)
      return (
        <Field label="Queue" htmlFor="js-queue" optional help={names.length ? `Known queues: ${names.join(', ')}. Any name is accepted.` : 'Any queue name is accepted.'}>
          <div className="control">
            <input id="js-queue" list="js-queue-names" value={form.queue} onChange={set('queue')} placeholder={names[0] ?? 'default'} />
            <datalist id="js-queue-names">
              {names.map((q) => (
                <option key={q} value={q} />
              ))}
            </datalist>
          </div>
        </Field>
      );
    return (
      <Field label="Queue" htmlFor="js-queue" help={`The queues this resource accepts${names.length === 1 ? ' (one)' : ''}.`}>
        <div className="control">
          <select id="js-queue" value={form.queue} onChange={set('queue')}>
            <option value="">{names.length === 1 ? `${names[0]} (the only one)` : 'The resource’s default'}</option>
            {names.length > 1 &&
              names.map((q) => (
                <option key={q} value={q}>
                  {q}
                </option>
              ))}
          </select>
        </div>
      </Field>
    );
  };
  const dur = int(form.duration);

  return (
    <section>
      <PageHead
        title="Submit a job"
        lede={
          <>
            Describe the program to run and the resources it needs; the job is sent to the IRI API as <strong>{session.user}</strong>.
          </>
        }
      />
      {computes.length === 0 ? (
        <p className="empty">This facility has no compute resource.</p>
      ) : (
        <>
          <Panel title="Start from an example" aside="Fills the form with a small test job" id="presets">
            <div className="cards" id="js-presets">
              {presets.map((x) => (
                <button
                  key={x.id}
                  type="button"
                  className="card"
                  data-preset={x.id}
                  aria-pressed={preset === x.id}
                  onClick={() => {
                    setPreset(x.id);
                    setParam('');
                  }}
                >
                  <span className="title">{x.title}</span>
                  <span>{x.blurb}</span>
                  <span className="cmd">{x.command}</span>
                </button>
              ))}
            </div>
            {p?.param && (
              <div className="preset-param">
                <label htmlFor="js-param">
                  {p.param[0].toUpperCase() + p.param.slice(1)} ({p.min} to {p.max})
                </label>
                <input
                  id="js-param"
                  type="number"
                  min={p.min}
                  max={p.max}
                  placeholder={String(p.default)}
                  value={param}
                  onChange={(e) => setParam(e.target.value === '' ? '' : Number(e.target.value))}
                />
              </div>
            )}
            {preset && (
              <p className="small-text muted">
                <button
                  type="button"
                  className="link"
                  id="js-clear"
                  onClick={() => {
                    setPreset('');
                    setTest(false);
                    setForm((f) => ({ ...empty(), directory: f.directory, project: f.project, queue: f.queue }));
                  }}
                >
                  Clear the form
                </button>
              </p>
            )}
          </Panel>

          <form
            id="submit-form"
            noValidate
            onSubmit={(e) => {
              e.preventDefault();
              void submit();
            }}
          >
            <Panel title="What to run">
              <div className="fields">
                <Field label="Resource" htmlFor="js-resource" help={described?.description ?? 'Where the job runs.'}>
                  <div className="control">
                    <select id="js-resource" value={res?.id} onChange={(e) => setResource(e.target.value)}>
                      {computes.map((r) => (
                        <option key={r.id} value={r.id}>
                          {r.name}
                        </option>
                      ))}
                    </select>
                  </div>
                </Field>
                <Field label="Job name" htmlFor="js-name" optional help="Shown in your activity, to tell jobs apart.">
                  <div className="control">
                    <input id="js-name" value={form.name} onChange={set('name')} placeholder="e.g. my-analysis" />
                  </div>
                </Field>
                <Field
                  label="Executable"
                  htmlFor="js-executable"
                  wide
                  problem={shown('executable')}
                  help="The program to run: a path on the facility, such as /bin/echo, or one relative to the working directory."
                >
                  <div className="control">
                    <input
                      id="js-executable"
                      className="mono"
                      required
                      value={form.executable}
                      onChange={set('executable')}
                      placeholder="e.g. /bin/echo"
                      aria-invalid={!!shown('executable')}
                    />
                  </div>
                </Field>
                <Field label="Arguments" wide optional help="Each argument as its own entry, in order; no shell quoting is needed.">
                  <ListEditor id="js-args" items={form.args} onChange={(args) => setForm((f) => ({ ...f, args }))} placeholder="argument" addLabel="+ Add argument" noun="Argument" />
                </Field>
                <Field
                  label="Working directory"
                  htmlFor="js-directory"
                  wide
                  help={
                    fsRes
                      ? 'Where the job starts, and where input files are uploaded and output is written.'
                      : 'Where the job starts. This facility has no filesystem resource to browse; type a path.'
                  }
                >
                  <div className="control">
                    <input
                      id="js-directory"
                      className="mono"
                      value={form.directory}
                      readOnly={!!fsRes}
                      onChange={set('directory')}
                      placeholder={fsRes ? '' : '/home/me'}
                      onClick={() => fsRes && setPicking(true)}
                    />
                    {fsRes && (
                      <button type="button" className="secondary" id="js-browse" onClick={() => setPicking(true)}>
                        Browse…
                      </button>
                    )}
                  </div>
                </Field>
                <Field
                  label="Input files"
                  wide
                  optional
                  problem={shown('inputs')}
                  help={`Uploaded into the working directory before the job is submitted; up to ${fmtLimit(limit)} each.`}
                >
                  <DropZone
                    id="js-drop"
                    inputId="js-inputs"
                    title="Drop input files here, or click to choose"
                    hint={form.directory ? <>They go to <span className="mono">{form.directory}</span></> : undefined}
                    disabled={!!busy}
                    onFiles={(items) =>
                      setInputs((cur) => {
                        const names = new Set(items.map((x) => x.file.name));
                        return [...cur.filter((f) => !names.has(f.name)), ...items.map((x) => x.file)];
                      })
                    }
                  />
                  {inputs.length > 0 && (
                    <ul className="filelist" id="js-input-progress">
                      {inputs.map((f) => (
                        <li key={f.name} data-file={f.name} className={limit && f.size > limit ? 'error' : undefined}>
                          <span className="name">{f.name}</span>
                          <span className="size">{fmtBytes(f.size)}</span>
                          <span className="status">{progress[f.name] ?? (limit && f.size > limit ? 'over the limit' : '')}</span>
                          <button
                            type="button"
                            className="icon-button"
                            aria-label={`Remove ${f.name}`}
                            disabled={!!busy}
                            onClick={() => setInputs((cur) => cur.filter((x) => x !== f))}
                          >
                            ✕
                          </button>
                        </li>
                      ))}
                    </ul>
                  )}
                </Field>
              </div>
            </Panel>

            <Panel title="Resources">
              <div className="fields cols-3">
                {queueField()}
                <Field
                  label="Duration"
                  htmlFor="js-duration"
                  optional
                  problem={shown('duration')}
                  help={dur && !problems.duration ? `${fmtDuration(dur)}: the job is stopped after this.` : 'The longest the job may run, in seconds.'}
                >
                  <div className="control">
                    <input id="js-duration" type="number" min={1} value={form.duration} onChange={set('duration')} placeholder="e.g. 3600" aria-invalid={!!shown('duration')} />
                    <span className="unit">seconds</span>
                  </div>
                </Field>
                <Field label="Project" htmlFor="js-project" optional help={projectHelp()}>
                  <div className="control">
                    <select id="js-project" value={form.project} onChange={set('project')}>
                      <option value="">(none)</option>
                      {(accounts?.projects ?? []).map((x) => (
                        <option key={x} value={x}>
                          {x}
                        </option>
                      ))}
                    </select>
                  </div>
                </Field>
                <Field
                  label="Memory"
                  htmlFor="js-memory"
                  optional
                  problem={shown('memory')}
                  help={int(form.memory) && !problems.memory ? `${fmtBytes(int(form.memory)! * mib)} for each process.` : 'For each process, in MiB.'}
                >
                  <div className="control">
                    <input id="js-memory" type="number" min={1} value={form.memory} onChange={set('memory')} placeholder="e.g. 1024" aria-invalid={!!shown('memory')} />
                    <span className="unit">MiB</span>
                  </div>
                </Field>
                <Field label="Cores per process" htmlFor="js-cores" optional problem={shown('cores')} help="CPU cores for each process; default 1.">
                  <div className="control">
                    <input id="js-cores" type="number" min={1} value={form.cores} onChange={set('cores')} placeholder="1" aria-invalid={!!shown('cores')} />
                  </div>
                </Field>
              </div>
            </Panel>

            <Disclosure summary="Advanced" aside={advancedSummary(form)} id="js-advanced">
              <div className="fields">
                <Field
                  label="Nodes"
                  htmlFor="js-nodes"
                  optional
                  problem={shown('nodes')}
                  help={res?.multinode ? 'Machines for the job; default 1.' : 'This resource runs single-node jobs.'}
                >
                  <div className="control">
                    <input id="js-nodes" type="number" min={1} value={form.nodes} onChange={set('nodes')} placeholder="1" aria-invalid={!!shown('nodes')} />
                  </div>
                </Field>
                <Field label="Processes" htmlFor="js-procs" optional problem={shown('procs')} help="Copies of the program across the nodes; default 1.">
                  <div className="control">
                    <input id="js-procs" type="number" min={1} value={form.procs} onChange={set('procs')} placeholder="1" aria-invalid={!!shown('procs')} />
                  </div>
                </Field>
                <Field label="Standard output" htmlFor="js-stdout" optional help="A file for the program's output, relative to the working directory.">
                  <div className="control">
                    <input id="js-stdout" className="mono" value={form.stdout} onChange={set('stdout')} placeholder="e.g. job.out" />
                  </div>
                </Field>
                <Field label="Standard error" htmlFor="js-stderr" optional help="A file for the program's errors, relative to the working directory.">
                  <div className="control">
                    <input id="js-stderr" className="mono" value={form.stderr} onChange={set('stderr')} placeholder="e.g. job.err" />
                  </div>
                </Field>
                <Field label="Environment variables" wide optional problem={shown('env')} help="Set in the job's environment. Names are letters, digits and _.">
                  <KeyValueEditor id="js-env" pairs={form.env} onChange={(env) => setForm((f) => ({ ...f, env }))} />
                </Field>
              </div>
            </Disclosure>

            <div className="submit-bar">
              <button id="js-submit" type="submit" disabled={!!busy}>
                {busy ? 'Submitting…' : 'Submit job'}
              </button>
              <label className="check" htmlFor="js-test">
                <input id="js-test" type="checkbox" checked={test} onChange={(e) => setTest(e.target.checked)} />
                Mark as a test job <span className="muted small-text">(at most 5 at once)</span>
              </label>
              {busy && (
                <span className="statusline" id="js-busy">
                  <Spinner /> {busy}
                </span>
              )}
            </div>
            {replace && (
              <div className="notice" id="js-overwrite">
                Already in <span className="mono">{form.directory}</span>: <span className="mono">{replace.join(', ')}</span>. Uploading replaces
                {replace.length === 1 ? ' it' : ' them'}.
                <div className="actions">
                  <button id="js-overwrite-yes" type="button" onClick={() => void submit(true)}>
                    Replace and submit
                  </button>
                  <button id="js-overwrite-no" type="button" className="secondary" onClick={() => setReplace(null)}>
                    Cancel
                  </button>
                </div>
              </div>
            )}
            {problem && (
              <p className="notice bad" id="js-error" role="alert">
                {problem}
              </p>
            )}
            <Disclosure summary="JobSpec JSON" aside="exactly what is sent" id="js-preview-box">
              <pre id="js-preview">{`POST /api/v2/compute/job/${res?.id ?? ''}${test ? `\n${testJobHeader}: 1` : ''}\n\n${JSON.stringify(spec, null, 2)}`}</pre>
            </Disclosure>
          </form>
          {fsRes && (
            <DirectoryPicker
              open={picking}
              fs={fsRes.id}
              root={fsRes.root ?? ''}
              rootLabel={fsRes.name}
              user={session.user}
              start={form.directory || undefined}
              onPick={(d) => setForm((f) => ({ ...f, directory: d }))}
              onClose={() => setPicking(false)}
            />
          )}
        </>
      )}
    </section>
  );
}

'use client';

import type { ReactNode } from 'react';

import { fmtDuration } from '@/lib/api';
import { fmtBytes } from '@/lib/facility';

// A JobSpec as labelled fields: arguments and environment as lists, sizes
// and durations in words. Fields it does not know are shown as JSON.

type Obj = Record<string, unknown>;

const isObj = (v: unknown): v is Obj => typeof v === 'object' && v !== null && !Array.isArray(v);

function json(v: unknown): ReactNode {
  return <code>{JSON.stringify(v)}</code>;
}

function value(v: unknown): ReactNode {
  if (typeof v === 'string') return <span className="mono">{v}</span>;
  if (typeof v === 'number' || typeof v === 'boolean') return String(v);
  return json(v);
}

const known: Record<string, string> = {
  name: 'Name',
  executable: 'Executable',
  arguments: 'Arguments',
  directory: 'Directory',
  environment: 'Environment',
  inherit_environment: 'Inherit environment',
  stdin_path: 'Standard input',
  stdout_path: 'Standard output',
  stderr_path: 'Standard error',
  container: 'Container',
  pre_launch: 'Before launch',
  post_launch: 'After launch',
  launcher: 'Launcher',
};

const resourceLabels: Record<string, string> = {
  node_count: 'Nodes',
  process_count: 'Processes',
  processes_per_node: 'Processes per node',
  cpu_cores_per_process: 'Cores per process',
  gpu_cores_per_process: 'GPUs per process',
  exclusive_node_use: 'Exclusive nodes',
  memory: 'Memory',
};

const attributeLabels: Record<string, string> = {
  duration: 'Duration',
  queue_name: 'Queue',
  account: 'Project',
  reservation_id: 'Reservation',
};

export function JobSpecView({ spec, id }: { spec: unknown; id?: string }) {
  if (!isObj(spec)) return <p className="empty">No job specification.</p>;
  const rows: [string, ReactNode][] = [];
  const add = (label: string, v: ReactNode) => rows.push([label, v]);
  for (const k of ['name', 'executable']) if (spec[k] !== undefined) add(known[k], value(spec[k]));
  if (Array.isArray(spec.arguments)) {
    add(
      'Arguments',
      spec.arguments.length === 0 ? (
        <span className="muted">none</span>
      ) : (
        <ol className="args">
          {spec.arguments.map((a, i) => (
            <li key={i} className="mono">
              {String(a)}
            </li>
          ))}
        </ol>
      ),
    );
  }
  if (spec.directory !== undefined) add('Directory', value(spec.directory));
  if (isObj(spec.environment)) {
    const env = Object.entries(spec.environment);
    add(
      'Environment',
      env.length === 0 ? (
        <span className="muted">none</span>
      ) : (
        <ul className="env">
          {env.map(([k, v]) => (
            <li key={k} className="mono">
              <strong>{k}</strong>={String(v)}
            </li>
          ))}
        </ul>
      ),
    );
  }
  for (const k of ['inherit_environment', 'stdin_path', 'stdout_path', 'stderr_path', 'container', 'pre_launch', 'post_launch', 'launcher'])
    if (spec[k] !== undefined && spec[k] !== null) add(known[k], value(spec[k]));
  if (isObj(spec.resources)) {
    for (const [k, v] of Object.entries(spec.resources)) {
      if (v === undefined || v === null) continue;
      add(resourceLabels[k] ?? k, k === 'memory' && typeof v === 'number' ? fmtBytes(v) : value(v));
    }
  }
  if (isObj(spec.attributes)) {
    for (const [k, v] of Object.entries(spec.attributes)) {
      if (v === undefined || v === null) continue;
      if (k === 'custom_attributes' && isObj(v)) {
        for (const [ck, cv] of Object.entries(v)) add(ck, value(cv));
        continue;
      }
      add(attributeLabels[k] ?? k, k === 'duration' && typeof v === 'number' ? `${fmtDuration(v)} (${v} s)` : value(v));
    }
  }
  for (const [k, v] of Object.entries(spec)) {
    if (k in known || k === 'resources' || k === 'attributes' || v === undefined || v === null) continue;
    add(k, value(v));
  }
  return (
    <dl className="facts" id={id}>
      {rows.map(([label, v], i) => (
        <div key={i} className="contents" data-field={label}>
          <dt>{label}</dt>
          <dd>{v}</dd>
        </div>
      ))}
    </dl>
  );
}

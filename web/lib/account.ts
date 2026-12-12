'use client';

import { useEffect, useState } from 'react';

import { apiJSON } from '@/lib/token';

// The user's projects and allocations, from the API's account endpoints.

interface Entry {
  allocation?: number;
  usage?: number;
  unit?: string;
  attributes?: Record<string, unknown> | null;
}

interface ProjectAllocation {
  id: string;
  entries?: Entry[];
}

interface UserAllocation {
  id: string;
  user_id?: string;
  entries?: Entry[];
}

/** One allocation of one project, with the user's own usage of it. */
export interface Allocation {
  project: string;
  id: string;
  unit: string;
  allocation?: number;
  usage?: number;
  remaining?: number;
  reserved?: number;
  runningJobs?: number;
  /** The user's own usage of the project's allocation. */
  mine?: number;
  asOf?: string;
}

export interface Accounts {
  projects: string[];
  allocations: Allocation[];
  /** Something could not be read; what was read is still given. */
  problem?: string;
}

const num = (v: unknown) => (typeof v === 'number' && Number.isFinite(v) ? v : undefined);

/** "node-hours" for urn:doe-iri:allocation:compute:node-hours. */
export function unitName(u: string): string {
  return u.split(':').pop() || u;
}

/** The user's projects and their allocations; null until read. */
export function useAccounts(enabled: boolean): Accounts | null {
  const [v, setV] = useState<Accounts | null>(null);
  useEffect(() => {
    if (!enabled) return;
    let live = true;
    (async () => {
      const p = await apiJSON<{ id: string }[]>('/api/v2/account/projects');
      if (!p.ok) {
        if (live) setV({ projects: [], allocations: [], problem: p.problem });
        return;
      }
      const projects = (p.data ?? []).map((x) => x.id);
      const allocations: Allocation[] = [];
      let problem: string | undefined;
      await Promise.all(
        projects.map(async (project) => {
          const base = `/api/v2/account/projects/${encodeURIComponent(project)}/project_allocations`;
          const pa = await apiJSON<ProjectAllocation[]>(base);
          if (!pa.ok) {
            problem = pa.problem;
            return;
          }
          for (const a of pa.data ?? []) {
            const ua = await apiJSON<UserAllocation[]>(`${base}/${encodeURIComponent(a.id)}/user_allocations`);
            for (const e of a.entries ?? []) {
              const at = e.attributes ?? {};
              const mine = ua.ok ? (ua.data ?? []).flatMap((u) => u.entries ?? []).find((x) => x.unit === e.unit) : undefined;
              allocations.push({
                project,
                id: a.id,
                unit: e.unit ?? '',
                allocation: num(e.allocation),
                usage: num(e.usage),
                remaining: num(at.remaining) ?? (num(e.allocation) !== undefined && num(e.usage) !== undefined ? e.allocation! - e.usage! : undefined),
                reserved: num(at.reserved),
                runningJobs: num(at.running_jobs),
                mine: num(mine?.usage),
                asOf: typeof at.as_of === 'string' ? at.as_of : undefined,
              });
            }
          }
        }),
      );
      allocations.sort((a, b) => a.project.localeCompare(b.project) || a.unit.localeCompare(b.unit));
      if (live) setV({ projects, allocations, problem });
    })();
    return () => {
      live = false;
    };
  }, [enabled]);
  return v;
}

/** A number of allocation units, to at most 3 significant decimals. */
export function fmtUnits(n?: number): string {
  if (n === undefined) return '—';
  if (Math.abs(n) >= 100) return n.toLocaleString(undefined, { maximumFractionDigits: 1 });
  return Number(n.toPrecision(3)).toLocaleString(undefined, { maximumFractionDigits: 3 });
}

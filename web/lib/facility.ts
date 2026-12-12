'use client';

import { useEffect, useState } from 'react';

import { useJSON } from '@/lib/api';
import { apiJSON } from '@/lib/token';

export interface Resource {
  id: string;
  name: string;
  kind: string;
  multinode: boolean;
}

export interface Limits {
  upload: number;
  download: number;
  view: number;
}

export interface FacilityInfo {
  facility: string;
  openapi: string;
  provider: string;
  resources: Resource[];
  limits: Limits;
}

/** The deployment's name, resources and limits. */
export function useFacility() {
  return useJSON<FacilityInfo>('/web/api/info');
}

/** The user's directory on a filesystem resource, from the API. */
export async function homeOf(fs: string): Promise<string> {
  const a = await apiJSON<{ path: string }[]>(`/api/v2/storage/locations/${encodeURIComponent(fs)}`);
  return a.data?.[0]?.path ?? '';
}

/** The user's projects (ids), from the API; [] where the deployment has none. */
export function useProjects(enabled: boolean): string[] {
  const [p, setP] = useState<string[]>([]);
  useEffect(() => {
    if (!enabled) return;
    let live = true;
    apiJSON<{ id: string }[]>('/api/v2/account/projects').then((a) => live && setP((a.data ?? []).map((x) => x.id)));
    return () => {
      live = false;
    };
  }, [enabled]);
  return p;
}

/** The user's home on the first filesystem resource. */
export function useHome(resources: Resource[] | undefined, enabled: boolean): string {
  const [h, setH] = useState('');
  const fs = resources?.find((r) => r.kind === 'filesystem')?.id;
  useEffect(() => {
    if (!enabled || !fs) return;
    let live = true;
    homeOf(fs).then((x) => live && setH(x));
    return () => {
      live = false;
    };
  }, [fs, enabled]);
  return h;
}

export function fmtBytes(n: number): string {
  if (!n) return 'no limit';
  const u = ['bytes', 'KiB', 'MiB', 'GiB', 'TiB'];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < u.length - 1) {
    v /= 1024;
    i++;
  }
  return `${i ? v.toFixed(v < 10 ? 1 : 0) : v} ${u[i]}`;
}

'use client';

// The admin operations, as the API serves them (internal/admin's
// Operations registry; TestAdminSymmetry in cmd/htcondor-iri checks that
// this list matches it). Every control that runs one carries
// data-admin-op="<name>".

import { apiJSON, jsonBody, type Answer } from '@/lib/token';

export interface AdminOp {
  name: string;
  method: 'GET' | 'PUT' | 'POST' | 'PATCH' | 'DELETE';
  path: string;
}

export const adminOps = {
  setMode: { name: 'mode.set', method: 'PUT', path: '/api/v2/x-htcondor/admin/mode' },
  openIncident: { name: 'incident.open', method: 'POST', path: '/api/v2/x-htcondor/admin/incidents' },
  updateIncident: { name: 'incident.update', method: 'PATCH', path: '/api/v2/x-htcondor/admin/incidents/{incident_id}' },
  resolveIncident: { name: 'incident.resolve', method: 'POST', path: '/api/v2/x-htcondor/admin/incidents/{incident_id}/resolve' },
  addEvent: { name: 'event.add', method: 'POST', path: '/api/v2/x-htcondor/admin/events' },
  setResourceStatus: { name: 'resource-status.set', method: 'PUT', path: '/api/v2/x-htcondor/admin/resources/{resource_id}/status' },
  clearResourceStatus: { name: 'resource-status.clear', method: 'DELETE', path: '/api/v2/x-htcondor/admin/resources/{resource_id}/status' },
  linkIdentity: { name: 'identity.link', method: 'POST', path: '/api/v2/x-htcondor/admin/identities' },
  unlinkIdentity: { name: 'identity.unlink', method: 'DELETE', path: '/api/v2/x-htcondor/admin/identities/{link_id}' },
} as const satisfies Record<string, AdminOp>;

/** The administrators' list of identity links (?user=&issuer=). */
export const identitiesPath = '/api/v2/x-htcondor/admin/identities';

/** The public read of the mode and the resource status overrides. */
export const servicePath = '/api/v2/x-htcondor/service';

/** Runs op with the session token; params fill the path's {names}. */
export function runAdminOp<T>(op: AdminOp, params: Record<string, string>, body?: unknown): Promise<Answer<T>> {
  const path = op.path.replace(/\{([a-z_]+)\}/g, (_, k: string) => encodeURIComponent(params[k] ?? ''));
  const init = body === undefined ? { method: op.method } : jsonBody(op.method, body);
  return apiJSON<T>(path, init);
}

export interface ServiceOverride {
  resource_id: string;
  resource_name: string;
  status: string;
  reason: string;
  since: string;
}

export interface ServiceState {
  mode: 'normal' | 'read-only' | 'maintenance';
  message: string;
  until: string | null;
  since: string | null;
  incident_id?: string;
  resource_status_overrides: ServiceOverride[];
}

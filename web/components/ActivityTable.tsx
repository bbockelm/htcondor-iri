'use client';

import Link from 'next/link';

import { fmtTime, type Row } from '@/lib/api';

export function StateBadge({ state }: { state: string }) {
  return <span className={`state state-${state}`}>{state}</span>;
}

/** IRI jobs and filesystem tasks, newest first. */
export function ActivityTable({
  rows,
  showOwner,
  details,
  id,
}: {
  rows: Row[];
  showOwner?: boolean;
  details?: boolean;
  id?: string;
}) {
  if (rows.length === 0)
    return (
      <p className="empty" id={id}>
        None.
      </p>
    );
  return (
    <table className="activity" id={id}>
      <thead>
        <tr>
          <th>Kind</th>
          <th>ID</th>
          {showOwner && <th>User</th>}
          <th>What</th>
          <th>State</th>
          <th>Exit</th>
          <th>Submitted</th>
          <th>Started</th>
          <th>Finished</th>
          <th>Details</th>
        </tr>
      </thead>
      <tbody>
        {rows.map((r) => (
          <tr key={r.kind + r.id} data-kind={r.kind} data-owner={r.owner}>
            <td>{r.kind}</td>
            <td className="mono">
              {details ? (
                <Link href={`/activity/${r.kind}/${encodeURIComponent(r.id)}`}>{shortID(r)}</Link>
              ) : (
                shortID(r)
              )}
            </td>
            {showOwner && <td>{r.owner}</td>}
            <td>
              {r.kind === 'task' ? (
                <>
                  <code>{r.operation}</code> {r.path && <span className="mono">{r.path}</span>}
                  {r.resource && <span className="muted"> on {r.resource}</span>}
                  {r.test && (
                    <span className="state test-mark" title="A test job submitted from the web interface">
                      test
                    </span>
                  )}
                </>
              ) : (
                <>
                  {r.name || <span className="muted">(no name)</span>}
                  {r.resource && <span className="muted"> on {r.resource}</span>}
                  {r.test && (
                    <span className="state test-mark" title="A test job submitted from the web interface">
                      test
                    </span>
                  )}
                </>
              )}
            </td>
            <td>
              <StateBadge state={r.state} />
            </td>
            <td>{r.exit_code ?? ''}</td>
            <td>{fmtTime(r.submitted)}</td>
            <td>{fmtTime(r.started)}</td>
            <td>{fmtTime(r.finished)}</td>
            <td className="details">{r.kind === 'task' ? r.result : r.message}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

/** A task id without its random suffix, for display. */
export function shortID(r: Row): string {
  return r.kind === 'task' ? r.id.split('-')[0] : r.id;
}

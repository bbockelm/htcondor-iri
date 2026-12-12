'use client';

import Link from 'next/link';
import { useMemo } from 'react';

import { DataTable, type Column } from '@/components/DataTable';
import { fmtShort, fmtTime, type Row } from '@/lib/api';

export function StateBadge({ state }: { state: string }) {
  return <span className={`state state-${state}`}>{state}</span>;
}

/** A task id without its random suffix, for display. */
export function shortID(r: Row): string {
  return r.kind === 'task' ? r.id.split('-')[0] : r.id;
}

function what(r: Row): string {
  return r.kind === 'task' ? `${r.operation ?? ''} ${r.path ?? ''}` : r.name || '';
}

function When({ t }: { t?: number }) {
  if (!t) return null;
  return (
    <span className="num nowrap" title={fmtTime(t)}>
      {fmtShort(t)}
    </span>
  );
}

/**
 * IRI jobs and filesystem tasks, newest first, sortable by any column and
 * narrowed by filter.
 */
export function ActivityTable({
  rows,
  showOwner,
  details,
  id,
  filter,
  empty,
  queue,
}: {
  rows: Row[];
  /** Rows in the queue: no Finished column. */
  queue?: boolean;
  showOwner?: boolean;
  details?: boolean;
  id?: string;
  filter?: string;
  empty?: string;
}) {
  const columns = useMemo(() => {
    const cols: Column<Row>[] = [
      {
        key: 'id',
        label: 'ID',
        width: '6rem',
        sort: (r) => r.id,
        text: (r) => r.id,
        render: (r) => (
          <span className="mono">
            {details ? <Link href={`/activity/${r.kind}/${encodeURIComponent(r.id)}`}>{shortID(r)}</Link> : shortID(r)}
          </span>
        ),
      },
    ];
    if (showOwner) {
      cols.push({ key: 'kind', label: 'Kind', width: '4.5rem', sort: (r) => r.kind, render: (r) => r.kind });
      cols.push({ key: 'owner', label: 'User', width: '7rem', sort: (r) => r.owner, render: (r) => r.owner });
    }
    cols.push(
      {
        key: 'what',
        label: 'What',
        sort: what,
        text: (r) => `${what(r)} ${r.resource ?? ''} ${r.test ? 'test' : ''}`,
        render: (r) => (
          <>
            {r.kind === 'task' ? (
              <>
                <code>{r.operation}</code>{' '}
                {r.path && (
                  <span className="mono path-tail" title={r.path}>
                    <bdi>{r.path}</bdi>
                  </span>
                )}
              </>
            ) : (
              r.name || <span className="muted">(no name)</span>
            )}
            {r.resource && <span className="muted"> on {r.resource}</span>}
            {r.test && (
              <span className="state test-mark" title="A test job submitted from the web interface">
                test
              </span>
            )}
          </>
        ),
      },
      {
        key: 'state',
        label: 'State',
        width: '7.5rem',
        sort: (r) => r.state,
        render: (r) => <StateBadge state={r.state} />,
      },
      { key: 'exit', label: 'Exit', width: '4rem', wideOnly: true, sort: (r) => r.exit_code, render: (r) => <span className="num">{r.exit_code ?? ''}</span> },
      { key: 'submitted', label: 'Submitted', width: '7.5rem', wideOnly: !queue, sort: (r) => r.submitted, text: (r) => fmtShort(r.submitted), render: (r) => <When t={r.submitted} /> },
      ...(showOwner
        ? []
        : [
            {
              key: 'started',
              label: 'Started',
              width: '7.5rem',
              wideOnly: true,
              sort: (r: Row) => r.started,
              text: (r: Row) => fmtShort(r.started),
              render: (r: Row) => <When t={r.started} />,
            },
          ]),
      ...(queue
        ? []
        : [
            {
              key: 'finished',
              label: 'Finished',
              width: '7.5rem',
              sort: (r: Row) => r.finished,
              text: (r: Row) => fmtShort(r.finished),
              render: (r: Row) => (r.leaving ? <span className="muted small-text">leaving the queue</span> : <When t={r.finished} />),
            },
          ]),
      {
        key: 'details',
        label: 'Details',
        width: showOwner ? '16%' : '22%',
        wideOnly: true,
        sort: (r) => (r.kind === 'task' ? r.result : r.message),
        className: 'details',
        render: (r) => (r.kind === 'task' ? r.result : r.message),
      },
    );
    return cols;
  }, [showOwner, details, queue]);
  return (
    <DataTable
      id={id}
      rows={rows}
      columns={columns}
      rowKey={(r) => r.kind + ' ' + r.id}
      rowAttrs={(r) => ({ 'data-kind': r.kind, 'data-owner': r.owner, 'data-id': r.id })}
      filter={filter}
      empty={empty ?? 'None.'}
      scroll={rows.length > 12}
    />
  );
}

'use client';

import { memo, useMemo, useState, type ReactNode } from 'react';

// A table with sortable columns and a text filter. Rows are keyed and
// memoized, and the columns have fixed widths: a live update re-renders
// only the rows that changed, and the columns do not move.

export type SortValue = string | number | undefined | null;

export interface Column<T> {
  key: string;
  label: string;
  /** A CSS width for the column (e.g. '7rem', '20%'); the rest share what is left. */
  width?: string;
  /** The value the column sorts by; a column without one does not sort. */
  sort?: (row: T) => SortValue;
  /** The text the filter matches; defaults to the sort value. */
  text?: (row: T) => string;
  render: (row: T) => ReactNode;
  className?: string;
  /** Hidden on narrow screens. */
  wideOnly?: boolean;
}

export interface Sort {
  key: string;
  dir: 'asc' | 'desc';
}

/** Missing values sort last in either direction. */
export function compareValues(a: SortValue, b: SortValue, dir: 'asc' | 'desc'): number {
  const am = a === undefined || a === null || a === '';
  const bm = b === undefined || b === null || b === '';
  if (am || bm) return am && bm ? 0 : am ? 1 : -1;
  const f = dir === 'asc' ? 1 : -1;
  if (typeof a === 'number' && typeof b === 'number') return (a - b) * f;
  return String(a).localeCompare(String(b), undefined, { numeric: true }) * f;
}

/** Whether row matches the filter text: every word in some column's text. */
export function matches<T>(row: T, columns: Column<T>[], filter: string): boolean {
  const words = filter.toLowerCase().split(/\s+/).filter(Boolean);
  if (words.length === 0) return true;
  const hay = columns
    .map((c) => (c.text ? c.text(row) : c.sort ? String(c.sort(row) ?? '') : ''))
    .join('\u0000')
    .toLowerCase();
  return words.every((w) => hay.includes(w));
}

interface RowProps<T> {
  row: T;
  columns: Column<T>[];
  attrs?: Record<string, string | undefined>;
  selected?: boolean;
  onClick?: (row: T) => void;
}

function RowView<T>({ row, columns, attrs, selected, onClick }: RowProps<T>) {
  return (
    <tr
      {...attrs}
      className={[selected ? 'selected' : '', onClick ? 'clickable' : ''].filter(Boolean).join(' ') || undefined}
      onClick={onClick ? () => onClick(row) : undefined}
    >
      {columns.map((c) => (
        <td key={c.key} className={[c.className, c.wideOnly ? 'wide-only' : ''].filter(Boolean).join(' ') || undefined}>
          {c.render(row)}
        </td>
      ))}
    </tr>
  );
}

// A row re-renders when its row object, its selection or the columns change.
const MemoRow = memo(RowView, (a, b) => a.row === b.row && a.selected === b.selected && a.columns === b.columns && a.onClick === b.onClick) as typeof RowView;

export function DataTable<T>({
  id,
  rows,
  columns,
  rowKey,
  rowAttrs,
  filter = '',
  initialSort,
  empty = 'None.',
  selected,
  onRowClick,
  scroll,
}: {
  id?: string;
  rows: T[];
  /** Keep the array stable across renders (useMemo): rows are memoized against it. */
  columns: Column<T>[];
  rowKey: (row: T) => string;
  rowAttrs?: (row: T) => Record<string, string | undefined>;
  filter?: string;
  initialSort?: Sort;
  empty?: ReactNode;
  selected?: string;
  onRowClick?: (row: T) => void;
  scroll?: boolean;
}) {
  const [sort, setSort] = useState<Sort | undefined>(initialSort);
  const shown = useMemo(() => {
    const out = rows.filter((r) => matches(r, columns, filter));
    const col = sort && columns.find((c) => c.key === sort.key);
    if (col?.sort) {
      const by = col.sort;
      // A stable sort: rows with equal values keep their given order.
      out.sort((a, b) => compareValues(by(a), by(b), sort!.dir));
    }
    return out;
  }, [rows, columns, filter, sort]);

  if (rows.length === 0)
    return (
      <div className="table-wrap" id={id} data-rows={0}>
        <p className="table-empty">{empty}</p>
      </div>
    );
  return (
    <div className={'table-wrap' + (scroll ? ' scroll' : '')} id={id} data-rows={shown.length}>
      <table className="fixed">
        <colgroup>
          {columns.map((c) => (
            <col key={c.key} className={c.wideOnly ? 'wide-only' : undefined} style={c.width ? { width: c.width } : undefined} />
          ))}
        </colgroup>
        <thead>
          <tr>
            {columns.map((c) => {
              const active = sort?.key === c.key;
              return (
                <th
                  key={c.key}
                  className={c.wideOnly ? 'wide-only' : undefined}
                  aria-sort={c.sort ? (active ? (sort!.dir === 'asc' ? 'ascending' : 'descending') : 'none') : undefined}
                  data-col={c.key}
                >
                  {c.sort ? (
                    <button
                      type="button"
                      className="sort"
                      onClick={() => setSort({ key: c.key, dir: active && sort!.dir === 'asc' ? 'desc' : 'asc' })}
                    >
                      {c.label}
                      <span className="arrow" aria-hidden="true">
                        {active && sort!.dir === 'desc' ? '▾' : '▴'}
                      </span>
                    </button>
                  ) : (
                    c.label
                  )}
                </th>
              );
            })}
          </tr>
        </thead>
        <tbody>
          {shown.map((r) => {
            const k = rowKey(r);
            return <MemoRow key={k} row={r} columns={columns} attrs={rowAttrs?.(r)} selected={selected === k} onClick={onRowClick} />;
          })}
        </tbody>
      </table>
      {shown.length === 0 && <p className="table-empty">No rows match the filter.</p>}
    </div>
  );
}

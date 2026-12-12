'use client';

import { useCallback, useEffect, useMemo, useRef, useState } from 'react';

import { getJSON, HTTPError, type ActivityResponse, type Loadable, type Row } from '@/lib/api';

// Live updates: the server-sent event stream of /web/api/events, fed by
// htcondordb's watch. A `reset` (and the hook's own every few minutes,
// and on coming back to a hidden tab) means "re-query the full list".

export interface LiveEvent {
  type: 'row' | 'gone' | 'reset';
  row?: Row;
  kind?: string;
  id?: string;
  /** A gone task that was deleted: no history record follows. */
  deleted?: boolean;
}

/** How often the pages re-query everything, whatever the stream says. */
export const requeryEvery = 3 * 60_000;

/**
 * Calls onEvent for each event of the stream while the tab is visible.
 * The stream is closed while the tab is hidden; coming back, and every
 * requeryEvery, onEvent gets a reset.
 */
export function useEvents(onEvent: (e: LiveEvent) => void, enabled: boolean, scopeAll = false): boolean {
  const cb = useRef(onEvent);
  cb.current = onEvent;
  const [connected, setConnected] = useState(false);
  useEffect(() => {
    if (!enabled) return;
    let es: EventSource | null = null;
    let retry: ReturnType<typeof setTimeout> | undefined;
    const open = () => {
      if (es) return;
      es = new EventSource('/web/api/events' + (scopeAll ? '?scope=all' : ''));
      // Each (re)connection may follow missed changes: re-query.
      let opened = false;
      es.onopen = () => {
        setConnected(true);
        if (opened) cb.current({ type: 'reset' });
        opened = true;
      };
      es.onerror = () => {
        setConnected(es?.readyState === EventSource.OPEN);
        // The browser gives up on an answer that is not a stream (a
        // server restarting answers 502 or 503): try again shortly.
        if (es?.readyState === EventSource.CLOSED) {
          es = null;
          clearTimeout(retry);
          retry = setTimeout(() => {
            if (!document.hidden) {
              open();
              cb.current({ type: 'reset' });
            }
          }, 5_000);
        }
      };
      for (const t of ['row', 'gone', 'reset'] as const) {
        es.addEventListener(t, (m) => {
          try {
            cb.current({ ...(JSON.parse((m as MessageEvent).data) as LiveEvent), type: t });
          } catch {
            // not ours
          }
        });
      }
    };
    const close = () => {
      clearTimeout(retry);
      es?.close();
      es = null;
      setConnected(false);
    };
    const onVisibility = () => {
      if (document.hidden) close();
      else {
        open();
        cb.current({ type: 'reset' });
      }
    };
    if (!document.hidden) open();
    document.addEventListener('visibilitychange', onVisibility);
    const timer = setInterval(() => {
      if (!document.hidden) cb.current({ type: 'reset' });
    }, requeryEvery);
    return () => {
      document.removeEventListener('visibilitychange', onVisibility);
      clearInterval(timer);
      close();
    };
  }, [enabled, scopeAll]);
  return connected;
}

/**
 * What the stream said of one job or task since the list was read.
 *
 * The queue and history are two watches, so their events for one job
 * arrive in either order: its history record may come before the queue's
 * last update or its removal. A history row is the final word; nothing
 * from the queue replaces it.
 */
export interface Change {
  /** The newest row the stream sent. */
  row?: Row;
  /** Left the queue; its history record has not arrived. */
  left?: boolean;
  /** A deleted task: shown nowhere. */
  deleted?: boolean;
  /** The event's order, to tell changes a re-query has seen from newer ones. */
  seq: number;
  /** When it was recorded (ms), to give up waiting for a history record. */
  at: number;
}

export type Overlay = Map<string, Change>;

const keyOf = (r: { kind?: string; id?: string }) => `${r.kind} ${r.id}`;
const final = (r?: Row) => !!r && !r.in_queue;

/** Records e in overlay; true when what the page shows may have changed. */
export function recordEvent(overlay: Overlay, e: LiveEvent, seq: number, now = Date.now()): boolean {
  if (e.type === 'row' && e.row) {
    const k = keyOf(e.row);
    const prev = overlay.get(k);
    if (prev?.deleted) return false;
    if (final(prev?.row) && e.row.in_queue) return false;
    if (prev?.row && !prev.left && JSON.stringify(prev.row) === JSON.stringify(e.row)) return false;
    // A queue update after the job left the queue does not bring it back.
    const left = !!prev?.left && e.row.in_queue;
    overlay.set(k, { row: e.row, left, seq, at: now });
    return true;
  }
  if (e.type === 'gone') {
    const k = keyOf(e);
    const prev = overlay.get(k);
    if (e.deleted) {
      overlay.set(k, { deleted: true, seq, at: now });
      return true;
    }
    if (final(prev?.row) || prev?.left) return false;
    overlay.set(k, { row: prev?.row, left: true, seq, at: now });
    return true;
  }
  return false;
}

// The row shown for a job that left the queue: its last known state, in
// history, marked until its record arrives. Cached so the same row stays
// the same object and its table row is not drawn again.
const leavingRows = new WeakMap<Row, Row>();
function leaving(r: Row): Row {
  let v = leavingRows.get(r);
  if (!v) {
    v = { ...r, in_queue: false, leaving: true, finished: r.finished || r.updated };
    leavingRows.set(r, v);
  }
  return v;
}

/** The rows with the live changes applied, newest first. */
export function applyEvents(base: Row[], overlay: Overlay): Row[] {
  const seen = new Set<string>();
  const out: Row[] = [];
  for (const r of base) {
    const k = keyOf(r);
    seen.add(k);
    const c = overlay.get(k);
    if (!c) out.push(r);
    else if (c.deleted) continue;
    else if (final(c.row)) out.push(c.row!);
    else if (final(r)) out.push(r);
    else if (c.left) out.push(leaving(c.row ?? r));
    else out.push(c.row ?? r);
  }
  for (const [k, c] of overlay) {
    if (seen.has(k) || c.deleted || !c.row) continue;
    out.push(c.left && !final(c.row) ? leaving(c.row) : c.row);
  }
  return out.sort((a, b) => (b.submitted ?? 0) - (a.submitted ?? 0) || b.id.localeCompare(a.id));
}

/** How long a job that left the queue waits for its history record before a re-query may drop it. */
export const leftWait = 10 * 60_000;

/**
 * Drops the changes a re-query started after event `upTo` has seen. A job
 * that left the queue stays until the re-query has its history record.
 */
export function pruneOverlay(overlay: Overlay, upTo: number, rows: Row[], now = Date.now()) {
  const byKey = new Map(rows.map((r) => [keyOf(r), r]));
  for (const [k, c] of overlay) {
    if (c.seq > upTo) continue;
    if (c.left && !final(c.row) && !final(byKey.get(k)) && now - c.at < leftWait) continue;
    overlay.delete(k);
  }
}

/**
 * The activity list at path with the live stream applied: rows update in
 * place, a job that leaves the queue moves to history at once, and the
 * list is read again on a reset, every few minutes, and a few seconds
 * after a job leaves the queue.
 */
export function useLiveActivity(
  path: string | null,
  enabled: boolean,
  scopeAll = false,
): { list: Loadable<ActivityResponse>; rows: Row[]; live: boolean } {
  const [list, setList] = useState<Loadable<ActivityResponse>>({ state: 'loading' });
  const overlay = useRef<Overlay>(new Map());
  const seq = useRef(0);
  const reads = useRef({ started: 0, applied: 0 });
  const [tick, setTick] = useState(0);
  const flush = useRef<ReturnType<typeof setTimeout> | null>(null);
  const later = useRef<ReturnType<typeof setTimeout> | null>(null);

  const read = useCallback(() => {
    if (!path) return;
    const n = ++reads.current.started;
    const upTo = seq.current;
    getJSON<ActivityResponse>(path).then(
      (data) => {
        // An older read answering after a newer one changes nothing.
        if (n < reads.current.applied) return;
        reads.current.applied = n;
        pruneOverlay(overlay.current, upTo, data.rows);
        setList({ state: 'ok', data });
      },
      (e: unknown) => {
        if (n < reads.current.applied) return;
        const error = e instanceof HTTPError ? e : new HTTPError(0, String(e));
        // A failed re-read keeps what is shown.
        setList((prev) => (prev.state === 'ok' && error.status !== 401 ? prev : { state: 'error', error }));
      },
    );
  }, [path]);

  useEffect(() => {
    read();
    return () => {
      clearTimeout(flush.current ?? undefined);
      clearTimeout(later.current ?? undefined);
    };
  }, [read]);

  const live = useEvents(
    (e) => {
      if (e.type === 'reset') {
        read();
        return;
      }
      if (!recordEvent(overlay.current, e, ++seq.current)) return;
      // Events come in bursts: draw once for each.
      if (!flush.current)
        flush.current = setTimeout(() => {
          flush.current = null;
          setTick((t) => t + 1);
        }, 100);
      // Read the list again shortly after a job leaves the queue, in case
      // its history record does not come through the stream.
      if (e.type === 'gone' && !e.deleted) {
        clearTimeout(later.current ?? undefined);
        later.current = setTimeout(() => {
          later.current = null;
          read();
        }, 8_000);
      }
    },
    enabled && !!path,
    scopeAll,
  );

  const rows = useMemo(
    () => (list.state === 'ok' ? applyEvents(list.data.rows, overlay.current) : []),
    // tick: the overlay changed.
    [list, tick],
  );
  return { list, rows, live };
}

'use client';

import { useEffect, useRef, useState } from 'react';

import type { Row } from '@/lib/api';

// Live updates: the server-sent event stream of /web/api/events, fed by
// htcondordb's watch. A `reset` (and the hook's own every few minutes,
// and on coming back to a hidden tab) means "re-query the full list".

export interface LiveEvent {
  type: 'row' | 'gone' | 'reset';
  row?: Row;
  kind?: string;
  id?: string;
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

/** The rows with the live events applied: newer rows replace, gone ones leave the queue. */
export function applyEvents(base: Row[], overlay: Map<string, Row | null>): Row[] {
  const key = (r: { kind?: string; id?: string }) => `${r.kind} ${r.id}`;
  const seen = new Set<string>();
  const out: Row[] = [];
  for (const r of base) {
    const k = key(r);
    seen.add(k);
    const o = overlay.get(k);
    if (o === null) continue;
    out.push(o ?? r);
  }
  for (const [k, o] of overlay) if (o && !seen.has(k)) out.push(o);
  return out.sort((a, b) => (b.submitted ?? 0) - (a.submitted ?? 0) || b.id.localeCompare(a.id));
}

/** Records e in overlay; true when the list must be re-queried. */
export function recordEvent(overlay: Map<string, Row | null>, e: LiveEvent): boolean {
  if (e.type === 'reset') return true;
  if (e.type === 'row' && e.row) overlay.set(`${e.row.kind} ${e.row.id}`, e.row);
  if (e.type === 'gone') overlay.set(`${e.kind} ${e.id}`, null);
  return false;
}

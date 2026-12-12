'use client';

import { useCallback, useEffect, useRef, useState } from 'react';

import { homeOf } from '@/lib/facility';
import { ls, parentOf, type FileEntry } from '@/lib/fs';

// Browsing a filesystem resource: which directories may be opened, and
// the listing of the one that is open. A directory is opened only after
// its listing succeeds, so the page never shows a directory it cannot
// list.

/** Whether the user may list and enter a directory: from its permissions where they decide it. */
export type Access = 'yes' | 'no' | 'unknown';

/**
 * Access to directory entry e for user. The owner's bits decide for the
 * owner; for anyone else the other bits allow, and group bits alone leave
 * it unknown (the page does not know the user's groups).
 */
export function canEnter(e: FileEntry, user: string): Access {
  if (e.type !== 'directory') return 'no';
  const p = (e.permissions ?? '').slice(-9);
  if (p.length !== 9) return 'unknown';
  const rx = (i: number) => p[i] === 'r' && 'xst'.includes(p[i + 2]);
  if (e.user === user) return rx(0) ? 'yes' : 'no';
  if (rx(6)) return 'yes';
  return rx(3) ? 'unknown' : 'no';
}

/** Whether p is root or below it. */
export function inside(root: string, p: string): boolean {
  const r = root.replace(/\/+$/, '') || '/';
  return p === r || p.startsWith(r === '/' ? '/' : r + '/');
}

/** The directories from root down to dir, both included; [] when dir is not inside root. */
export function chain(root: string, dir: string): string[] {
  if (!inside(root, dir)) return [];
  const out = [dir];
  let p = dir;
  const r = root.replace(/\/+$/, '') || '/';
  while (p !== r) {
    p = parentOf(p);
    out.unshift(p);
  }
  return out;
}

const sortEntries = (es: FileEntry[]) =>
  [...es].sort((a, b) => (a.type === 'directory' ? 0 : 1) - (b.type === 'directory' ? 0 : 1) || a.name.localeCompare(b.name));

export interface Browser {
  /** The open directory; '' until the first listing. */
  dir: string;
  entries: FileEntry[] | null;
  home: string;
  /** What is in progress, for a status line; '' when idle. */
  status: string;
  /** Why the last open or listing failed. */
  problem: string;
  /** Directories listed successfully, and ones refused. */
  listable: Set<string>;
  refused: Set<string>;
  /** Opens path once its listing succeeds; false when it does not. */
  open: (path: string) => Promise<boolean>;
  /** Lists the open directory again. */
  refresh: () => Promise<void>;
  setProblem: (p: string) => void;
}

/**
 * Browses filesystem fs (whose root is root) as user, starting in start or
 * the user's directory there. The ancestors of the user's directory up to
 * the root are listed once, quietly, so the breadcrumbs offer only the
 * ones that can be listed.
 */
export function useBrowser(fs: string, root: string, user: string, enabled: boolean, start?: string): Browser {
  const [dir, setDir] = useState('');
  const [entries, setEntries] = useState<FileEntry[] | null>(null);
  const [home, setHome] = useState('');
  const [status, setStatus] = useState('');
  const [problem, setProblem] = useState('');
  const [listable, setListable] = useState<Set<string>>(() => new Set());
  const [refused, setRefused] = useState<Set<string>>(() => new Set());
  // The newest open wins; an older one answering later changes nothing.
  const gen = useRef(0);
  const fsRef = useRef(fs);
  fsRef.current = fs;

  const mark = (set: typeof setListable, p: string) =>
    set((s) => {
      if (s.has(p)) return s;
      const n = new Set(s);
      n.add(p);
      return n;
    });

  const open = useCallback(
    async (path: string): Promise<boolean> => {
      if (!fs || (root && !inside(root, path))) return false;
      const g = ++gen.current;
      setStatus(`Listing ${path}…`);
      try {
        const es = await ls(fs, path, (st) => g === gen.current && setStatus(`Listing ${path}: ${st}`), { dereference: true });
        if (g !== gen.current || fsRef.current !== fs) return false;
        mark(setListable, path);
        setDir(path);
        setEntries(sortEntries(es));
        setProblem('');
        setStatus('');
        return true;
      } catch (e) {
        if (g !== gen.current) return false;
        mark(setRefused, path);
        setProblem(`${path} cannot be listed: ${e instanceof Error ? e.message : String(e)}`);
        setStatus('');
        return false;
      }
    },
    [fs, root],
  );

  // Start in start, else the user's directory on the resource.
  useEffect(() => {
    if (!enabled || !fs) return;
    let live = true;
    setDir('');
    setEntries(null);
    setListable(new Set());
    setRefused(new Set());
    (async () => {
      const h = await homeOf(fs).catch(() => '');
      if (!live) return;
      setHome(h);
      const first = start && (!root || inside(root, start)) ? start : h || root;
      if (!first) {
        setProblem('This filesystem gives you no directory to start in.');
        return;
      }
      const ok = await open(first);
      if (!ok && first !== h && h) await open(h);
      // Quietly list the ancestors above the user's directory, nearest
      // first, stopping at the first that cannot be listed.
      if (!h || !root || !live) return;
      // Kept for the tab's session: each listing is a task of its own.
      const memo = `iri-browse-above:${fs}:${h}`;
      const known = sessionStorage.getItem(memo);
      if (known) {
        const { ok, no } = JSON.parse(known) as { ok: string[]; no: string[] };
        ok.forEach((a) => mark(setListable, a));
        no.forEach((a) => mark(setRefused, a));
        return;
      }
      const seen = { ok: [] as string[], no: [] as string[] };
      for (const a of chain(root, h).slice(0, -1).reverse()) {
        try {
          await ls(fs, a, undefined, { dereference: true });
          if (!live) return;
          mark(setListable, a);
          seen.ok.push(a);
        } catch {
          if (!live) return;
          mark(setRefused, a);
          seen.no.push(a);
          break;
        }
      }
      sessionStorage.setItem(memo, JSON.stringify(seen));
    })();
    return () => {
      live = false;
    };
    // start is read once, when the resource is chosen.
  }, [fs, root, enabled]);

  const refresh = useCallback(async () => {
    if (dir) await open(dir);
  }, [dir, open]);

  return { dir, entries, home, status, problem, listable, refused, open, refresh, setProblem };
}

/**
 * Whether the breadcrumb for ancestor a of the open directory may be
 * selected: it was listed, or it is the user's directory or below it
 * (the page verifies it by listing before it moves).
 */
export function crumbOpen(b: Browser, a: string): boolean {
  if (b.refused.has(a)) return false;
  if (b.listable.has(a)) return true;
  return !!b.home && inside(b.home, a);
}

/** Entries of the listing that are directories the page may open. */
export function enterable(e: FileEntry, user: string, b: Browser, dirPath: string): Access {
  if (b.refused.has(dirPath)) return 'no';
  if (b.listable.has(dirPath)) return 'yes';
  return canEnter(e, user);
}

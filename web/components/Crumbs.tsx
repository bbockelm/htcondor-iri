'use client';

import { chain, crumbOpen, inside, type Browser } from '@/lib/browse';
import type { FileEntry } from '@/lib/fs';

/**
 * The open directory's path. Each ancestor inside the filesystem's root
 * that can be listed is a button; the others are plain text.
 */
export function Crumbs({ b, root, rootLabel, id }: { b: Browser; root: string; rootLabel?: string; id?: string }) {
  if (!b.dir) return <div className="crumbs-bar" id={id} />;
  const r = root && inside(root, b.dir) ? root : '/';
  const inRoot = chain(r, b.dir);
  // The root's own path, shown whole as the first crumb.
  // The root by the filesystem's name when the open directory is inside it.
  const parts = inRoot.map((p, i) => ({ path: p, label: i === 0 ? (r === root && rootLabel ? rootLabel : p) : p.slice(p.lastIndexOf('/') + 1) }));
  return (
    <div className="crumbs-bar" id={id} data-path={b.dir}>
      {parts.map((c, i) => {
        const last = i === parts.length - 1;
        const sep = i > 0 && <span className="sep">/</span>;
        if (last)
          return (
            <span key={c.path}>
              {sep}
              <span className="here">{c.label}</span>
            </span>
          );
        return (
          <span key={c.path}>
            {sep}
            {crumbOpen(b, c.path) ? (
              <button type="button" data-crumb={c.path} title={c.path} onClick={() => void b.open(c.path)}>
                {c.label}
              </button>
            ) : (
              <span className="fixed" data-crumb-closed={c.path} title="You cannot list this directory">
                {c.label}
              </span>
            )}
          </span>
        );
      })}
    </div>
  );
}

/** An entry's icon, by type. */
export function entryIcon(e: FileEntry): string {
  if (e.type === 'directory') return '▸';
  if (e.type === 'symlink') return '↪';
  return '·';
}

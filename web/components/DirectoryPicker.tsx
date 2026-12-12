'use client';

import { useEffect, useRef } from 'react';

import { Crumbs } from '@/components/Crumbs';
import { Spinner } from '@/components/ui';
import { enterable, useBrowser } from '@/lib/browse';
import { join } from '@/lib/fs';

/**
 * A dialog that browses filesystem fs through the API and picks a
 * directory. It offers only directories the user can list.
 */
export function DirectoryPicker({
  open,
  fs,
  root,
  rootLabel,
  user,
  start,
  onPick,
  onClose,
}: {
  open: boolean;
  fs: string;
  root: string;
  rootLabel?: string;
  user: string;
  start?: string;
  onPick: (dir: string) => void;
  onClose: () => void;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  const b = useBrowser(fs, root, user, open, start);
  useEffect(() => {
    const d = ref.current;
    if (!d) return;
    if (open && !d.open) d.showModal();
    if (!open && d.open) d.close();
  }, [open]);
  const dirs = (b.entries ?? []).filter((e) => e.type === 'directory');
  return (
    <dialog ref={ref} className="modal" id="dir-picker" onClose={onClose} aria-labelledby="dir-picker-title">
      <div className="modal-head">
        <h2 id="dir-picker-title">Choose a directory</h2>
        <button type="button" className="secondary small" onClick={onClose} aria-label="Close">
          ✕
        </button>
      </div>
      <div className="modal-body">
        <Crumbs b={b} root={root} rootLabel={rootLabel} id="dir-picker-path" />
        <div className="statusline" id="dir-picker-status">
          {b.status && (
            <>
              <Spinner /> {b.status}
            </>
          )}
        </div>
        {b.problem && <p className="notice bad">{b.problem}</p>}
        {b.entries === null ? null : dirs.length === 0 ? (
          <p className="empty">No directories here.</p>
        ) : (
          <ul className="filelist" id="dir-picker-list">
            {dirs.map((e) => {
              const p = join(b.dir, e.name);
              const access = enterable(e, user, b, p);
              return (
                <li key={e.name} data-name={e.name} data-access={access}>
                  <span className="entry">
                    <span className="icon">▸</span>
                    {access === 'no' ? (
                      <span className="name closed" title="You cannot list this directory">
                        {e.name}
                      </span>
                    ) : (
                      <button type="button" className="name" onClick={() => void b.open(p)}>
                        {e.name}
                      </button>
                    )}
                  </span>
                  <span className="size">{access === 'no' ? 'no access' : ''}</span>
                </li>
              );
            })}
          </ul>
        )}
      </div>
      <div className="modal-foot">
        <span className="chosen" title={b.dir}>
          <bdi>{b.dir}</bdi>
        </span>
        <button type="button" className="secondary" onClick={onClose}>
          Cancel
        </button>
        <button
          type="button"
          id="dir-picker-choose"
          disabled={!b.dir || !!b.status}
          onClick={() => {
            onPick(b.dir);
            onClose();
          }}
        >
          Use this directory
        </button>
      </div>
    </dialog>
  );
}

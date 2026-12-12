'use client';

import { useRef, useState, type ReactNode } from 'react';

/** A file to upload, with where it goes below the target directory. */
export interface Pending {
  file: File;
  /** The relative path, directories included. */
  rel: string;
}

/** The files a drop holds, directories walked. */
export async function dropped(dt: DataTransfer): Promise<Pending[]> {
  const out: Pending[] = [];
  const walk = async (entry: FileSystemEntry, prefix: string): Promise<void> => {
    if (entry.isFile) {
      const file = await new Promise<File>((res, rej) => (entry as FileSystemFileEntry).file(res, rej));
      out.push({ file, rel: prefix + entry.name });
    } else if (entry.isDirectory) {
      const reader = (entry as FileSystemDirectoryEntry).createReader();
      for (;;) {
        const batch = await new Promise<FileSystemEntry[]>((res, rej) => reader.readEntries(res, rej));
        if (batch.length === 0) break;
        for (const e of batch) await walk(e, prefix + entry.name + '/');
      }
    }
  };
  const entries = Array.from(dt.items ?? [])
    .filter((i) => i.kind === 'file')
    .map((i) => i.webkitGetAsEntry?.() ?? null)
    .filter((e): e is FileSystemEntry => e !== null);
  if (entries.length === 0) return Array.from(dt.files).map((file) => ({ file, rel: file.name }));
  for (const e of entries) await walk(e, '');
  return out;
}

/**
 * A dashed area that takes files by drag and drop, or by a click that
 * opens the file chooser. With folders, a dropped directory is walked and
 * a second chooser picks a whole directory.
 */
export function DropZone({
  id,
  inputId,
  folderInputId,
  title,
  hint,
  disabled,
  onFiles,
}: {
  id?: string;
  inputId: string;
  /** Offer a directory chooser too, and walk dropped directories. */
  folderInputId?: string;
  title: ReactNode;
  hint?: ReactNode;
  disabled?: boolean;
  onFiles: (items: Pending[]) => void;
}) {
  const [over, setOver] = useState(false);
  const files = useRef<HTMLInputElement>(null);
  const folder = useRef<HTMLInputElement>(null);
  // dragenter and dragleave fire for every child the pointer crosses.
  const depth = useRef(0);
  const take = (items: Pending[]) => {
    if (items.length && !disabled) onFiles(items);
  };
  return (
    <div
      id={id}
      className={'dropzone' + (over ? ' over' : '')}
      role="button"
      tabIndex={0}
      aria-disabled={disabled}
      onClick={(e) => {
        const t = e.target as HTMLElement;
        if (t.closest('button') || t.tagName === 'INPUT') return;
        if (!disabled) files.current?.click();
      }}
      onKeyDown={(e) => {
        if ((e.key === 'Enter' || e.key === ' ') && !disabled) {
          e.preventDefault();
          files.current?.click();
        }
      }}
      onDragEnter={(e) => {
        e.preventDefault();
        depth.current++;
        setOver(true);
      }}
      onDragOver={(e) => {
        e.preventDefault();
        e.dataTransfer.dropEffect = disabled ? 'none' : 'copy';
      }}
      onDragLeave={() => {
        depth.current = Math.max(0, depth.current - 1);
        if (depth.current === 0) setOver(false);
      }}
      onDrop={(e) => {
        e.preventDefault();
        depth.current = 0;
        setOver(false);
        if (disabled) return;
        if (folderInputId) void dropped(e.dataTransfer).then(take);
        else take(Array.from(e.dataTransfer.files).map((file) => ({ file, rel: file.name })));
      }}
    >
      <div className="big">{over ? 'Drop to add' : title}</div>
      {hint && <div className="hint">{hint}</div>}
      {folderInputId && (
        <div className="hint">
          <button type="button" className="link" onClick={() => files.current?.click()} disabled={disabled}>
            Choose files
          </button>{' '}
          or{' '}
          <button type="button" className="link" id={folderInputId + '-button'} onClick={() => folder.current?.click()} disabled={disabled}>
            choose a folder
          </button>
        </div>
      )}
      <input
        ref={files}
        id={inputId}
        type="file"
        multiple
        onChange={(e) => {
          take(Array.from(e.target.files ?? []).map((file) => ({ file, rel: file.name })));
          e.target.value = '';
        }}
      />
      {folderInputId && (
        <input
          ref={folder}
          id={folderInputId}
          type="file"
          multiple
          {...({ webkitdirectory: '' } as Record<string, string>)}
          onChange={(e) => {
            take(Array.from(e.target.files ?? []).map((file) => ({ file, rel: file.webkitRelativePath || file.name })));
            e.target.value = '';
          }}
        />
      )}
    </div>
  );
}

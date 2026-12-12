'use client';

import { useCallback, useMemo, useState } from 'react';

import { Crumbs, entryIcon } from '@/components/Crumbs';
import { DataTable, type Column } from '@/components/DataTable';
import { DropZone, type Pending } from '@/components/DropZone';
import { PageHead, Panel, Spinner } from '@/components/ui';
import { fmtShort, loginHref, useSession } from '@/lib/api';
import { crumbOpen, enterable, inside, useBrowser, type Access } from '@/lib/browse';
import { entrySize, fmtBytes, fmtLimit, useFacility } from '@/lib/facility';
import { download, join, ls, parentOf, runOp, upload, type FileEntry } from '@/lib/fs';

interface Upload {
  rel: string;
  status: string;
  error?: boolean;
}

/** A modification time as the browser's local date and time. */
function fmtModified(s: string): string {
  const t = Date.parse(s);
  return Number.isNaN(t) ? s : fmtShort(t / 1000);
}

/** An entry's size for display: directories and links have none worth showing. */
function sizeText(e: FileEntry): string {
  if (e.type !== 'file') return '';
  const n = entrySize(e.size);
  return n === undefined ? '' : fmtBytes(n);
}

// A file browser over the API's filesystem resources, as the logged-in
// user: the directory and its listing on the left, the selected file on
// the right. Each operation is a task the page follows to its end.
export default function Files() {
  const { loading, session } = useSession();
  const info = useFacility();
  const facility = info.state === 'ok' ? info.data : null;
  const filesystems = useMemo(() => facility?.resources.filter((r) => r.kind === 'filesystem') ?? [], [facility]);
  const [fsID, setFs] = useState('');
  const current = filesystems.find((r) => r.id === fsID) ?? filesystems[0];
  const root = current?.root ?? '';
  const user = session?.user ?? '';
  const b = useBrowser(current?.id ?? '', root, user, !!session && !!current);
  const limits = facility?.limits;

  const [filter, setFilter] = useState('');
  const [selected, setSelected] = useState<string | null>(null);
  const [view, setView] = useState<{ path: string; text: string } | null>(null);
  const [busy, setBusy] = useState('');
  const [confirm, setConfirm] = useState<string | null>(null);
  const [rename, setRename] = useState<{ name: string; to: string } | null>(null);
  const [mkdirName, setMkdirName] = useState('');
  const [uploads, setUploads] = useState<Upload[]>([]);
  // Uploads waiting for a confirmation that they may replace files.
  const [replace, setReplace] = useState<{ items: Pending[]; names: string[] } | null>(null);

  const fs = current?.id ?? '';
  const dir = b.dir;
  const entry = (b.entries ?? []).find((e) => e.name === selected) ?? null;

  /** Moves into path; the selection and viewer are cleared once it is open. */
  const go = useCallback(
    async (path: string) => {
      if (await b.open(path)) {
        setSelected(null);
        setView(null);
        setFilter('');
      }
    },
    [b],
  );

  const act = useCallback(
    async (what: string, f: () => Promise<unknown>, relist = true) => {
      b.setProblem('');
      setBusy(what + '…');
      try {
        await f();
        setBusy('');
        if (relist) await b.refresh();
      } catch (e) {
        setBusy('');
        b.setProblem(`${what}: ${e instanceof Error ? e.message : String(e)}`);
      }
    },
    [b],
  );

  /** Uploads items, first asking before replacing what is already here. */
  const offer = (items: Pending[]) => {
    const here = new Map((b.entries ?? []).map((e) => [e.name, e.type]));
    const names = [
      ...new Set(
        items.flatMap((p) => {
          const top = p.rel.split('/')[0];
          if (!here.has(top)) return [];
          return [here.get(top) === 'directory' && p.rel.includes('/') ? top + '/' : top];
        }),
      ),
    ];
    if (names.length) setReplace({ items, names });
    else void sendAll(items);
  };

  const sendAll = async (items: Pending[]) => {
    if (!fs || !dir || items.length === 0) return;
    const limit = limits?.upload ?? 0;
    const target = dir;
    setUploads(
      items.map((p) => ({
        rel: p.rel,
        status: limit && p.file.size > limit ? `over the upload limit of ${fmtBytes(limit)}` : 'waiting',
        error: !!(limit && p.file.size > limit),
      })),
    );
    const update = (rel: string, u: Partial<Upload>) => setUploads((us) => us.map((x) => (x.rel === rel ? { ...x, ...u } : x)));
    // The directories they need, parents first.
    const dirs = [...new Set(items.map((p) => parentOf(join(target, p.rel))).filter((d) => d !== target))].sort((a, c) => a.length - c.length);
    for (const d of dirs) {
      try {
        await runOp(fs, 'mkdir', { path: d, parent: true });
      } catch (e) {
        b.setProblem(`mkdir ${d}: ${e instanceof Error ? e.message : String(e)}`);
      }
    }
    for (const p of items) {
      if (limit && p.file.size > limit) continue;
      try {
        await upload(
          fs,
          join(target, p.rel),
          p.file,
          (x) => update(p.rel, { status: `sending ${Math.round(x * 100)}%` }),
          (st) => update(p.rel, { status: st }),
        );
        update(p.rel, { status: 'uploaded' });
      } catch (e) {
        update(p.rel, { status: e instanceof Error ? e.message : String(e), error: true });
      }
    }
    if (b.dir === target) await b.refresh();
  };

  const access = useCallback((e: FileEntry): Access => enterable(e, user, b, join(dir, e.name)), [user, b, dir]);

  const columns = useMemo<Column<FileEntry>[]>(
    () => [
      {
        key: 'name',
        label: 'Name',
        sort: (e) => (e.type === 'directory' ? '0' : '1') + e.name.toLowerCase(),
        text: (e) => e.name,
        render: (e) => {
          const a = access(e);
          const isDir = e.type === 'directory';
          return (
            <span className="entry">
              <span className="icon" aria-hidden="true">
                {entryIcon(e)}
              </span>
              {isDir && a !== 'no' ? (
                <button
                  type="button"
                  className="name fb-open"
                  title={a === 'unknown' ? 'Your access depends on your groups; it is checked when you open it.' : undefined}
                  onClick={(ev) => {
                    ev.stopPropagation();
                    void go(join(dir, e.name));
                  }}
                >
                  {e.name}/
                </button>
              ) : (
                <span className={'name mono' + (isDir || e.type === 'symlink' ? ' closed' : '')}>
                  {e.name}
                  {isDir ? '/' : ''}
                </span>
              )}
              {isDir && a === 'no' && <span className="why">no access</span>}
              {e.type === 'symlink' && <span className="why">link outside this filesystem</span>}
            </span>
          );
        },
      },
      {
        key: 'size',
        label: 'Size',
        width: '6.5rem',
        sort: (e) => (e.type === 'file' ? entrySize(e.size) : undefined),
        text: sizeText,
        render: (e) => <span className="num nowrap">{sizeText(e)}</span>,
      },
      {
        key: 'modified',
        label: 'Modified',
        width: '9rem',
        wideOnly: true,
        sort: (e) => e.last_modified,
        text: (e) => e.last_modified,
        render: (e) => <span className="nowrap">{fmtModified(e.last_modified)}</span>,
      },
      { key: 'perm', label: 'Permissions', width: '7.5rem', wideOnly: true, sort: (e) => e.permissions, render: (e) => <span className="mono">{e.permissions}</span> },
    ],
    [access, dir, go],
  );

  if (loading) return <p className="muted">Loading…</p>;
  if (!session)
    return (
      <p>
        <a className="button" href={loginHref()}>
          Log in
        </a>{' '}
        to browse your files.
      </p>
    );
  if (info.state !== 'ok') return <p className="muted">Loading…</p>;
  if (filesystems.length === 0) return <p className="empty">This facility has no filesystem resource.</p>;

  const downloadEntry = (e: FileEntry) =>
    act(
      `Download ${e.name}`,
      async () => {
        const path = join(dir, e.name);
        if (e.type !== 'directory') {
          const n = entrySize(e.size) ?? 0;
          if (limits?.download && n > limits.download) throw new Error(`${fmtBytes(n)} is over the download limit of ${fmtBytes(limits.download)}`);
          return download(fs, path, e.name, (st) => setBusy(`Download ${e.name}: ${st}`));
        }
        // A directory: archived under a hidden name of its own beside it,
        // downloaded if it fits, and removed in any case.
        const nonce = Array.from(crypto.getRandomValues(new Uint8Array(8)), (x) => x.toString(16).padStart(2, '0')).join('');
        const archive = join(dir, `.iri-download-${nonce}.tar.gz`);
        try {
          await runOp(fs, 'compress', { path, target_path: archive }, (st) => setBusy(`Archive ${e.name}: ${st}`));
          const [a] = await ls(fs, archive);
          const n = entrySize(a.size) ?? 0;
          if (limits?.download && n > limits.download) {
            throw new Error(`its archive is ${fmtBytes(n)}, over the download limit of ${fmtBytes(limits.download)}`);
          }
          await download(fs, archive, e.name + '.tar.gz', (st) => setBusy(`Download ${e.name}.tar.gz: ${st}`));
        } finally {
          await runOp(fs, 'rm', { path: archive }).catch(() => undefined);
        }
      },
      e.type === 'directory',
    );

  const viewEntry = (e: FileEntry) =>
    act(
      `View ${e.name}`,
      async () => {
        const n = entrySize(e.size) ?? 0;
        if (limits?.view && n > limits.view) throw new Error(`${fmtBytes(n)} is over the view limit of ${fmtBytes(limits.view)}`);
        const out = (await runOp(fs, 'view', { path: join(dir, e.name), offset: 0, size: limits?.view || 0 }, (st) => setBusy(`View ${e.name}: ${st}`))) as
          | { content?: string }
          | string;
        setView({ path: join(dir, e.name), text: typeof out === 'string' ? out : (out.content ?? '') });
      },
      false,
    );

  const parent = dir ? parentOf(dir) : '';
  const canUp = !!dir && dir !== parent && (!root || inside(root, parent)) && crumbOpen(b, parent);
  const working = b.status || busy;

  return (
    <section>
      <PageHead title="Files" lede="Your files on the facility's filesystems. Select a file to see it; select a directory's name to open it." />
      <div className="toolbar">
        {filesystems.length > 1 && (
          <label className="check" htmlFor="fb-resource">
            <span className="label">Filesystem</span>
            <select
              id="fb-resource"
              value={current?.id}
              onChange={(e) => {
                setFs(e.target.value);
                setSelected(null);
                setView(null);
              }}
            >
              {filesystems.map((r) => (
                <option key={r.id} value={r.id}>
                  {r.name}
                </option>
              ))}
            </select>
          </label>
        )}
        <span className="statusline" id="fb-status">
          {working && (
            <>
              <Spinner /> {working}
            </>
          )}
        </span>
      </div>
      {b.problem && (
        <p className="notice bad" id="fb-error">
          {b.problem}
        </p>
      )}
      <div className="browser">
        <Panel
          title="Directory"
          id="fb-dir"
          aside={
            b.entries ? `${b.entries.length} ${b.entries.length === 1 ? 'entry' : 'entries'}` : undefined
          }
        >
          <div className="toolbar">
            {canUp && (
              <button id="fb-up" type="button" className="secondary small" onClick={() => void go(parent)} title="Up to the parent directory">
                ↑ Up
              </button>
            )}
            <Crumbs b={b} root={root} rootLabel={current?.name} id="fb-path" />
          </div>
          <div className="fullpath" id="fb-fullpath" title="The open directory's full path">
            {dir}
          </div>
          <div className="toolbar">
            <input
              className="search grow"
              type="search"
              id="fb-filter"
              placeholder="Filter by name"
              aria-label="Filter this directory"
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
            />
          </div>
          {b.entries === null ? (
            <p className="muted">{b.problem ? 'Nothing to show.' : 'Listing…'}</p>
          ) : (
            <DataTable
              id="fb-list"
              rows={b.entries}
              columns={columns}
              rowKey={(e) => e.name}
              rowAttrs={(e) => ({ 'data-name': e.name, 'data-type': e.type, 'data-access': e.type === 'directory' ? access(e) : undefined })}
              filter={filter}
              selected={selected ?? undefined}
              onRowClick={(e) => {
                setSelected(e.name);
                // Stacked panels: bring the file's panel into view.
                if (window.matchMedia('(max-width: 1100px)').matches)
                  requestAnimationFrame(() => document.getElementById('fb-viewer')?.scrollIntoView({ behavior: 'smooth', block: 'start' }));
                if (view && view.path !== join(dir, e.name)) setView(null);
              }}
              empty="This directory is empty."
              scroll
            />
          )}
          <div className="toolbar">
            <input id="fb-mkdir-name" placeholder="New directory name" value={mkdirName} onChange={(e) => setMkdirName(e.target.value)} />
            <button
              id="fb-mkdir"
              type="button"
              className="secondary"
              disabled={!mkdirName || !dir || mkdirName.includes('/')}
              onClick={() => act(`Make ${mkdirName}`, () => runOp(fs, 'mkdir', { path: join(dir, mkdirName) }).then(() => setMkdirName('')))}
            >
              Make directory
            </button>
          </div>
          <DropZone
            id="fb-drop"
            inputId="fb-upload-files"
            folderInputId="fb-upload-dir"
            title="Drop files or folders here to upload them"
            hint={
              <>
                Into <span className="mono">{dir || '…'}</span>, up to {fmtLimit(limits?.upload)} a file.
              </>
            }
            disabled={!dir}
            onFiles={offer}
          />
          {uploads.length > 0 && (
            <ul className="filelist" id="fb-uploads">
              {uploads.map((u) => (
                <li key={u.rel} data-path={u.rel} className={u.error ? 'error' : ''}>
                  <span className="name">{u.rel}</span> <span className="status upload-status">{u.status}</span>
                </li>
              ))}
            </ul>
          )}
          {replace && (
            <div className="notice" id="fb-overwrite">
              Already here: <span className="mono">{replace.names.join(', ')}</span>. Uploading replaces these files, and files of the same
              name inside these directories.
              <div className="actions">
                <button
                  id="fb-overwrite-yes"
                  type="button"
                  onClick={() => {
                    const items = replace.items;
                    setReplace(null);
                    void sendAll(items);
                  }}
                >
                  Replace
                </button>
                <button id="fb-overwrite-no" type="button" className="secondary" onClick={() => setReplace(null)}>
                  Cancel
                </button>
              </div>
            </div>
          )}
        </Panel>

        <Panel title={entry?.type === 'directory' ? 'Directory' : 'File'} id="fb-viewer" className="viewer">
          {!entry ? (
            <p className="placeholder">Select a file or directory in the list to see its details here.</p>
          ) : (
            <>
              <dl className="facts" id="fb-details">
                <div>
                  <dt>Name</dt>
                  <dd className="mono">{entry.name}</dd>
                </div>
                <div>
                  <dt>Path</dt>
                  <dd className="mono">{join(dir, entry.name)}</dd>
                </div>
                <div>
                  <dt>Type</dt>
                  <dd>{entry.type}</dd>
                </div>
                {entry.type === 'file' && (
                  <div>
                    <dt>Size</dt>
                    <dd id="fb-size">{sizeText(entry)}</dd>
                  </div>
                )}
                {entry.link_target && (
                  <div>
                    <dt>Link to</dt>
                    <dd className="mono">{entry.link_target}</dd>
                  </div>
                )}
                <div>
                  <dt>Modified</dt>
                  <dd>{fmtModified(entry.last_modified)}</dd>
                </div>
                <div>
                  <dt>Owner</dt>
                  <dd>
                    {entry.user}:{entry.group} <span className="mono muted">{entry.permissions}</span>
                  </dd>
                </div>
              </dl>
              <div className="actions" id="fb-actions">
                {entry.type === 'file' && (
                  <button type="button" className="fb-view" onClick={() => void viewEntry(entry)} disabled={!!busy}>
                    View
                  </button>
                )}
                {entry.type === 'directory' && access(entry) !== 'no' && (
                  <button type="button" className="fb-open-dir" onClick={() => void go(join(dir, entry.name))}>
                    Open
                  </button>
                )}
                {(entry.type === 'file' || entry.type === 'directory') && (
                  <button type="button" className="secondary fb-download" onClick={() => void downloadEntry(entry)} disabled={!!busy}>
                    Download{entry.type === 'directory' ? ' as .tar.gz' : ''}
                  </button>
                )}
                <button type="button" className="secondary fb-rename" onClick={() => setRename({ name: entry.name, to: entry.name })}>
                  Rename
                </button>
                <button type="button" className="danger fb-delete" onClick={() => setConfirm(join(dir, entry.name))}>
                  Delete
                </button>
              </div>
              {rename && rename.name === entry.name && (
                <div className="notice" id="fb-rename">
                  Rename <span className="mono">{rename.name}</span> to
                  <div className="actions">
                    <input id="fb-rename-to" value={rename.to} onChange={(e) => setRename({ ...rename, to: e.target.value })} />
                    <button
                      id="fb-rename-yes"
                      type="button"
                      disabled={!rename.to || rename.to.includes('/') || rename.to === rename.name}
                      onClick={() => {
                        const r = rename;
                        setRename(null);
                        setSelected(r.to);
                        void act(`Rename ${r.name}`, () => runOp(fs, 'mv', { path: join(dir, r.name), target_path: join(dir, r.to) }));
                      }}
                    >
                      Rename
                    </button>
                    <button type="button" className="secondary" onClick={() => setRename(null)}>
                      Cancel
                    </button>
                  </div>
                </div>
              )}
              {confirm && confirm === join(dir, entry.name) && (
                <div className="notice bad" id="fb-confirm">
                  Delete <span className="mono">{confirm}</span>
                  {entry.type === 'directory' ? ' and everything in it' : ''}? It cannot be undone.
                  <div className="actions">
                    <button
                      id="fb-confirm-yes"
                      type="button"
                      onClick={() => {
                        const p = confirm;
                        setConfirm(null);
                        setSelected(null);
                        setView(null);
                        void act(`Delete ${p}`, () => runOp(fs, 'rm', { path: p }));
                      }}
                    >
                      Delete
                    </button>
                    <button id="fb-confirm-no" type="button" className="secondary" onClick={() => setConfirm(null)}>
                      Keep it
                    </button>
                  </div>
                </div>
              )}
              {view && view.path === join(dir, entry.name) && (
                <div id="fb-view">
                  {view.text === '' ? <p className="empty">The file is empty.</p> : <pre>{view.text}</pre>}
                </div>
              )}
            </>
          )}
        </Panel>
      </div>
    </section>
  );
}

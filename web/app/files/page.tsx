'use client';

import { useCallback, useEffect, useState } from 'react';

import { loginHref, useSession } from '@/lib/api';
import { fmtBytes, homeOf, useFacility } from '@/lib/facility';
import { download, join, ls, parentOf, runOp, upload, type FileEntry } from '@/lib/fs';

/** A file to upload, with where it goes below the current directory. */
interface Pending {
  file: File;
  rel: string; // relative path, directories included
}

interface Upload {
  rel: string;
  status: string;
  error?: boolean;
}

/** The files a drop holds, directories walked. */
async function dropped(dt: DataTransfer): Promise<Pending[]> {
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
  const entries = Array.from(dt.items)
    .map((i) => i.webkitGetAsEntry())
    .filter((e): e is FileSystemEntry => e !== null);
  if (entries.length === 0) return Array.from(dt.files).map((file) => ({ file, rel: file.name }));
  for (const e of entries) await walk(e, '');
  return out;
}

// A file browser over the API's filesystem resources, as the logged-in
// user: each operation is a task the page follows to its end.
export default function Files() {
  const { loading, session } = useSession();
  const info = useFacility();
  const facility = info.state === 'ok' ? info.data : null;
  const filesystems = facility?.resources.filter((r) => r.kind === 'filesystem') ?? [];
  const [fs, setFs] = useState('');
  const [dir, setDir] = useState('');
  const [entries, setEntries] = useState<FileEntry[] | null>(null);
  const [status, setStatus] = useState('');
  const [problem, setProblem] = useState('');
  const [view, setView] = useState<{ path: string; text: string } | null>(null);
  const [confirm, setConfirm] = useState<string | null>(null);
  const [rename, setRename] = useState<{ name: string; to: string } | null>(null);
  const [mkdirName, setMkdirName] = useState('');
  const [uploads, setUploads] = useState<Upload[]>([]);
  const [over, setOver] = useState(false);
  // Uploads waiting for a confirmation that they may replace files.
  const [replace, setReplace] = useState<{ items: Pending[]; names: string[] } | null>(null);
  const [version, setVersion] = useState(0);

  const current = fs || filesystems[0]?.id || '';
  const limits = facility?.limits;

  // Start in the user's directory on the resource.
  useEffect(() => {
    if (!session || !current) return;
    let live = true;
    homeOf(current).then((h) => live && setDir(h || '/'));
    return () => {
      live = false;
    };
  }, [session, current]);

  // List the directory.
  useEffect(() => {
    if (!current || !dir) return;
    let live = true;
    setEntries(null);
    setProblem('');
    ls(current, dir, (st) => live && setStatus(`ls ${dir}: ${st}`)).then(
      (es) => {
        if (!live) return;
        setEntries([...es].sort((a, b) => (a.type === 'directory' ? 0 : 1) - (b.type === 'directory' ? 0 : 1) || a.name.localeCompare(b.name)));
        setStatus('');
      },
      (e: unknown) => {
        if (!live) return;
        setProblem(String(e instanceof Error ? e.message : e));
        setEntries([]);
        setStatus('');
      },
    );
    return () => {
      live = false;
    };
  }, [current, dir, version]);

  const act = useCallback(
    async (what: string, f: () => Promise<unknown>) => {
      setProblem('');
      setStatus(what + '…');
      try {
        await f();
        setStatus('');
        setVersion((v) => v + 1);
      } catch (e) {
        setStatus('');
        setProblem(`${what}: ${e instanceof Error ? e.message : String(e)}`);
      }
    },
    [],
  );

  /** Uploads items, first asking before replacing what is already here. */
  const offer = (items: Pending[]) => {
    const here = new Map((entries ?? []).map((e) => [e.name, e.type]));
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

  const sendAll = useCallback(
    async (items: Pending[]) => {
      if (!current || !dir || items.length === 0) return;
      const limit = limits?.upload ?? 0;
      setUploads(items.map((p) => ({ rel: p.rel, status: limit && p.file.size > limit ? `over the upload limit of ${fmtBytes(limit)}` : 'waiting', error: !!(limit && p.file.size > limit) })));
      const update = (rel: string, u: Partial<Upload>) => setUploads((us) => us.map((x) => (x.rel === rel ? { ...x, ...u } : x)));
      // The directories they need, parents first.
      const dirs = [...new Set(items.map((p) => parentOf(join(dir, p.rel))).filter((d) => d !== dir))].sort((a, b) => a.length - b.length);
      for (const d of dirs) {
        try {
          await runOp(current, 'mkdir', { path: d, parent: true });
        } catch (e) {
          setProblem(`mkdir ${d}: ${e instanceof Error ? e.message : String(e)}`);
        }
      }
      for (const p of items) {
        if (limit && p.file.size > limit) continue;
        try {
          await upload(
            current,
            join(dir, p.rel),
            p.file,
            (x) => update(p.rel, { status: `sending ${Math.round(x * 100)}%` }),
            (st) => update(p.rel, { status: st }),
          );
          update(p.rel, { status: 'uploaded' });
        } catch (e) {
          update(p.rel, { status: e instanceof Error ? e.message : String(e), error: true });
        }
      }
      setVersion((v) => v + 1);
    },
    [current, dir, limits],
  );

  if (loading) return <p>Loading…</p>;
  if (!session)
    return (
      <p>
        <a className="button" href={loginHref()}>
          Log in
        </a>{' '}
        to browse your files.
      </p>
    );
  if (info.state !== 'ok') return <p>Loading…</p>;
  if (filesystems.length === 0) return <p className="empty">This facility has no filesystem resource.</p>;

  const downloadEntry = (e: FileEntry) =>
    act(`download ${e.name}`, async () => {
      const path = join(dir, e.name);
      if (e.type !== 'directory') {
        if (limits?.download && Number(e.size) > limits.download)
          throw new Error(`${fmtBytes(Number(e.size))} is over the download limit of ${fmtBytes(limits.download)}`);
        return download(current, path, e.name, (st) => setStatus(`download ${e.name}: ${st}`));
      }
      // A directory: archived under a hidden name of its own beside it,
      // downloaded if it fits, and removed in any case.
      const nonce = Array.from(crypto.getRandomValues(new Uint8Array(8)), (b) => b.toString(16).padStart(2, '0')).join('');
      const archive = join(dir, `.iri-download-${nonce}.tar.gz`);
      try {
        await runOp(current, 'compress', { path, target_path: archive }, (st) => setStatus(`archive ${e.name}: ${st}`));
        const [a] = await ls(current, archive);
        if (limits?.download && Number(a.size) > limits.download) {
          throw new Error(`its archive is ${fmtBytes(Number(a.size))}, over the download limit of ${fmtBytes(limits.download)}`);
        }
        await download(current, archive, e.name + '.tar.gz', (st) => setStatus(`download ${e.name}.tar.gz: ${st}`));
      } finally {
        await runOp(current, 'rm', { path: archive }).catch(() => undefined);
      }
    });

  const viewEntry = (e: FileEntry) =>
    act(`view ${e.name}`, async () => {
      if (limits?.view && Number(e.size) > limits.view) throw new Error(`${fmtBytes(Number(e.size))} is over the view limit of ${fmtBytes(limits.view)}`);
      const out = (await runOp(current, 'view', { path: join(dir, e.name), offset: 0, size: limits?.view || 0 }, (st) => setStatus(`view ${e.name}: ${st}`))) as
        | { content?: string }
        | string;
      setView({ path: join(dir, e.name), text: typeof out === 'string' ? out : (out.content ?? '') });
    });

  const crumbs = dir.split('/').filter(Boolean);

  return (
    <section>
      <h1>Files</h1>
      <div className="form-row">
        <label htmlFor="fb-resource">Filesystem</label>
        <select id="fb-resource" value={current} onChange={(e) => setFs(e.target.value)}>
          {filesystems.map((r) => (
            <option key={r.id} value={r.id}>
              {r.name}
            </option>
          ))}
        </select>
      </div>
      <p id="fb-path" className="mono">
        <a href="#" onClick={(e) => (e.preventDefault(), setDir('/'))}>
          /
        </a>
        {crumbs.map((c, i) => (
          <span key={i}>
            <a href="#" onClick={(e) => (e.preventDefault(), setDir('/' + crumbs.slice(0, i + 1).join('/')))}>
              {c}
            </a>
            /
          </span>
        ))}
      </p>
      <p className="muted" id="fb-status">
        {status}
      </p>
      {problem && (
        <p className="error" id="fb-error">
          {problem}
        </p>
      )}
      <div className="form-row">
        <input id="fb-mkdir-name" placeholder="new directory" value={mkdirName} onChange={(e) => setMkdirName(e.target.value)} />
        <button
          id="fb-mkdir"
          type="button"
          disabled={!mkdirName}
          onClick={() => act(`mkdir ${mkdirName}`, () => runOp(current, 'mkdir', { path: join(dir, mkdirName) }).then(() => setMkdirName('')))}
        >
          Make directory
        </button>
        {dir !== '/' && (
          <button id="fb-up" type="button" onClick={() => setDir(parentOf(dir))}>
            Up
          </button>
        )}
      </div>
      <div
        id="fb-drop"
        className={'panel drop' + (over ? ' over' : '')}
        onDragOver={(e) => {
          e.preventDefault();
          setOver(true);
        }}
        onDragLeave={() => setOver(false)}
        onDrop={(e) => {
          e.preventDefault();
          setOver(false);
          void dropped(e.dataTransfer).then(offer);
        }}
      >
        Drop files or directories here, or choose{' '}
        <input id="fb-upload-files" type="file" multiple onChange={(e) => offer(Array.from(e.target.files ?? []).map((file) => ({ file, rel: file.name })))} />{' '}
        or a directory{' '}
        <input
          id="fb-upload-dir"
          type="file"
          multiple
          {...({ webkitdirectory: '' } as Record<string, string>)}
          onChange={(e) => offer(Array.from(e.target.files ?? []).map((file) => ({ file, rel: file.webkitRelativePath || file.name })))}
        />
        <span className="muted"> Up to {fmtBytes(limits?.upload ?? 0)} a file.</span>
        {uploads.length > 0 && (
          <ul id="fb-uploads">
            {uploads.map((u) => (
              <li key={u.rel} data-path={u.rel} className={u.error ? 'error' : ''}>
                <span className="mono">{u.rel}</span> <span className="upload-status">{u.status}</span>
              </li>
            ))}
          </ul>
        )}
      </div>
      {replace && (
        <div className="notice" id="fb-overwrite">
          Already here: <span className="mono">{replace.names.join(', ')}</span>. Uploading replaces these files, and files of the
          same name inside these directories.{' '}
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
          </button>{' '}
          <button id="fb-overwrite-no" type="button" onClick={() => setReplace(null)}>
            Cancel
          </button>
        </div>
      )}
      {confirm && (
        <div className="notice" id="fb-confirm">
          Delete <span className="mono">{confirm}</span>? It cannot be undone.{' '}
          <button
            id="fb-confirm-yes"
            type="button"
            onClick={() => {
              const p = confirm;
              setConfirm(null);
              void act(`rm ${p}`, () => runOp(current, 'rm', { path: p }));
            }}
          >
            Delete
          </button>{' '}
          <button id="fb-confirm-no" type="button" onClick={() => setConfirm(null)}>
            Keep it
          </button>
        </div>
      )}
      {rename && (
        <div className="notice" id="fb-rename">
          Rename <span className="mono">{rename.name}</span> to{' '}
          <input id="fb-rename-to" value={rename.to} onChange={(e) => setRename({ ...rename, to: e.target.value })} />{' '}
          <button
            id="fb-rename-yes"
            type="button"
            onClick={() => {
              const r = rename;
              setRename(null);
              void act(`mv ${r.name}`, () => runOp(current, 'mv', { path: join(dir, r.name), target_path: join(dir, r.to) }));
            }}
          >
            Rename
          </button>{' '}
          <button type="button" onClick={() => setRename(null)}>
            Cancel
          </button>
        </div>
      )}
      {entries === null ? (
        <p>Listing…</p>
      ) : entries.length === 0 ? (
        <p className="empty">Empty.</p>
      ) : (
        <table id="fb-list">
          <thead>
            <tr>
              <th>Name</th>
              <th>Size</th>
              <th>Modified</th>
              <th>Permissions</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {entries.map((e) => (
              <tr key={e.name} data-name={e.name} data-type={e.type}>
                <td>
                  {e.type === 'directory' ? (
                    <a href="#" onClick={(ev) => (ev.preventDefault(), setDir(join(dir, e.name)))}>
                      {e.name}/
                    </a>
                  ) : (
                    <span className="mono">{e.name}</span>
                  )}
                </td>
                <td>{e.type === 'directory' ? '' : fmtBytes(Number(e.size))}</td>
                <td>{e.last_modified}</td>
                <td className="mono">{e.permissions}</td>
                <td>
                  {e.type === 'file' && (
                    <button type="button" className="fb-view" onClick={() => void viewEntry(e)}>
                      View
                    </button>
                  )}{' '}
                  <button type="button" className="fb-download" onClick={() => void downloadEntry(e)}>
                    Download
                  </button>{' '}
                  <button type="button" className="fb-rename" onClick={() => setRename({ name: e.name, to: e.name })}>
                    Rename
                  </button>{' '}
                  <button type="button" className="fb-delete" onClick={() => setConfirm(join(dir, e.name))}>
                    Delete
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {view && (
        <div className="panel" id="fb-view">
          <h2 className="mono">{view.path}</h2>
          <pre>{view.text}</pre>
          <button type="button" onClick={() => setView(null)}>
            Close
          </button>
        </div>
      )}
    </section>
  );
}

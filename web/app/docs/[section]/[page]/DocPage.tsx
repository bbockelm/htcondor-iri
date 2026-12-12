'use client';

import Link from 'next/link';
import { useEffect, useState } from 'react';
import ReactMarkdown from 'react-markdown';
import remarkGfm from 'remark-gfm';

import { useJSON } from '@/lib/api';

interface Doc {
  section: string;
  slug: string;
  title: string;
  markdown: string;
}

/** The section and page in the URL (/docs/<section>/<page>). */
function useDocPath(): [string, string] | null {
  const [p, setP] = useState<[string, string] | null>(null);
  useEffect(() => {
    const parts = window.location.pathname.split('/').filter(Boolean);
    if (parts.length === 3 && parts[0] === 'docs') setP([decodeURIComponent(parts[1]), decodeURIComponent(parts[2])]);
    else setP(['', '']);
  }, []);
  return p;
}

/** A link in a page: another page's .md becomes its /docs URL. */
function docHref(href: string | undefined, section: string): string | undefined {
  if (!href || /^[a-z][a-z0-9+.-]*:/i.test(href) || href.startsWith('#') || href.startsWith('/')) return href;
  const [file, hash] = href.split('#', 2);
  const m = /^(?:\.\.\/([A-Za-z0-9_-]+)\/|\.\/)?([A-Za-z0-9][A-Za-z0-9_.-]*)\.md$/.exec(file);
  if (!m) return href;
  return `/docs/${m[1] ?? section}/${m[2]}` + (hash ? '#' + hash : '');
}

export default function DocPage() {
  const where = useDocPath();
  const path = where && where[0] ? `/web/api/docs/${encodeURIComponent(where[0])}/${encodeURIComponent(where[1])}` : null;
  const doc = useJSON<Doc>(path);
  if (where && !where[0]) return <p className="error">No such page.</p>;
  if (!where || doc.state === 'loading') return <p>Loading…</p>;
  if (doc.state === 'error') return <p className="error">{doc.error.status === 404 ? 'No such page.' : doc.error.message}</p>;
  const d = doc.data;
  return (
    <article className="doc">
      <p className="muted">
        <Link href="/docs">Documentation</Link> / {d.section}
      </p>
      <ReactMarkdown
        remarkPlugins={[remarkGfm]}
        components={{
          a: ({ href, children }) => {
            const h = docHref(href, d.section);
            return h?.startsWith('/docs/') ? <Link href={h}>{children}</Link> : <a href={h}>{children}</a>;
          },
        }}
      >
        {d.markdown}
      </ReactMarkdown>
    </article>
  );
}

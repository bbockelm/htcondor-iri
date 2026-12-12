'use client';

import Link from 'next/link';

import Markdown from '@/components/Markdown';
import { useJSON } from '@/lib/api';
import { usePathParams } from '@/lib/path';

export interface Doc {
  section: string;
  slug: string;
  title: string;
  markdown: string;
}

export default function DocPage() {
  const where = usePathParams('docs');
  const path = where && where[0] ? `/web/api/docs/${encodeURIComponent(where[0])}/${encodeURIComponent(where[1])}` : null;
  const doc = useJSON<Doc>(path);
  if (where && !where[0]) return <p className="error">No such page.</p>;
  if (!where || doc.state === 'loading') return <p>Loading…</p>;
  if (doc.state === 'error') return <p className="error">{doc.error.status === 404 ? 'No such page.' : doc.error.message}</p>;
  return (
    <>
      <p className="muted">
        <Link href="/docs">Documentation</Link>
      </p>
      <Markdown markdown={doc.data.markdown} dir={doc.data.section} />
    </>
  );
}

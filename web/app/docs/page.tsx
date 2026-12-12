'use client';

import Link from 'next/link';

import { useJSON } from '@/lib/api';

export interface DocIndex {
  sections: { name: string; title: string; pages: { slug: string; title: string }[] }[];
}

export default function Docs() {
  const idx = useJSON<DocIndex>('/web/api/docs');
  return (
    <section>
      <h1>Documentation</h1>
      {idx.state === 'loading' && <p>Loading…</p>}
      {idx.state === 'error' && <p className="error">{idx.error.message}</p>}
      {idx.state === 'ok' &&
        idx.data.sections.map((s) => (
          <div key={s.name}>
            <h2>{s.title}</h2>
            <ul>
              {s.pages.map((p) => (
                <li key={p.slug}>
                  <Link href={`/docs/${s.name}/${p.slug}`}>{p.title}</Link>
                </li>
              ))}
            </ul>
          </div>
        ))}
    </section>
  );
}

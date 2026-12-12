'use client';

import Markdown from '@/components/Markdown';
import { useJSON } from '@/lib/api';

import type { Doc } from './[section]/[page]/DocPage';

/** The documentation's index, README.md. */
export default function Docs() {
  const idx = useJSON<Doc>('/web/api/docs');
  if (idx.state === 'loading') return <p>Loading…</p>;
  if (idx.state === 'error') return <p className="error">{idx.error.message}</p>;
  return <Markdown markdown={idx.data.markdown} dir="" />;
}

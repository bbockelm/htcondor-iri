'use client';

import Link from 'next/link';
import { useEffect, useRef, useState, type ReactNode } from 'react';
import ReactMarkdown, { type Components } from 'react-markdown';
import remarkGfm from 'remark-gfm';

/**
 * The /docs URL for a link in a page in directory dir ('' for the index):
 * README.md is /docs and <section>/<page>.md is /docs/<section>/<page>.
 * Other links are returned as they are.
 */
export function docHref(href: string | undefined, dir: string): string | undefined {
  if (!href || /^[a-z][a-z0-9+.-]*:/i.test(href) || href.startsWith('#') || href.startsWith('/')) return href;
  const [file, hash] = href.split('#', 2);
  const parts = dir ? dir.split('/') : [];
  for (const seg of file.split('/')) {
    if (seg === '..') {
      if (parts.length === 0) return href;
      parts.pop();
    } else if (seg !== '.' && seg !== '') parts.push(seg);
  }
  const frag = hash ? '#' + hash : '';
  if (parts.length === 1 && parts[0] === 'README.md') return '/docs' + frag;
  if (parts.length === 2 && /^[A-Za-z0-9][A-Za-z0-9_.-]*\.md$/.test(parts[1]))
    return `/docs/${parts[0]}/${parts[1].slice(0, -3)}` + frag;
  return href;
}

/** A heading's anchor, as GitHub makes it. */
export function slug(text: string): string {
  let out = '';
  for (const ch of text.toLowerCase()) {
    if (ch === ' ') out += '-';
    else if (ch === '-' || ch === '_' || /[\p{L}\p{N}]/u.test(ch)) out += ch;
  }
  return out;
}

function text(n: ReactNode): string {
  if (n == null || typeof n === 'boolean') return '';
  if (typeof n === 'string' || typeof n === 'number') return String(n);
  if (Array.isArray(n)) return n.map(text).join('');
  if (typeof n === 'object' && 'props' in n) return text((n.props as { children?: ReactNode }).children);
  return '';
}

/** Puts text on the clipboard, by the Clipboard API where there is one. */
async function copyText(text: string): Promise<void> {
  if (navigator.clipboard?.writeText) return navigator.clipboard.writeText(text);
  const area = document.createElement('textarea');
  area.value = text;
  area.setAttribute('readonly', '');
  area.style.position = 'fixed';
  area.style.opacity = '0';
  document.body.appendChild(area);
  area.select();
  const ok = document.execCommand('copy');
  area.remove();
  if (!ok) throw new Error('copy refused');
}

/** A code block with a button that copies its text. */
function CodeBlock({ children }: { children?: ReactNode }) {
  const pre = useRef<HTMLPreElement>(null);
  const [state, setState] = useState<'' | 'copied' | 'failed'>('');
  useEffect(() => {
    if (!state) return;
    const t = setTimeout(() => setState(''), 2000);
    return () => clearTimeout(t);
  }, [state]);
  const copy = () => {
    const text = (pre.current?.textContent ?? '').replace(/\n$/, '');
    copyText(text).then(
      () => setState('copied'),
      () => setState('failed'),
    );
  };
  return (
    <div className="code-block">
      <pre ref={pre}>{children}</pre>
      <button type="button" className="copy" onClick={copy} title="Copy to clipboard">
        {state === 'copied' ? 'Copied' : state === 'failed' ? 'Copy failed' : 'Copy'}
      </button>
      <span role="status" className="visually-hidden">
        {state === 'copied' ? 'Copied to the clipboard' : state === 'failed' ? 'Could not copy' : ''}
      </span>
    </div>
  );
}

/** Renders a documentation page whose links are relative to dir. */
export default function Markdown({ markdown, dir }: { markdown: string; dir: string }) {
  // Repeated headings get -1, -2 suffixes, in document order.
  const seen = new Map<string, number>();
  const heading =
    (Tag: 'h1' | 'h2' | 'h3' | 'h4' | 'h5' | 'h6') =>
    ({ children }: { children?: ReactNode }) => {
      const s = slug(text(children));
      const k = seen.get(s) ?? 0;
      seen.set(s, k + 1);
      return <Tag id={k ? `${s}-${k}` : s}>{children}</Tag>;
    };
  const components: Components = {
    a: ({ href, children }) => {
      const h = docHref(href, dir);
      return h?.startsWith('/docs') ? <Link href={h}>{children}</Link> : <a href={h}>{children}</a>;
    },
    h1: heading('h1'),
    h2: heading('h2'),
    h3: heading('h3'),
    h4: heading('h4'),
    h5: heading('h5'),
    h6: heading('h6'),
    pre: ({ children }) => <CodeBlock>{children}</CodeBlock>,
  };
  // A fragment in the URL names a heading that exists only once the page
  // has rendered.
  useEffect(() => {
    const id = decodeURIComponent(window.location.hash.slice(1));
    if (id) document.getElementById(id)?.scrollIntoView();
  }, [markdown]);
  return (
    <article className="doc">
      <ReactMarkdown remarkPlugins={[remarkGfm]} components={components}>
        {markdown}
      </ReactMarkdown>
    </article>
  );
}

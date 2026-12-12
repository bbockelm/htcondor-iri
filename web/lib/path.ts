'use client';

import { usePathname } from 'next/navigation';
import { useEffect, useState } from 'react';

/**
 * The two path parameters of /<prefix>/<a>/<b>, read from the browser's
 * URL (the static export serves these pages from a placeholder path), and
 * read again on each client-side navigation. ['', ''] for a path of
 * another shape; null until the URL is read.
 */
export function usePathParams(prefix: string): [string, string] | null {
  const pathname = usePathname();
  const [p, setP] = useState<[string, string] | null>(null);
  useEffect(() => {
    const parts = window.location.pathname.split('/').filter(Boolean);
    setP(
      parts.length === 3 && parts[0] === prefix
        ? [decodeURIComponent(parts[1]), decodeURIComponent(parts[2])]
        : ['', ''],
    );
  }, [pathname, prefix]);
  return p;
}

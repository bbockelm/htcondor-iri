import DocPage from './DocPage';

// The static export writes this route once, as docs/_/_.html; the server
// answers every /docs/<section>/<page> with that file, and the page reads
// the real section and page from the URL.
export function generateStaticParams() {
  return [{ section: '_', page: '_' }];
}

export const dynamicParams = false;

export default function Page() {
  return <DocPage />;
}

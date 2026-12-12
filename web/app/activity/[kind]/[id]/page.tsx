import Detail from './Detail';

// Exported once, as activity/_/_.html; the server answers every
// /activity/<kind>/<id> with it and the page reads kind and id from the URL.
export function generateStaticParams() {
  return [{ kind: '_', id: '_' }];
}

export const dynamicParams = false;

export default function Page() {
  return <Detail />;
}

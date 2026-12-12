import Link from 'next/link';

export default function NotFound() {
  return (
    <section>
      <h1>Not found</h1>
      <p>
        There is no page here. Go <Link href="/">home</Link>.
      </p>
    </section>
  );
}

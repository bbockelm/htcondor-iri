/** @type {import('next').NextConfig} */

// `next build` writes a static export (out/) that `make web` copies into
// webui/dist for embedding in the htcondor-iri binary. `next dev` instead
// forwards the server's own routes to an htcondor-iri on :8443
// (IRI_DEV_SERVER to change it).
const dev = process.env.NODE_ENV !== 'production';
const server = process.env.IRI_DEV_SERVER || 'http://localhost:8443';

const nextConfig = {
  ...(dev
    ? {
        async rewrites() {
          return ['/api/:path*', '/openapi.json', '/login', '/login/:path*', '/logout', '/web/api/:path*'].map(
            (source) => ({ source, destination: server + source }),
          );
        },
      }
    : { output: 'export' }),
  images: { unoptimized: true },
  poweredByHeader: false,
};

export default nextConfig;

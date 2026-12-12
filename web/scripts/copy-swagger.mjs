// Copies Swagger UI's prebuilt bundle (it carries its own React) into
// public/swagger, so the API reference page loads it from this server.
import { copyFileSync, mkdirSync } from 'node:fs';
import { createRequire } from 'node:module';
import { dirname, join } from 'node:path';

const require = createRequire(import.meta.url);
const dist = dirname(require.resolve('swagger-ui-dist/package.json'));
const out = join(import.meta.dirname, '..', 'public', 'swagger');
mkdirSync(out, { recursive: true });
for (const f of ['swagger-ui-bundle.js', 'swagger-ui.css', 'LICENSE']) {
  copyFileSync(join(dist, f), join(out, f));
}

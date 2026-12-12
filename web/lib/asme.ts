export interface SwaggerRequest {
  url: string;
  headers: Record<string, string>;
}

/**
 * Sends an API request through /web/api/as-me, as the logged-in user,
 * unless the user authorized Swagger with a bearer token of their own.
 */
export function asMe(req: SwaggerRequest, csrf: string): SwaggerRequest {
  const u = new URL(req.url, window.location.origin);
  const auth = Object.keys(req.headers).some((k) => k.toLowerCase() === 'authorization');
  if (auth || u.origin !== window.location.origin || !u.pathname.startsWith('/api/')) return req;
  req.url = '/web/api/as-me' + u.pathname + u.search;
  req.headers['X-CSRF-Token'] = csrf;
  return req;
}

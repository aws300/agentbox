/**
 * Deploy-time configuration: where the backend is, the sub-path the app is mounted under, and
 * whether the tokens live in cookies.
 *
 * One image serves every environment, so these cannot be build-time constants. `Document.tsx`
 * writes three `<meta name="app-…">` tags whose values are PLACEHOLDERS, and the image's
 * entrypoint (`Dockerfile`) replaces them with the chart's env vars when the pod starts. A value
 * that still starts with `__` was never replaced (`vite dev`, a test, the prerender) and reads
 * as "not set".
 *
 * Meta tags and not an in-page `window.__CONFIG__` assignment, which is what this app used
 * before: the document ships no code of its own (`Document.tsx`), so it can be served under
 * `script-src 'self'` with no hash and no nonce.
 */

function meta(name: string): string {
  /* The prerender and the tests run in Node, where there is no document. */
  if (typeof document === 'undefined') return '';
  const value = document.querySelector<HTMLMetaElement>(`meta[name="${name}"]`)?.content ?? '';
  return value.startsWith('__') ? '' : value;
}

/**
 * Base URL of every backend call. Empty: same origin (the gateway routes RPC paths to the
 * backend on the frontend's hostname). Set, e.g. `https://api.example.com`: cross-origin.
 */
export const BACKEND_URL: string = meta('app-backend-url');

/** The sub-path the gateway mounts the app under (`/app`), without a trailing slash; empty at the root. */
export const ROOT_PATH: string = meta('app-root-path').replace(/\/$/, '');

/**
 * Where the OIDC tokens live:
 *   ''      `localStorage`; this app sends `Authorization: Bearer …` itself
 *   'true'  HttpOnly cookies on the backend host
 *   '*'     HttpOnly cookies on the apex domain, shared by its subdomains
 * In the cookie modes this app never sees a token: the backend sets, reads and refreshes the
 * cookies, and every fetch includes credentials.
 */
const cookie = meta('app-credentials-cookie');
export const CREDENTIALS_COOKIE: '' | 'true' | '*' = cookie === 'true' || cookie === '*' ? cookie : '';

/**
 * Decides only what is written to `localStorage` after a sign-in: the tokens, or a
 * `{token_type:"Cookie",sub}` marker. Which mode a REQUEST uses is read from that stored value
 * each time (`auth/credentials.ts`, `auth/transport.ts`).
 */
export const COOKIE_ENABLED: boolean = CREDENTIALS_COOKIE !== '';

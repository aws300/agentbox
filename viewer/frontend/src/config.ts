/**
 * Deploy-time configuration: where the backend is, the sub-path the app is mounted under, and
 * where the AWS DCV Web Client SDK is served from.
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
 * Base URL of every backend call. Empty, which is how the viewer is deployed: same origin (the
 * gateway routes the RPC paths to the backend on the page's own hostname). The backend refuses
 * a view call from any other origin, so leave it unset.
 */
export const BACKEND_URL: string = meta('app-backend-url');

/** The sub-path the gateway mounts the app under (`/app`), without a trailing slash; empty at the root. */
export const ROOT_PATH: string = meta('app-root-path').replace(/\/$/, '');

/**
 * Where the session lives: always in HttpOnly cookies on this host, which the backend sets,
 * reads and refreshes. This app never sees a token, and every fetch includes credentials.
 *
 * The template this app started from can also keep tokens in `localStorage` and send them as
 * `Authorization: Bearer`; the code for it is still in `auth/` (and tested there), switched off
 * by these two constants. The viewer's backend accepts a view call from a cookie session only
 * (`../README.md`, "Security properties"), so there is nothing to configure.
 */
export const CREDENTIALS_COOKIE: '' | 'true' | '*' = 'true';

/**
 * Decides only what is written to `localStorage` after a sign-in: here always the
 * `{token_type:"Cookie",sub}` marker, never a token.
 */
export const COOKIE_ENABLED: boolean = true;

/** Where the AWS DCV Web Client SDK is served when the deployment does not say: `/dcv`. */
export const DEFAULT_DCV_SDK_PATH = '/dcv';

/**
 * The URL path (or absolute URL) of the directory that holds the AWS DCV Web Client SDK's ES
 * module build: `dcv.js` and the worker files beside it, exactly as the `dcvjs-esm` folder of
 * the SDK archive has them. The SDK is not part of this app (its licence does not allow
 * redistribution), so the operator serves it; `../README.md` says how. No trailing slash.
 */
export const DCV_SDK_PATH: string = (meta('app-dcv-sdk-path') || DEFAULT_DCV_SDK_PATH).replace(/\/$/, '');

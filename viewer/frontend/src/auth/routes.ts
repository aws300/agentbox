/**
 * The `/auth/*` pages, and where a sign-in may send the reader afterwards.
 *
 * Pure functions with no imports, so the rules are unit-tested without a router, a store or a
 * `window`. Every reader of them asks the same questions — the 401 rule (`transport.ts`), the
 * return URL a sign-in records and replays (`pkce.ts`), the `/auth/oidc/login` and
 * `/auth/oidc/callback` routes — and used to keep its own copy of the prefix test. They live
 * here and not in `src/lib/`, which holds only the helpers of the shared UI kit.
 *
 * Every path here is an APP path: relative to the router's base, with `ROOT_PATH` already
 * removed (`appPath`). The router resolves one against its base when it navigates; a full page
 * load has to put `ROOT_PATH` back in front.
 */

/** The sign-in entry point: `/auth/oidc/login?redirect_uri=/settings`. */
export const LOGIN_PATH = '/auth/oidc/login';
/** Where the IdP sends the browser back with `?code=&state=`; registered with the IdP. */
export const CALLBACK_PATH = '/auth/oidc/callback';
/** The IdP's `post_logout_redirect_uri`. */
export const LOGOUT_PATH = '/auth/oidc/logout';

/**
 * `pathname` without the sub-path the app is served under. `/app/x` under `/app` is `/x`; a
 * path that is not under `rootPath` (`/application` under `/app`) is returned as it is.
 */
export function appPath(pathname: string, rootPath: string): string {
  if (!rootPath) return pathname || '/';
  if (pathname === rootPath) return '/';
  return pathname.startsWith(`${rootPath}/`) ? pathname.slice(rootPath.length) : pathname || '/';
}

/**
 * Is `path` (an app pathname, no query) one of the sign-in pages, or anywhere else under
 * `/auth`? Such a page runs its own flow: a 401 there is its caller's to explain, never a reason
 * to start another sign-in (`transport.ts`), and it is never a destination to come back to
 * (`safeReturnUrl`) — coming back to the callback or to the login page is a sign-in loop.
 */
export function isAuthPath(path: string): boolean {
  return path === '/auth' || path.startsWith('/auth/');
}

/**
 * The post-sign-in destination, reduced to a same-origin app path — `/` when it is anything else.
 *
 * The value comes from a link anyone can write (`/auth/oidc/login?redirect_uri=…`) and from an
 * OIDC `state` that went through a third party, so navigating to it as it is is an open
 * redirect unless it is checked the way the BROWSER will read it, not the way it looks:
 *
 *   - it must start with exactly one `/`: an absolute URL and a protocol-relative `//evil.com`
 *     are refused outright;
 *   - no backslash and no control character: the URL parser turns `/\evil.com` into
 *     `https://evil.com/`, and strips the tab out of `/<TAB>/evil.com`, leaving `//evil.com`.
 *     Both start with a single `/` and would pass a prefix check;
 *   - then it is parsed against `origin`, and the result must still be on `origin`, which holds
 *     even for a spelling nobody thought of;
 *   - never back into `/auth/*` (`isAuthPath`).
 *
 * What is returned is the PARSED path, query and hash, so `/./auth/x` and `/%2e%2e/auth/x` are
 * judged after normalisation rather than as written.
 */
export function safeReturnUrl(raw: unknown, origin: string): string {
  if (typeof raw !== 'string' || !raw.startsWith('/') || raw.startsWith('//')) return '/';
  for (let i = 0; i < raw.length; i++) {
    const c = raw.charCodeAt(i);
    if (c === 0x5c /* \ */ || c < 0x20 || c === 0x7f) return '/';
  }

  let url: URL;
  try {
    url = new URL(raw, origin);
  } catch {
    return '/';
  }
  if (url.origin !== origin) return '/';
  if (isAuthPath(url.pathname)) return '/';
  return url.pathname + url.search + url.hash;
}

/** The sign-in link for an app path. The login route re-checks it with `safeReturnUrl`. */
export const loginPath = (returnUrl: string): string =>
  `${LOGIN_PATH}?redirect_uri=${encodeURIComponent(returnUrl)}`;

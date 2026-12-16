import { CALLBACK_PATH, appPath, safeReturnUrl } from './routes';

export const PKCE_KEY = 'pkce_verifier';
export const OAUTH_STATE_KEY = 'oauth_state';
export const OAUTH_RETURN_URL_KEY = 'oauth_return_url';
/**
 * When the last sign-in completed in this tab. Not one of the keys `clearOAuthSession` removes:
 * it has to outlive the session a 401 clears (`signedInRecently`).
 */
export const SIGNED_IN_AT_KEY = 'oauth_signed_in_at';

/**
 * How long after a completed sign-in a fresh AUTOMATIC one is refused.
 *
 * A session that dies again this soon did not expire: the backend is refusing the token it was
 * just given (a JWT audience the backend does not accept, say), and the IdP still has a session
 * of its own, so an automatic redirect would be answered with a new code at once — an endless
 * 401 → `/auth/oidc/login` → IdP → callback → 401 loop. A click on "Log in" is not automatic and
 * is never refused.
 */
export const AUTO_SIGN_IN_COOLDOWN_MS = 60 * 1000;

interface LocationContext {
  origin: string;
  pathname: string;
  search: string;
  hash?: string;
}

export interface AuthorizationRequest {
  challenge: string;
  redirectUri: string;
  state: string;
}

export interface CallbackSession {
  redirectUri: string;
  returnUrl: string;
  verifier: string;
}

export function generateRandomString(length: number): string {
  const array = new Uint8Array(length);
  crypto.getRandomValues(array);
  return Array.from(array, (byte) => byte.toString(16).padStart(2, '0'))
    .join('')
    .slice(0, length);
}

export async function generateCodeChallenge(verifier: string): Promise<string> {
  const data = new TextEncoder().encode(verifier);
  const hash = await crypto.subtle.digest('SHA-256', data);
  return btoa(String.fromCharCode(...new Uint8Array(hash)))
    .replace(/\+/g, '-')
    .replace(/\//g, '_')
    .replace(/=+$/, '');
}

function redirectUri(location: LocationContext, rootPath: string): string {
  return `${location.origin}${rootPath}${CALLBACK_PATH}`;
}

/** Where the reader is now, as an app path with its query and hash: the default destination. */
function currentAppUrl(location: LocationContext, rootPath: string): string {
  return appPath(location.pathname, rootPath) + location.search + (location.hash ?? '');
}

export async function createAuthorizationRequest(
  returnUrl: string | undefined,
  rootPath: string,
  location: LocationContext = window.location,
  storage: Storage = sessionStorage,
): Promise<AuthorizationRequest> {
  const verifier = generateRandomString(64);
  const csrf = generateRandomString(32);
  // Checked on the way in as well as on the way out: an `/auth/*` page is never a destination.
  const resolvedReturnUrl = safeReturnUrl(returnUrl ?? currentAppUrl(location, rootPath), location.origin);

  storage.setItem(PKCE_KEY, verifier);
  storage.setItem(OAUTH_STATE_KEY, csrf);
  storage.setItem(OAUTH_RETURN_URL_KEY, resolvedReturnUrl);

  return {
    challenge: await generateCodeChallenge(verifier),
    redirectUri: redirectUri(location, rootPath),
    state: `${csrf}:${btoa(encodeURIComponent(resolvedReturnUrl))}`,
  };
}

export function readCallbackSession(
  state: string,
  rootPath: string,
  location: LocationContext = window.location,
  storage: Storage = sessionStorage,
): CallbackSession | null {
  const colonIndex = state.indexOf(':');
  const csrf = colonIndex === -1 ? state : state.slice(0, colonIndex);
  const encodedReturn = colonIndex === -1 ? '' : state.slice(colonIndex + 1);

  if (csrf !== storage.getItem(OAUTH_STATE_KEY)) {
    console.error('OAuth state mismatch');
    return null;
  }

  const verifier = storage.getItem(PKCE_KEY);
  if (!verifier) {
    console.error('No PKCE verifier found');
    return null;
  }

  let returnUrl = '/';
  if (encodedReturn) {
    try {
      returnUrl = decodeURIComponent(atob(encodedReturn));
    } catch {
      // Fall back to session storage below.
    }
  }
  if (returnUrl === '/') {
    returnUrl = storage.getItem(OAUTH_RETURN_URL_KEY) ?? '/';
  }

  return {
    redirectUri: redirectUri(location, rootPath),
    // The `state` came back through the IdP: whatever it says, the destination is on this origin.
    returnUrl: safeReturnUrl(returnUrl, location.origin),
    verifier,
  };
}

export function clearOAuthSession(storage: Storage = sessionStorage): void {
  storage.removeItem(PKCE_KEY);
  storage.removeItem(OAUTH_STATE_KEY);
  storage.removeItem(OAUTH_RETURN_URL_KEY);
}

export function saveReturnUrl(returnUrl: string, storage: Storage = sessionStorage): void {
  storage.setItem(OAUTH_RETURN_URL_KEY, returnUrl);
}

/** Records that a sign-in has just completed in this tab (`AUTO_SIGN_IN_COOLDOWN_MS`). */
export function markSignedIn(storage: Storage = sessionStorage, now = Date.now()): void {
  try {
    storage.setItem(SIGNED_IN_AT_KEY, String(now));
  } catch {
    // Storage blocked: there is no guard, and the sign-in itself could not have completed.
  }
}

/** Forgets the last sign-in: after a log-out, the next sign-in is not a loop. */
export function forgetSignIn(storage: Storage = sessionStorage): void {
  try {
    storage.removeItem(SIGNED_IN_AT_KEY);
  } catch {
    // Nothing was stored.
  }
}

/**
 * Did a sign-in complete less than `AUTO_SIGN_IN_COOLDOWN_MS` ago in this tab?
 *
 * In `sessionStorage` rather than a variable because the loop crosses page loads: the callback
 * sends the reader on within the app, but the 401 that follows sends them to `/auth/oidc/login`
 * with a full page load (`flow.ts`). A new tab, or the same tab a minute later, starts clean.
 */
export function signedInRecently(storage: Storage = sessionStorage, now = Date.now()): boolean {
  let at = 0;
  try {
    at = Number(storage.getItem(SIGNED_IN_AT_KEY)) || 0;
  } catch {
    return false;
  }
  return at > 0 && now >= at && now - at < AUTO_SIGN_IN_COOLDOWN_MS;
}

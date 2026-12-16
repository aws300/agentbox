import { isRpcError } from '@/api/errors';
import { createMemo, createRoot, createSignal } from 'solid-js';
import type { Accessor } from 'solid-js';
import { createLatest } from './latest';
import { authClient } from '@/api/client';
import { COOKIE_ENABLED, ROOT_PATH } from '@/config';
import type { Credentials, UserInfo } from './types';
import {
  clearCredentials,
  createCookieMarker,
  isCookieCredentials,
  isTokenExpired,
  loadCredentials,
  saveCredentials,
} from './credentials';
import {
  clearOAuthSession,
  createAuthorizationRequest,
  forgetSignIn,
  markSignedIn,
  readCallbackSession,
  saveReturnUrl,
  signedInRecently,
} from './pkce';
import { LOGOUT_PATH, appPath, loginPath } from './routes';
import { fetchUserInfo, mapUserInfo } from './profile';
import { reportError } from '@/stores/errors';
import {
  guestMode,
  setGuestMode,
  setUnauthenticatedHandler,
} from './session';

export interface StartAuthOptions {
  /**
   * Replace the current history entry instead of adding one. For the AUTOMATIC starts
   * (`/auth/oidc/login`): the page that started the flow is taken out of the history, so the
   * back button on the IdP's form returns to where the reader came from instead of to a page
   * that would send them straight back to the IdP. A click on "Log in" keeps the default, so
   * back returns to the page with the button.
   */
  replace?: boolean;
}

/** How `/auth/oidc/login` ended: go to the destination, the browser is leaving, or show why not. */
export type SignInOutcome = 'signed-in' | 'redirecting' | 'failed';

/** The loop `AUTO_SIGN_IN_COOLDOWN_MS` (`pkce.ts`) describes, in the words the card shows. */
const SIGN_IN_LOOP =
  'Signed in moments ago, but the backend did not accept the session. Not redirecting to the identity provider again automatically.';

export interface AuthStore {
  credentials: Accessor<Credentials | null>;
  userInfo: Accessor<UserInfo | null>;
  userInfoLoaded: Accessor<boolean>;
  /**
   * Why the last `ensureAuthenticated` could not tell who this is, or `null`: the probe failed
   * with something other than `unauthenticated` (no server answered, the backend refused) and
   * nothing else established a session. Not "signed out": nobody knows (`docs/principles.md`, 9.1).
   */
  sessionError: Accessor<unknown>;
  isAuthenticated: () => boolean;
  isAdmin: Accessor<boolean>;
  isLoading: Accessor<boolean>;
  setIsLoading: (value: boolean) => void;
  getAccessToken: () => Promise<string | null>;
  startAuthFlow: (returnUrl?: string, options?: StartAuthOptions) => Promise<boolean>;
  signInTo: (returnUrl: string) => Promise<SignInOutcome>;
  handleCallback: (code: string, state: string) => Promise<boolean>;
  refreshToken: () => Promise<void>;
  logout: () => Promise<void>;
  clearSession: () => void;
  ensureAuthenticated: () => Promise<boolean>;
  refreshUserInfo: () => Promise<UserInfo | null>;
}

function createAuthStore(): AuthStore {
  // `createLatest`, not `createSignal`: this flow reads its own writes back (see latest.ts).
  const [credentials, setCredentials] = createLatest<Credentials | null>(loadCredentials());
  const [userInfo, setUserInfo] = createLatest<UserInfo | null>(null);
  const [isLoading, setIsLoading] = createSignal(false);
  const [userInfoLoaded, setUserInfoLoaded] = createLatest(false);
  const [sessionError, setSessionError] = createLatest<unknown>(null);
  let authFlowTask: Promise<boolean> | null = null;

  const clearSession = (): void => {
    clearCredentials();
    clearOAuthSession();
    setGuestMode(false);
    setCredentials(null);
    setUserInfo(null);
    setUserInfoLoaded(false);
    setSessionError(null);
  };

  const isAuthenticated = (): boolean => {
    const current = credentials();
    if (!current) return false;
    if (isCookieCredentials(current)) return true;
    return !isTokenExpired(current);
  };

  const isAdmin = createMemo((): boolean =>
    userInfo()?.groups.includes('admin') ?? false,
  );

  const loadProfile = async (): Promise<UserInfo | null> =>
    fetchUserInfo(() => authClient.getUserInfo());

  const refreshToken = async (): Promise<void> => {
    const current = credentials();
    // Cookie refresh is performed transparently by the backend middleware.
    if (isCookieCredentials(current)) return;
    if (!current?.refresh_token) throw new Error('No refresh token');

    let data;
    try {
      data = await authClient.token({
        grantType: 'refresh_token',
        refreshToken: current.refresh_token,
      });
    } catch {
      throw new Error('Refresh failed');
    }

    const refreshed: Credentials = {
      token_type: data.tokenType || 'Bearer',
      access_token: data.accessToken || '',
      id_token: data.idToken || current.id_token,
      refresh_token: data.refreshToken || current.refresh_token,
      expires_in: data.expiresIn || 7200,
      sub: data.sub || current.sub,
      expires_at: new Date(Date.now() + (data.expiresIn || 7200) * 1000).toISOString(),
    };
    saveCredentials(refreshed);
    setCredentials(refreshed);
  };

  const getAccessToken = async (): Promise<string | null> => {
    let current = credentials();
    if (!current || isCookieCredentials(current)) return null;
    if (isTokenExpired(current) && current.refresh_token) {
      try {
        await refreshToken();
        current = credentials();
      } catch {
        clearCredentials();
        clearOAuthSession();
        setCredentials(null);
        return null;
      }
    }
    return current?.access_token ?? null;
  };

  /**
   * Begins the redirect. Resolves `true` once the browser has been sent to the IdP, `false` if
   * the backend gave no URL to send it to (reported). Rejects if `Authorize` failed, which
   * `api/rpc.ts` has already reported, or if `sessionStorage` is blocked.
   */
  const startAuthFlow = (returnUrl?: string, options: StartAuthOptions = {}): Promise<boolean> => {
    if (authFlowTask) return authFlowTask;

    let redirectStarted = false;
    const task = (async (): Promise<boolean> => {
      const request = await createAuthorizationRequest(returnUrl, ROOT_PATH);
      const response = await authClient.authorize({
        redirectUri: request.redirectUri,
        codeChallenge: request.challenge,
        state: request.state,
      });
      if (!response.authorizeUrl) {
        reportError({
          error: 'no_authorize_url',
          error_description: 'The backend returned no authorization URL, so the sign-in cannot start.',
        });
        return false;
      }
      redirectStarted = true;
      if (options.replace) window.location.replace(response.authorizeUrl);
      else window.location.href = response.authorizeUrl;
      return true;
    })();
    authFlowTask = task;

    const release = (): void => {
      if (authFlowTask === task) authFlowTask = null;
    };
    // Once navigation starts, keep the fulfilled task latched until this page
    // unloads so a late 401 cannot replace the callback's PKCE state.
    void task.then((): void => {
      if (!redirectStarted) release();
    }, release);
    return task;
  };

  const handleCallback = async (code: string, state: string): Promise<boolean> => {
    const callback = readCallbackSession(state, ROOT_PATH);
    if (!callback) {
      reportError({
        error: 'invalid_state',
        error_description:
          'The sign-in response does not match a pending sign-in in this browser (expired or opened in another tab). Please sign in again.',
      });
      return false;
    }

    let data;
    try {
      data = await authClient.token({
        grantType: 'authorization_code',
        code,
        redirectUri: callback.redirectUri,
        codeVerifier: callback.verifier,
      });
    } catch (error: unknown) {
      // The visitor has no credentials yet, so the transport does not report
      // a 401 here by itself; a failed code exchange must still be visible.
      reportError(error);
      return false;
    }

    setGuestMode(false);
    const nextCredentials: Credentials = COOKIE_ENABLED
      ? createCookieMarker(data.sub || '')
      : {
          token_type: data.tokenType || 'Bearer',
          access_token: data.accessToken || '',
          id_token: data.idToken || '',
          refresh_token: data.refreshToken || '',
          expires_in: data.expiresIn || 7200,
          sub: data.sub || '',
          expires_at: new Date(Date.now() + (data.expiresIn || 7200) * 1000).toISOString(),
        };

    saveCredentials(nextCredentials);
    setCredentials(nextCredentials);
    clearOAuthSession();

    // Set-Cookie may not be observable by an immediate follow-up request.
    // The destination page hydrates UserInfo once in Cookie mode.
    if (!COOKIE_ENABLED) {
      try {
        const info = await loadProfile();
        if (info) setUserInfo(info);
      } catch (error: unknown) {
        // e.g. 403: signed in, but not in an allowed group.
        reportError(error);
        clearSession();
        return false;
      } finally {
        setUserInfoLoaded(true);
      }
    }

    saveReturnUrl(callback.returnUrl);
    markSignedIn();
    return true;
  };

  const logout = async (): Promise<void> => {
    if (guestMode) {
      clearSession();
      window.location.href = ROOT_PATH + '/';
      return;
    }

    const current = credentials();
    const idToken = current && !isCookieCredentials(current)
      ? (current.id_token ?? current.access_token ?? '')
      : '';
    clearSession();
    forgetSignIn();

    try {
      const redirectUri = window.location.origin + ROOT_PATH + LOGOUT_PATH;
      const response = await authClient.logout({ redirectUri, idTokenHint: idToken });
      if (response.logoutUrl) {
        window.location.href = response.logoutUrl;
        return;
      }
    } catch {
      // Fall through to `/`, which is public.
    }
    window.location.href = ROOT_PATH + '/';
  };

  /**
   * Who is this? Asked of the server first (`GetUserInfo`); a stored credential is the fallback.
   * Settles `userInfoLoaded`, and `sessionError` when the answer is not "signed in" because the
   * probe FAILED rather than answered: a failed read is never shown as "signed out".
   */
  const ensureAuthenticated = async (): Promise<boolean> => {
    const probeFailure: { error: unknown } = { error: null };
    let outcome: unknown = null;
    try {
      const signedIn = await probeSession(probeFailure);
      outcome = signedIn ? null : probeFailure.error;
      return signedIn;
    } catch (error: unknown) {
      outcome = probeFailure.error ?? (isRpcError(error, 'unauthenticated') ? null : error);
      throw error;
    } finally {
      // Both in one flush, so no frame shows "answered" without the failure beside it.
      setSessionError(outcome);
      setUserInfoLoaded(true);
    }
  };

  const probeSession = async (probeFailure: { error: unknown }): Promise<boolean> => {
    try {
      const probe = await authClient.getUserInfo();
      if (probe.sub === 'guest') {
        clearCredentials();
        clearOAuthSession();
        setCredentials(null);
        setGuestMode(true);
        setUserInfo({ sub: 'guest', name: '', email: '', picture: '', groups: [] });
        return true;
      }

      setGuestMode(false);
      setUserInfo(mapUserInfo(probe));
      // A valid server cookie can outlive/recreate the browser marker.
      if (!credentials() && COOKIE_ENABLED) {
        const marker = createCookieMarker(probe.sub || '');
        saveCredentials(marker);
        setCredentials(marker);
      }
      return true;
    } catch (error: unknown) {
      // The probe's 401 always reaches us (`RpcOptions.probe`): nobody is signed in.
      // Anything else is a failure to ask, kept for `sessionError` unless a stored
      // credential below establishes the session after all.
      if (!isRpcError(error, 'unauthenticated')) probeFailure.error = error;
      // Remove a stale Cookie marker immediately.
      if (
        isRpcError(error, 'unauthenticated') &&
        isCookieCredentials(credentials())
      ) {
        clearCredentials();
        setCredentials(null);
        setUserInfo(null);
      }
    }

    const current = credentials();
    if (isCookieCredentials(current)) return false;
    if (current && !isTokenExpired(current)) {
      const info = await loadProfile();
      if (info) setUserInfo(info);
      return true;
    }
    if (current?.refresh_token) {
      try {
        await refreshToken();
        const fresh = credentials();
        if (fresh) {
          const info = await loadProfile();
          if (info) setUserInfo(info);
        }
        return true;
      } catch {
        // Fall through to unauthenticated.
      }
    }
    return false;
  };

  /**
   * `/auth/oidc/login`'s decision: make sure the reader is signed in, so they can be sent to
   * `returnUrl` (an app path the caller has already passed through `safeReturnUrl`).
   *
   *   - **signed in, or a guest-mode backend**: `signed-in`, go straight there;
   *   - **nobody**: start the OIDC redirect, which comes back to `returnUrl` through the
   *     callback (`redirecting`);
   *   - **it cannot start**: `failed`, and the reason is on the error channel.
   *
   * "Signed in" is asked of the SERVER (`ensureAuthenticated`), not read off the stored
   * credential: a token that has not expired locally can still be one the backend refuses
   * (revoked, or signed by a rotated key), and sending the reader on with it ends on a page
   * whose first call fails. A refused credential (`unauthenticated`) is dropped and replaced by
   * a fresh sign-in. Any other failure is the backend being unwell, which a new token would not
   * fix: that is `failed`, and the credential is kept.
   *
   * The automatic redirect is refused within `AUTO_SIGN_IN_COOLDOWN_MS` of a completed sign-in
   * (`pkce.ts`): that is not a reader whose session ended, it is a loop.
   */
  const signInTo = async (returnUrl: string): Promise<SignInOutcome> => {
    let signedIn: boolean;
    try {
      signedIn = await ensureAuthenticated();
    } catch (error: unknown) {
      if (!isRpcError(error, 'unauthenticated')) {
        // An RpcError is on the error channel already (`api/rpc.ts`); anything else is not.
        if (!isRpcError(error)) reportError(error);
        return 'failed';
      }
      clearSession();
      signedIn = false;
    }
    if (signedIn) return 'signed-in';
    // The probe failed, so whether the reader is signed in is unknown; a sign-in would not fix
    // the backend. `failed`, with the reason on the error channel (`api/rpc.ts` put it there).
    if (sessionError()) return 'failed';

    if (signedInRecently()) {
      reportError({ error: 'sign_in_loop', error_description: SIGN_IN_LOOP });
      return 'failed';
    }
    try {
      return (await startAuthFlow(returnUrl, { replace: true })) ? 'redirecting' : 'failed';
    } catch (error: unknown) {
      if (!isRpcError(error)) reportError(error);
      return 'failed';
    }
  };

  const refreshUserInfo = async (): Promise<UserInfo | null> => {
    if (guestMode) return userInfo();
    const current = credentials();
    if (!current) return null;
    if (!isCookieCredentials(current) && isTokenExpired(current)) return null;

    try {
      const info = await loadProfile();
      if (info) setUserInfo(info);
      return info;
    } catch (error: unknown) {
      if (isRpcError(error, 'unauthenticated')) {
        clearCredentials();
        setCredentials(null);
        setUserInfo(null);
      }
      return null;
    } finally {
      setUserInfoLoaded(true);
    }
  };

  return {
    credentials,
    userInfo,
    userInfoLoaded,
    sessionError,
    isAuthenticated,
    isAdmin,
    isLoading,
    setIsLoading,
    getAccessToken,
    startAuthFlow,
    signInTo,
    handleCallback,
    refreshToken,
    logout,
    clearSession,
    ensureAuthenticated,
    refreshUserInfo,
  };
}

export const authStore: AuthStore = createRoot(() => createAuthStore());

/**
 * What a 401 from any call but the probe does (`transport.ts` has already left guest mode and
 * the `/auth/*` pages out): the session is over, so it is cleared, and the reader goes through
 * `/auth/oidc/login` with this URL as the destination, so they come back to the same path,
 * query and hash once signed in.
 *
 * The login route makes the decision, not this handler: it owns the one redirect, its failure
 * and the loop guard (`signInTo`), so a 401 and a sign-in link cannot behave differently.
 * `replace`, so the back button does not return to a page that would 401 straight away again.
 * A full page load, because this runs outside the router.
 */
setUnauthenticatedHandler((): Promise<void> => {
  authStore.clearSession();
  const { pathname, search, hash } = window.location;
  window.location.replace(ROOT_PATH + loginPath(appPath(pathname, ROOT_PATH) + search + hash));
  return Promise.resolve();
});

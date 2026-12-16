import { ROOT_PATH } from '@/config';
import { isRpcError } from '@/api/errors';
import { bearerToken, loadCredentials } from './credentials';
import { appPath, isAuthPath } from './routes';
import { guestMode, runUnauthenticatedHandler } from './session';

/** `Authorization` for the current mode: none in guest or Cookie mode, else the Bearer token. */
export function authorizationHeader(): string | null {
  if (guestMode) return null;
  const token = bearerToken(loadCredentials());
  return token ? `Bearer ${token}` : null;
}

/** Is the browser on one of the `/auth/*` pages (`routes.ts`, `isAuthPath`)? */
export function isOnAuthPath(pathname = window.location.pathname): boolean {
  return isAuthPath(appPath(pathname, ROOT_PATH));
}

/**
 * Runs the registered 401 handler (clear the session, go to `/auth/oidc/login` with this page
 * as the destination) and reports whether it consumed the error. This is what makes a page that
 * calls the backend a protected page: its first call answers 401 for a visitor with no session,
 * or for one whose session ran out, and the browser leaves to sign in and comes back to the
 * same URL. Not on an `/auth/*` page, whose caller has to see the failure (the login page is
 * also mid-way through writing the PKCE verifier a cleared session would wipe), and never for
 * the session probe, which `api/rpc.ts` does not send here (`RpcOptions.probe`). Concurrent 401s
 * share ONE handler run: see `session.ts`.
 */
export async function handleUnauthenticated(error: unknown): Promise<boolean> {
  if (guestMode || !isRpcError(error, 'unauthenticated') || isOnAuthPath()) {
    return false;
  }
  return runUnauthenticatedHandler();
}

/**
 * Whether an RPC error should reach the global error channel. Skipped: a 401 for a visitor
 * who never signed in, and `unimplemented`, which the backend uses to signal "auth disabled" /
 * "IRSA not configured" and pages handle themselves.
 */
export function shouldReportError(error: unknown, hasCredentials: boolean): boolean {
  if (!isRpcError(error)) return true;
  if (error.code === 'unimplemented') return false;
  if (error.code === 'unauthenticated' && !hasCredentials) return false;
  return true;
}

import { playgroundClient } from '@/api/client';
import { authStore } from '@/auth/flow';
import { isGuestMode } from '@/auth/session';
import { createSubmit, failureOf, type SubmitError } from '@/lib/createSubmit';
import { errorStore } from '@/stores/errors';

/**
 * The signed-in person, as the bar and the page read them: a thin view over the OIDC
 * coordinator (`auth/flow.ts`), which owns the credentials, the profile request and the two
 * redirects. Everything here is derived, nothing is copied, so the avatar appears the moment
 * `GetUserInfo` answers and goes the moment the session is cleared.
 *
 *     userStore.user()            // the person, or null while nobody is signed in
 *     userStore.failure()         // why nobody knows who this is, or undefined
 *     await userStore.signIn()    // "Log in": settles when Authorize has answered
 *     await userStore.signOut()   // "Log out": settles when Logout has answered
 *
 * Four states, and the bar draws each differently:
 *   - not `ready()` yet: the session has not been asked for, or is being asked again; the bar
 *     draws the avatar's plate, so a signed-in reader never sees a "Log in" pill flash before
 *     their avatar;
 *   - `failure()`: the question could not be asked (no server answered, the backend refused).
 *     Nobody knows who this is, so it is NOT drawn as "signed out" (`docs/principles.md`, 9.1):
 *     the bar keeps the plate and the page says the failure with "Try again" (`recheck`);
 *   - `user()` is null: nobody is signed in; the pill;
 *   - `user()`: the avatar. `guest` marks a backend that runs with auth disabled (it answers
 *     `GetUserInfo` with `sub: "guest"`): there is an identity to draw and nothing to log out of.
 *
 * `signIn` and `signOut` are REQUESTS, the shape the bar expects (`createSubmit`
 * in `components/layout/Shell.tsx`, `docs/principles.md` 1.3 and 9): a promise that rejects when
 * the request fails, so the bar draws the press busy and says a failure with "Try again". Busy
 * lasts until the answer and no longer: the browser leaving for the IdP is what follows it.
 */

export interface UserInfo {
  name: string;
  email?: string;
  /** The IdP's photo, when it sends one. The avatar shows it over the initials once it loads. */
  picture?: string;
  /** The backend has auth disabled: everyone is this user, and there is no session to end. */
  guest?: boolean;
}

const GUEST: UserInfo = Object.freeze({ name: 'Guest', guest: true });

function user(): UserInfo | null {
  if (isGuestMode()) return GUEST;
  const info = authStore.userInfo();
  if (!info) return null;
  return {
    name: info.name || info.email || info.sub,
    email: info.email || undefined,
    picture: info.picture || undefined,
  };
}

let loading: Promise<void> | undefined;

/**
 * Asks the backend who this is, once per page load however many callers ask. An anonymous
 * visitor's answer is a 401, which is the expected answer on a public page and is neither
 * redirected on nor reported (`auth/transport.ts`). Anything else that fails is already on the
 * error channel when this settles, so it never rejects.
 */
function load(): Promise<void> {
  loading ??= authStore.ensureAuthenticated().then(
    () => undefined,
    () => undefined,
  );
  return loading;
}

/**
 * "Try again" after a failed probe: asks the session again, as a request (busy from the press, the
 * failure no sooner than 600ms after it). The error the failed probe put on the error channel is
 * cleared at the press, as a retry's own failure will say it again.
 */
const recheck = createSubmit(async () => {
  errorStore.clear();
  loading = undefined;
  await load();
  const error = authStore.sessionError();
  if (error) throw error;
});

/** Why the session could not be asked, while it is not being asked again. */
function failure(): SubmitError | undefined {
  if (recheck.busy()) return undefined;
  const error = authStore.sessionError();
  return error ? failureOf(error) : undefined;
}

/**
 * "Log in" from the bar. One RPC (`Authorize`) for the IdP's URL, then the browser leaves.
 * A failure rejects, and the bar says it above the page with "Try again"; what the RPC also put on
 * the error channel is taken back off it, so the card does not say the same failure a second time.
 * A link that should sign the reader in and come back is `loginPath(…)` (`auth/routes.ts`), the
 * `/auth/oidc/login` route.
 */
async function signIn(returnUrl?: string): Promise<void> {
  errorStore.clear();
  let started: boolean;
  try {
    started = await authStore.startAuthFlow(returnUrl);
  } catch (err) {
    errorStore.clear();
    throw err;
  }
  if (!started) {
    /* `no_authorize_url`: the flow published it; say it at the bar instead. */
    const reason = errorStore.last()?.error_description;
    errorStore.clear();
    throw new Error(reason || 'The sign-in could not start.');
  }
  /* `Authorize` answered and the browser is leaving: what follows the answer does not hold the
     pill busy. A second press meanwhile starts nothing (`startAuthFlow` stays latched). */
}

/** How long the sign-out waits for the reader's boxes to be closed, in ms. */
export const CLOSE_BEFORE_SIGN_OUT_MS = 10_000;

/**
 * "Log out" from the menu: closes what the reader's conversations have open in agentbox, then
 * clears the session and leaves through the IdP's end-session endpoint when there is one, else
 * for `/`.
 *
 * The close comes FIRST, while there is still a session to ask with: the backend closes the
 * boxes with the reader's own delegated access, which ends with the session. It is waited for,
 * for a bounded time, and never holds the sign-out back: when it fails (no server answered, the
 * session had already expired) the reader is signed out all the same and agentbox closes what
 * is left after its idle timeout. A 401 here is an answer, not a reason to start a sign-in
 * (`probe`).
 *
 * The sign-out itself does not fail: a failed `Logout` RPC still lands on `/`, signed out, since
 * the local session is cleared first.
 */
async function signOut(): Promise<void> {
  try {
    await playgroundClient.closeAllBoxes({ probe: true, handled: () => true, signal: AbortSignal.timeout(CLOSE_BEFORE_SIGN_OUT_MS) });
  } catch {
    /* Left to agentbox's idle timeout. */
  }
  await authStore.logout();
}

export const userStore = {
  user,
  /**
   * The session has been asked for and ANSWERED: who this is, or nobody. False before the first
   * answer, while it is asked again, and when the asking failed (`failure()`).
   */
  ready: (): boolean => authStore.userInfoLoaded() && !authStore.sessionError() && !recheck.busy(),
  failure,
  recheck,
  load,
  signIn,
  signOut,
};

import { authStore } from '@/auth/flow';
import { isGuestMode } from '@/auth/session';
import { errorStore } from '@/stores/errors';

/**
 * The signed-in person, as the bar and the page read them: a thin view over the OIDC
 * coordinator (`auth/flow.ts`), which owns the credentials, the profile request and the two
 * redirects. Everything here is derived, nothing is copied, so the avatar appears the moment
 * `GetUserInfo` answers and goes the moment the session is cleared.
 *
 *     userStore.user()            // the person, or null while nobody is signed in
 *     await userStore.signIn()    // "Log in": resolves only if the browser comes back (bfcache)
 *     await userStore.signOut()   // "Log out": the same
 *
 * Three states, and the bar draws each differently:
 *   - not `ready()` yet: the session has not been asked for; the bar draws the avatar's plate,
 *     so a signed-in reader never sees a "Log in" pill flash before their avatar;
 *   - `user()` is null: nobody is signed in; the pill;
 *   - `user()`: the avatar. `guest` marks a backend that runs with auth disabled (it answers
 *     `GetUserInfo` with `sub: "guest"`): there is an identity to draw and nothing to log out of.
 *
 * `signIn` and `signOut` are REQUESTS, the shape the bar expects (`createSubmit`
 * in `components/layout/Shell.tsx`, `docs/principles.md` 3): a promise that rejects when the
 * request fails, so the bar draws the press busy and says a failure with "Try again".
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
 * The browser is leaving for the IdP: what the press was for has happened, and the button stays
 * busy until the page is gone. It settles only if this page is shown again from the back/forward
 * cache, so the bar is not left spinning on a page the reader came back to.
 */
const leaving = (): Promise<void> =>
  new Promise((resolve) => window.addEventListener('pageshow', () => resolve(), { once: true }));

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
  await leaving();
}

/**
 * "Log out" from the menu: clears the session and leaves through the IdP's end-session endpoint
 * when there is one, else for `/`. It does not fail (a failed `Logout` RPC still lands on `/`,
 * signed out), so it only waits for the browser to leave.
 */
async function signOut(): Promise<void> {
  await authStore.logout();
  await leaving();
}

export const userStore = {
  user,
  /** The session has been asked for and answered; before that, nobody knows who this is. */
  ready: (): boolean => authStore.userInfoLoaded(),
  load,
  signIn,
  signOut,
};

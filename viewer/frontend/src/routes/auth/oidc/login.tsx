import { onSettled } from 'solid-js';
import { defineFileRoute } from '@solidjs/router/fs';
import { useNavigate, useSearchParams } from '@solidjs/router';
import { authStore } from '@/auth/flow';
import { safeReturnUrl } from '@/auth/routes';
import { t } from '@/stores/i18n';
import { paths } from '@/router';

/**
 * `/auth/oidc/login?redirect_uri=/settings`: make sure the reader is signed in, then go there.
 *
 * Two kinds of visitor arrive here: someone who followed a sign-in link (`loginPath(…)` in
 * `auth/routes.ts` builds one), and a page whose call answered 401, which the transport sends
 * here with that page as the destination (`auth/flow.ts`, the unauthenticated handler). The
 * decision is `authStore.signInTo`:
 *   - already signed in (asked of the server), or a guest-mode backend: straight to the
 *     destination;
 *   - not signed in: the OIDC redirect starts, replacing this page in the history, and
 *     `/auth/oidc/callback` comes back to the destination, which travels in the OIDC `state`;
 *   - the redirect cannot start, or would be a loop: `/`, WITH the reason in the card, as every
 *     failed sign-in ends (`callback.tsx`). The "Log in" pill there is the retry.
 *
 * `redirect_uri` is an APP PATH, not the OAuth redirect URI, which is always the callback (that
 * is what the IdP has registered). It is reduced to a same-origin path that is not under
 * `/auth` (`safeReturnUrl`); anything else becomes `/`, silently, because a sign-in link with a
 * bad destination is still a good sign-in link. A repeated key yields an array; the first value
 * is the one.
 *
 * It runs once, on mount (`onSettled`), as the callback does: two starts would each write a
 * PKCE verifier and a CSRF nonce to `sessionStorage`, and the IdP would come back with the state
 * of whichever lost.
 */
export const route = defineFileRoute('/auth/oidc/login', { info: { title: 'auth.signingIn' } });

export default function AuthLogin() {
  const navigate = useNavigate();
  const [params] = useSearchParams();

  onSettled(() => {
    const raw = params.redirect_uri;
    const target = safeReturnUrl(Array.isArray(raw) ? raw[0] : raw, window.location.origin);

    void authStore.signInTo(target).then((outcome) => {
      // `target` is base-relative, so the router resolves it; `replace`, so the back button
      // does not bounce through this page.
      if (outcome === 'signed-in') navigate(target, { replace: true });
      else if (outcome === 'failed') navigate(paths(), { resolve: false, replace: true });
    });
  });

  return (
    <div class="grid flex-1 place-items-center" role="status">
      <p class="text-sm text-ink-3">{t('auth.signingIn')}</p>
    </div>
  );
}

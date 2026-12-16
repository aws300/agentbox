import { onSettled } from 'solid-js';
import { defineFileRoute } from '@solidjs/router/fs';
import { useNavigate, useSearchParams } from '@solidjs/router';
import { authStore } from '@/auth/flow';
import { OAUTH_RETURN_URL_KEY } from '@/auth/pkce';
import { safeReturnUrl } from '@/auth/routes';
import { reportError } from '@/stores/errors';
import { t } from '@/stores/i18n';
import { paths } from '@/router';

/**
 * `/auth/oidc/callback`: where the IdP sends the browser back with `?code=&state=`.
 *
 * This URL is registered with the IdP as the redirect URI (`auth/pkce.ts` builds it), so it must
 * not move. Every way the sign-in can fail here ends on `/` WITH the reason in the card:
 *   - the IdP reports the failure on the redirect itself (`?error=access_denied&error_description=…`,
 *     RFC 6749 §4.1.2.1) instead of returning a code;
 *   - the `state` does not match a pending sign-in in this browser (`invalid_state`, reported by
 *     `handleCallback`);
 *   - the code exchange or the first profile read fails (reported by `handleCallback`, including
 *     a 403 from the backend's group rules).
 */
export const route = defineFileRoute('/auth/oidc/callback', { info: { title: 'auth.signingIn' } });

export default function AuthCallback() {
  const navigate = useNavigate();
  const [params] = useSearchParams();
  const param = (name: string): string | undefined => {
    const value = params[name];
    return Array.isArray(value) ? value[0] : value;
  };

  onSettled(() => {
    void (async (): Promise<void> => {
      const oauthError = param('error');
      if (oauthError) {
        reportError({
          error: oauthError,
          error_description: param('error_description') || t('auth.idpRejected'),
        });
        navigate(paths(), { resolve: false, replace: true });
        return;
      }

      const code = param('code');
      const state = param('state');
      if (!code || !state) {
        navigate(paths(), { resolve: false, replace: true });
        return;
      }

      if (await authStore.handleCallback(code, state)) {
        // Base-relative (`pkce.ts` strips ROOT_PATH), so the router resolves it. `readCallbackSession`
        // has already reduced it to a same-origin app path; checked again because it is read back
        // from storage, and navigating to it is the one place an open redirect would happen.
        const returnUrl = safeReturnUrl(sessionStorage.getItem(OAUTH_RETURN_URL_KEY) ?? '/', window.location.origin);
        sessionStorage.removeItem(OAUTH_RETURN_URL_KEY);
        navigate(returnUrl, { replace: true });
      } else {
        navigate(paths(), { resolve: false, replace: true });
      }
    })();
  });

  return (
    <div class="grid flex-1 place-items-center" role="status">
      <p class="text-sm text-ink-3">{t('auth.signingIn')}</p>
    </div>
  );
}

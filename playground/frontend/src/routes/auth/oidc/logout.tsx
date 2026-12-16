import { onSettled } from 'solid-js';
import { defineFileRoute } from '@solidjs/router/fs';
import { useNavigate } from '@solidjs/router';
import { authStore } from '@/auth/flow';
import { isGuestMode } from '@/auth/session';
import { ROOT_PATH } from '@/config';
import { t } from '@/stores/i18n';
import { paths } from '@/router';

/**
 * `/auth/oidc/logout`: the IdP's post-logout redirect (`post_logout_redirect_uri`).
 *
 * Clears what is left of the session and lands on `/`, which is public. It deliberately does not
 * restart the sign-in: the IdP would bounce straight back into a session, the opposite of what
 * "log out" means. A guest goes through a full page load so guest mode is detected again.
 */
export const route = defineFileRoute('/auth/oidc/logout', { info: { title: 'auth.signingOut' } });

export default function AuthLogout() {
  const navigate = useNavigate();

  onSettled(() => {
    const wasGuest = isGuestMode();
    authStore.clearSession();
    if (wasGuest) {
      window.location.href = `${ROOT_PATH}/`;
      return;
    }
    navigate(paths(), { resolve: false, replace: true });
  });

  return (
    <div class="grid flex-1 place-items-center" role="status">
      <p class="text-sm text-ink-3">{t('auth.signingOut')}</p>
    </div>
  );
}

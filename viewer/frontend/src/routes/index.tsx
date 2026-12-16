import { Show } from 'solid-js';
import { defineFileRoute } from '@solidjs/router/fs';
import { errorStore } from '@/stores/errors';
import { userStore } from '@/stores/user';
import { t } from '@/stores/i18n';

/**
 * `/`: where a reader lands who came without a view link, and where every failed sign-in ends
 * (`routes/auth/oidc/callback.tsx` sends the reader here with the reason on the error channel).
 *
 * It is PUBLIC and asks the backend for nothing: the page of this app is `/view/:ref`
 * (`routes/view/[ref].tsx`), and all this one can say is how to get there. One card in the
 * centre of what the bar leaves, which none of the skeleton shapes pictures, so it names none.
 */
export const route = defineFileRoute('/', { info: { title: 'page.hello' } });

export default function Home() {
  return (
    <div class="grid flex-1 place-items-center py-6">
      <div class="w-full max-w-sm rounded-card squircle surface-card p-5 md:p-6">
        <h1 class="text-lg font-semibold">{t('page.hello')}</h1>
        <p class="mt-1 text-sm text-ink-2">{t('page.intro')}</p>
        {/* Said only once the session has answered "nobody": a probe that has not answered, or
            that failed, is not "signed out" (`docs/principles.md`, 9.1). */}
        <Show when={userStore.ready() && !userStore.user()}>
          <p class="mt-1 text-sm text-ink-2">{t('page.signedOut')}</p>
        </Show>

        {/* The last error, in the backend's own words: its name and number, then its
            description, then the identity provider's error when the backend wrapped one. Not
            translated: a message that has been through a dictionary cannot be searched for. */}
        <Show when={errorStore.last()}>
          {(error) => (
            <div class="mt-4 rounded-2xl bg-fail/10 p-3 text-sm text-fail-ink" role="alert">
              <p class="font-semibold break-all">
                {error().error}
                <Show when={error().error_code !== undefined}> ({error().error_code})</Show>
              </p>
              <p class="mt-0.5 break-words">
                {error().error_description}
                <Show when={error().cause}> · {error().cause}</Show>
              </p>
            </div>
          )}
        </Show>
      </div>
    </div>
  );
}

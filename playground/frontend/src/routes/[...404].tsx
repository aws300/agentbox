import { defineFileRoute } from '@solidjs/router/fs';
import { httpStatus } from '@solidjs/web';
import { paths } from '@/router';
import { t } from '@/stores/i18n';

/**
 * The catch-all: an address no other route matches. It says the place is not there and links to
 * one that is (`docs/principles.md`, 9.4), so a mistyped or out-of-date address is never an
 * empty page under the bar. Any address matched by another route file goes to that file; this
 * one takes only what is left.
 *
 * One card in the centre, as the home page is, so it names no skeleton. The way home is a link,
 * not a button, because it goes to a place (4.1); it wears the ink pill of `Button` so it reads
 * as the page's one action. `paths()` carries the router's base.
 *
 * The file server answers every address with the one document (`page-fallback` in the
 * `Dockerfile`), so the status a browser sees is 200; `httpStatus(404)` is what a server that
 * renders per address (the prerender here) answers instead.
 */
export const route = defineFileRoute('/*404', {
  info: { title: 'notFound.title' },
  preload: () => httpStatus(404),
});

export default function NotFound() {
  return (
    <div class="grid flex-1 place-items-center py-6">
      <div class="squircle surface-card flex w-full max-w-sm flex-col items-start gap-4 rounded-card p-5 md:p-6">
        <div>
          <h1 class="text-lg font-semibold">{t('notFound.title')}</h1>
          <p class="mt-1 text-sm text-ink-2">{t('notFound.description')}</p>
        </div>
        <a
          href={paths()}
          class="press inline-flex h-11 shrink-0 items-center justify-center rounded-full bg-ink px-5 text-sm font-semibold text-surface"
        >
          {t('notFound.home')}
        </a>
      </div>
    </div>
  );
}

import { pageRoutes } from 'virtual:file-routes';
import { createRouter } from '@solidjs/router';
import { fileRoutes } from '@solidjs/router/fs';
import { ROOT_PATH } from '@/config';
import type { SkeletonKind } from '@/components/ui/Skeleton';
import type { MessageKey } from '@/stores/i18n';

/**
 * What a route file may say about its page, in its `route` export.
 *
 *   - `title`: the page's name, a dictionary key. `Shell` writes it into the document's title in
 *     the reader's language; the page draws the same words as its heading (`docs/principles.md`,
 *     1.6). A page that names none has the app's name alone.
 *   - `skeleton`: the shape that pictures the page while it is not there
 *     (`components/ui/Skeleton.tsx`); a page none pictures names none.
 *
 *     // src/routes/users.tsx
 *     export const route = defineFileRoute('/users', { info: { title: 'users.title', skeleton: 'rows' } });
 *
 * The `route` export is bundled with the router, not with the page, so the skeleton is known
 * before the page's code is, and so is the title.
 */
declare module '@solidjs/router' {
  interface RouteInfo {
    title?: MessageKey;
    skeleton?: SkeletonKind;
  }
}

/**
 * The router, built from the files under `src/routes/`: a page is added by adding a file.
 *
 * `base` is where the app is mounted. `ROOT_PATH` is the sub-path the gateway serves it under,
 * known only when the pod starts (`config.ts`); a build-time `VITE_BASE` is the other way
 * to move an app, and its `BASE_URL` loses its trailing slash here: it always ends in one and
 * the router wants none, or every path gains a double slash and matches nothing.
 *
 * `paths` are typed builders from the generated `file-routes.d.ts`, so a link to a page that does
 * not exist does not compile. Every `paths.*()` already carries the base, so a call site
 * navigates to one with `{ resolve: false }`.
 */
export const Router = createRouter({
  base: ROOT_PATH || import.meta.env.BASE_URL.replace(/\/$/, ''),
  routes: fileRoutes(pageRoutes),
});

export const { paths } = Router;

/** The skeleton the page at an address names, or `undefined`: what `Shell` shows while it waits. */
export const skeletonOf = (pathname: string): SkeletonKind | undefined => Router.match(pathname).at(-1)?.info?.skeleton;

/** The title key the page at an address names, or `undefined`. */
export const titleOf = (pathname: string): MessageKey | undefined => Router.match(pathname).at(-1)?.info?.title;

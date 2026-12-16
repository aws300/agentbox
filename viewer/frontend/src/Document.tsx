import type { ParentProps } from 'solid-js';
import { ICON_FONT } from '@/generated/icon-font';
import { SHELL_COLUMN } from '@/components/layout/column';
import { SKELETONS, Skeleton } from '@/components/ui/Skeleton';
import { launchScript, type LaunchRoute } from '@/lib/launch';
import { APP_NAME } from '@/lib/title';
import { Router } from './router';

/**
 * The document: this app's `index.html`, written as a component and prerendered at build time
 * into `dist/client/index.html` by `@solidjs/vite-plugin`.
 *
 * Because it is a component, Vite's `transformIndexHtml` never runs (`finishDocument` in
 * `vite.config.ts` does that work), a hand-written URL is not rebased for `VITE_BASE` (so every
 * path goes through `asset()`), and `props.children` IS the app, with no root div to mount into.
 *
 * A `<style>` written here may not use a CLASS selector: the build compresses class names and
 * nothing rewrites a stylesheet held in a string. Select by id or element;
 * `scripts/check-classes.mjs` fails the shipped document if one appears.
 */

/** `BASE_URL` always ends in `/`, so a path here must not start with one. */
const asset = (p: string) => `${import.meta.env.BASE_URL}${p}`;

/**
 * Deploy-time configuration, read by `src/config.ts`: three `<meta>` tags whose values are
 * PLACEHOLDERS. The image's entrypoint (`Dockerfile`) replaces each with `sed` when the pod
 * starts, from the chart's env vars, so one image serves every environment. The placeholders
 * must reach the prerendered `index.html` as these exact strings (`sed` matches them byte for
 * byte), and `config.ts` reads a value still starting with `__` as "not set", which is what
 * `vite dev` sees.
 *
 * Metas and not an assignment to `window`, for the reason in the note below: this document
 * carries no code of its own.
 */
const CONFIG = {
  'app-backend-url': '__BACKEND_URL_PLACEHOLDER__',
  'app-root-path': '__ROOT_PATH_PLACEHOLDER__',
  'app-dcv-sdk-path': '__DCV_SDK_PATH_PLACEHOLDER__',
} as const;

/**
 * The first paint is the LAUNCH: the page's frame (the column, the bar's place and the avatar's)
 * and the skeleton of the page at the address, in the reader's mode, before the bundle has run
 * (`lib/launch.ts`, `docs/principles.md` 1.1). Every shape of skeleton is in the markup and none
 * is shown; the stylesheet shows the one the root names.
 *
 * Two in-page scripts run before it, both BEFORE the launch's markup, so the first frame is
 * already right: `PREPAINT` below sets `dark` or `light` on the root from `app-theme-mode`, else
 * the system (the lines `stores/theme.ts` runs again when the bundle arrives); `launchScript`
 * names the address's skeleton on the root. The build moves the two into ONE classic script file
 * (`finishDocument` in `vite.config.ts`), so the document ships no script of its own and
 * `script-src 'self'` needs no hash or nonce; the first paint waits for that one small request,
 * not for the bundle.
 *
 * (The comments here say "in-page" because Tailwind reads comments under `src/` and the usual
 * word for such a script is one of its utilities; `check-classes` would fail the rule it makes.)
 *
 * Before that file has run, and with script off, `<meta name="color-scheme">` and the sheet's
 * rule for a root with neither class keep the ground in the system's scheme.
 */
const PREPAINT = `(function(){try{var m=localStorage.getItem('app-theme-mode'),r=document.documentElement,d=m==='dark'||(m!=='light'&&matchMedia('(prefers-color-scheme: dark)').matches);r.classList.toggle('dark',d);r.classList.toggle('light',!d)}catch(e){}})();`;

/** The router's base, with no trailing slash, which is how the address is read against it. */
const BASE = import.meta.env.BASE_URL.replace(/\/$/, '');

type Route = { path?: string; info?: { skeleton?: string }; children?: unknown };

/** Every route's pattern with the skeleton its page names, a parent's path before its children's. */
const launchRoutes = (routes: readonly Route[], under = ''): LaunchRoute[] =>
  routes.flatMap((route) => {
    const pattern = `${under}/${route.path ?? ''}`.replace(/\/+/g, '/').replace(/(.)\/$/, '$1');
    const children = Array.isArray(route.children) ? launchRoutes(route.children as Route[], pattern) : [];
    return [[pattern, route.info?.skeleton ?? ''] as const, ...children];
  });

/**
 * What a reader with script off is told, since the launch is all they are drawn and the page never
 * comes. In its own `<noscript>`, where the page's first card would be: under the bar (60px on a
 * phone, 76 from `md`, and the column's 4px), in the column's gutters (12px, 16 from `md`, 24 from
 * `lg`, the column 100rem at most). Its look is the stylesheet's classes (light: the mode is
 * `PREPAINT`'s, which does not run); its PLACE is a rule by id, which the class-renaming build
 * leaves alone. With script on, a `<noscript>`'s content is never parsed.
 */
const NOSCRIPT_PLACE =
  '#noscript-note{position:fixed;z-index:50;left:12px;right:12px;top:calc(64px + env(safe-area-inset-top));max-width:calc(100rem - 48px);margin-inline:auto}@media (min-width:48rem){#noscript-note{left:16px;right:16px;top:80px}}@media (min-width:64rem){#noscript-note{left:24px;right:24px}}';

export default function Document(props: ParentProps) {
  return (
    <html lang="en">
      <head>
        <meta charset="utf-8" />
        {/* `viewport-fit=cover` lets the page own the safe areas; without it every
            `env(safe-area-inset-*)` is 0. */}
        <meta name="viewport" content="width=device-width, initial-scale=1.0, viewport-fit=cover" />
        {/* The browser's own blank page, and its form controls and scrollbars, follow the system
            from the first byte. The stylesheet narrows it to one scheme once a mode is set. */}
        <meta name="color-scheme" content="light dark" />
        {/* A view link's reference is in this page's address. No request this page causes, to the
            identity provider, to AWS or anywhere else, may carry that address as its referrer.
            The file server sends the same policy as a header (`Dockerfile`). */}
        <meta name="referrer" content="no-referrer" />
        {/* Porcelain's two canvases, each for its own scheme, so the browser's chrome is tinted
            right before the bundle runs. `stores/theme.ts` then writes the painted ground into
            BOTH, which is what makes a chosen mode win over the system's. */}
        <meta name="theme-color" media="(prefers-color-scheme: light)" content="#f1f1f1" />
        <meta name="theme-color" media="(prefers-color-scheme: dark)" content="#111111" />
        <link rel="icon" type="image/svg+xml" href={asset('assets/icons/icon.svg')} />
        {/* The icon font is preloaded because icons are a TEXT CHILD: until the face arrives a
            glyph renders as its name, `fullscreen` at five times a glyph's width. The name is
            generated, since the file is cut to this app's glyphs and named by its hash. */}
        <link
          rel="preload"
          href={asset(`assets/fonts/${ICON_FONT.file}`)}
          as="font"
          type="font/woff2"
          crossorigin="anonymous"
        />
        <meta name="app-backend-url" content={CONFIG['app-backend-url']} />
        <meta name="app-root-path" content={CONFIG['app-root-path']} />
        <meta name="app-dcv-sdk-path" content={CONFIG['app-dcv-sdk-path']} />
        {/* One document answers every address, so it carries the app's name; `Shell` writes the
            page's name before it as soon as the app runs. */}
        <title>{APP_NAME}</title>
      </head>
      <body>
        <script innerHTML={PREPAINT} />
        <script innerHTML={launchScript(launchRoutes(Router.routes as readonly Route[]), BASE)} />
        {/* The launch: `Shell`'s column (`SHELL_COLUMN`) and its bar's box, with a plate where
            the avatar will be, then the skeletons, so the hand-over moves nothing. Before the
            app in the body: `adoptLaunch` takes it away when the app's shell is in. */}
        <div id="launch" class={SHELL_COLUMN}>
          <div class="flex h-15 shrink-0 items-center justify-end md:h-[76px]">
            <span class="size-11 shrink-0 rounded-full bg-fill-2" />
          </div>
          {SKELETONS.map((kind) => (
            <div data-skeleton={kind}>
              <Skeleton kind={kind} />
            </div>
          ))}
        </div>
        <noscript>
          <style innerHTML={NOSCRIPT_PLACE} />
          <div id="noscript-note" role="status" class="surface-card rounded-3xl p-5 text-sm text-ink-2">
            <p class="font-semibold text-ink">This app needs JavaScript.</p>
            <p class="mt-1">It is a single-page application: turn JavaScript on and reload the page.</p>
          </div>
        </noscript>
        {props.children}
      </body>
    </html>
  );
}

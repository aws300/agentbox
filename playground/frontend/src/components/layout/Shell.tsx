import type { ParentComponent } from 'solid-js';
import { Errored, Loading, Match, Show, Switch, createEffect, isPending, latest, onSettled } from 'solid-js';
import { useLocation } from '@solidjs/router';
import { isAuthPath } from '@/auth/routes';
import { Button } from '@/components/ui/Button';
import { Failed } from '@/components/ui/Failed';
import { Skeleton } from '@/components/ui/Skeleton';
import { cn } from '@/lib/cn';
import { createSubmit, failureOf, type Submit } from '@/lib/createSubmit';
import { documentTitle } from '@/lib/title';
import { skeletonOf, titleOf } from '@/router';
import { userStore, type UserInfo } from '@/stores/user';
import { t } from '@/stores/i18n';
import { ProfileMenu } from './ProfileMenu';
import { SHELL_COLUMN } from './column';

/**
 * Whether the control that mounts next takes focus: set by the action that swaps the avatar and
 * the "Log in" pill, read once by the one that replaces it. Without it, focus stays on a control
 * that has left the document, falls to `<body>`, and a keyboard reader starts again at the top.
 */
let handoff = false;

/** The pill that stands in the avatar's place while nobody is signed in. */
function LogIn(props: { submit: Submit<[]> }) {
  let el: HTMLButtonElement | undefined;
  onSettled(() => {
    if (handoff) el?.focus();
    handoff = false;
  });
  return (
    <Button
      ref={(button) => (el = button)}
      loading={props.submit.busy()}
      onClick={() => {
        handoff = true;
        props.submit.run();
      }}
    >
      {t('profile.logIn')}
    </Button>
  );
}

/** The avatar, focused when it has just replaced the pill. A guest has nothing to log out of. */
function Account(props: { user: UserInfo; submit: Submit<[]> }) {
  let avatar: HTMLButtonElement | undefined;
  onSettled(() => {
    if (handoff) avatar?.focus();
    handoff = false;
  });
  return (
    <ProfileMenu
      user={props.user}
      busy={props.submit.busy()}
      triggerRef={(el) => (avatar = el)}
      onLogOut={
        props.user.guest
          ? undefined
          : () => {
              handoff = true;
              props.submit.run();
            }
      }
    />
  );
}

/**
 * Shell: the bar over the canvas, with no rail, and the page under it. `App.tsx` renders it once,
 * round every route, so the bar stays while the page changes; a route file renders its page's
 * content and nothing of the shell.
 *
 * The bar is the template's geometry: 76px tall from `md`, 60 on a phone, in the flow (it scrolls
 * away with the page), with no surface of its own. Its box is the content column's, so the
 * avatar's right edge is the cards' right edge. The gutters are the template's trailing ones on
 * both sides, as there is no rail to stand off: 12px on a phone, 16 from `md`, 24 from `lg`, the
 * column capped at 100rem and centred (`SHELL_COLUMN`, which `Document.tsx`'s launch uses too).
 *
 * The page goes in the rest of the window, a column of its own so a short page can centre itself
 * in it and a long one grows past it; the document scrolls, never the column.
 *
 * ── The session ──
 *
 * The bar is where the session is asked for (`userStore.load()`, once per page load), so every
 * page knows who is reading it without doing anything. Until the answer is in, the bar's one slot
 * holds the plate the launch drew, so nothing flashes: see `stores/user.ts` for the four states.
 * When the asking FAILED (offline, the backend down), the plate stays, since nobody knows who
 * this is and a "Log in" pill would say "signed out" (`docs/principles.md`, 9.1); the failure is
 * said at the top of the page, with "Try again", which asks again (`userStore.recheck`).
 * On an `/auth/*` page (`isAuthPath`) the slot is empty and nothing is asked: those pages run their
 * own flow, and a probe beside the code exchange would race it. The first page after them asks.
 *
 * ── What the page's box shows while a page is not there (`docs/principles.md`, 1.2) ──
 *
 * The router holds the page being left on screen until the page being gone to has its code and
 * its data, so on a slow connection a press on a link would look like nothing happened, and
 * offline it would look so for ever. `going()` is the address of a navigation in flight, true
 * from the press's own frame, and the box answers it at once:
 *
 *   - the destination names a skeleton (`info.skeleton` in its route file): the page being left
 *     is hidden and the skeleton stands in its place;
 *   - it names none: the page being left stays, dimmed to half and not pressable.
 *
 * At a cold load the box holds the address's skeleton until the page's code is in, which is the
 * one the document's launch has just shown, so nothing moves at the hand-over. A page that
 * could not be loaded (its code never arrived) is said in the box, with "Try again".
 *
 * ── The page's name (`docs/principles.md`, 1.6) ──
 *
 * The document's title is the name the page at the address gives in its route file
 * (`info.title`), in the reader's language, then the app's (`lib/title.ts`). It follows the page
 * that is shown, so it changes when a navigation lands, not at the press, and it follows the
 * language when that is changed.
 *
 * ── The bar's two requests (`docs/principles.md`, 1.3 and 9) ──
 *
 * Signing in and signing out are requests (`stores/user.ts`). Each is a `createSubmit`: the
 * pill is busy from the press until `Authorize` has answered (the browser then leaves for the
 * IdP), the avatar while the sign-out runs (its menu has closed, 5.2), and a failure is said at
 * the top of the page, since the bar has no box for a notice.
 */
export const Shell: ParentComponent = (props) => {
  const location = useLocation();
  const onAuthPage = () => isAuthPath(location.pathname);
  const going = () => (isPending(() => location.pathname) ? latest(() => location.pathname) : undefined);
  const coming = () => {
    const to = going();
    return to === undefined ? undefined : skeletonOf(to);
  };
  createEffect(
    () => {
      const key = titleOf(location.pathname);
      return documentTitle(key && t(key));
    },
    (title) => {
      document.title = title;
    },
  );
  const signIn = createSubmit(() => userStore.signIn());
  const signOut = createSubmit(userStore.signOut);

  createEffect(onAuthPage, (auth) => {
    if (!auth) void userStore.load();
  });

  return (
    <div data-stage class={SHELL_COLUMN}>
      <header class="flex h-15 shrink-0 items-center justify-end md:h-[76px]">
        <Switch>
          <Match when={onAuthPage()}>{null}</Match>
          {/* The launch's plate (`Document.tsx`), held until the session has answered. */}
          <Match when={!userStore.ready()}>
            <span class="size-11 shrink-0 rounded-full bg-fill-2" />
          </Match>
          <Match when={userStore.user()}>{(user) => <Account user={user()} submit={signOut} />}</Match>
          <Match when={true}>
            <LogIn submit={signIn} />
          </Match>
        </Switch>
      </header>
      <main class="flex flex-1 flex-col gap-4" aria-busy={going() !== undefined ? 'true' : undefined}>
        <Show when={!onAuthPage()}>
          <Failed error={userStore.failure()} onRetry={userStore.recheck.run} />
        </Show>
        <Failed error={signIn.error()} onRetry={signIn.retry} />
        <Failed error={signOut.error()} onRetry={signOut.retry} />
        <Show when={coming()}>{(kind) => <Skeleton kind={kind()} />}</Show>
        <div
          class={cn(
            'flex-1 flex-col transition-opacity duration-150',
            coming() !== undefined ? 'hidden' : 'flex',
            going() !== undefined && 'pointer-events-none opacity-50',
          )}
        >
          <Errored fallback={(err, reset) => <Failed error={failureOf(err)} onRetry={reset} />}>
            <Loading fallback={<Show when={skeletonOf(location.pathname)}>{(kind) => <Skeleton kind={kind()} />}</Show>}>
              {props.children}
            </Loading>
          </Errored>
        </div>
      </main>
    </div>
  );
};

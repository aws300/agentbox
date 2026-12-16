import type { Component } from 'solid-js';
import { For, Show, createSignal, onFlush, onSettled } from 'solid-js';
import { Avatar } from '@/components/ui/Avatar';
import { Icon } from '@/components/ui/Icon';
import { MenuRow, MenuSeparator } from '@/components/ui/MenuRow';
import { Popover } from '@/components/ui/Popover';
import type { UserInfo } from '@/stores/user';
import { themeStore, type ThemeMode } from '@/stores/theme';
import { LOCALES, locale, setLocale, t, type MessageKey } from '@/stores/i18n';

/** Glyphs, because three words do not fit the well in every language; the three are the platform's own. */
const modeOptions: readonly { id: ThemeMode; icon: string; label: MessageKey }[] = [
  { id: 'light', icon: 'light_mode', label: 'theme.light' },
  { id: 'dark', icon: 'dark_mode', label: 'theme.dark' },
  { id: 'auto', icon: 'contrast', label: 'theme.auto' },
];

/**
 * ProfileMenu: the avatar at the end of the bar, and the account menu under it.
 *
 *     <ProfileMenu user={user} onLogOut={signOut.run} busy={signOut.busy()} triggerRef={(el) => (avatar = el)} />
 *
 * `triggerRef` receives the avatar's button, for a caller that moves focus to it (the bar does,
 * when the avatar has just replaced the "Log in" pill); it is the menu's only handle on its markup.
 * `busy`: a request the menu started is in flight. The menu closes on the press, so its busy
 * state is drawn on the avatar, which takes no press meanwhile.
 *
 * The template's account menu in its console form, cut to the rows this app has: a 228px column
 * in 12px of padding, the identity, the mode between two hairlines, then full screen, language, a
 * rule, and log out. The template's other rows (the theme dots, the studio, account settings,
 * help, the administrator chip) come across from its `ProfileMenu` with the features they need.
 * The photo is this app's: the IdP's `picture`, which `Avatar` fades in over the initials.
 *
 * `onLogOut` is absent for the guest of a backend with auth disabled (`stores/user.ts`): there is
 * no session to end, so the rule and the row under it are not drawn.
 *
 * A row that GOES somewhere or commits something closes the menu (full screen, a language, log
 * out); the mode only changes how things look and leaves it open, so all three can be tried in
 * one visit. Picking a language closes it as the template's does: the whole interface repaints
 * under the menu, and an expander left open over it would be a list of a choice already made.
 */
export const ProfileMenu: Component<{
  user: UserInfo;
  onLogOut?: () => void;
  busy?: boolean;
  triggerRef?: (el: HTMLButtonElement) => void;
}> = (props) => {
  const [open, setOpen] = createSignal(false);
  const [langOpen, setLangOpen] = createSignal(false);
  const [isFullScreen, setIsFullScreen] = createSignal(false);

  /* The browser's own state, not a flag of ours: full screen can be left with Escape or F11
     without touching this menu. */
  onSettled(() => {
    const sync = () => setIsFullScreen(document.fullscreenElement !== null);
    sync();
    document.addEventListener('fullscreenchange', sync);
    return () => document.removeEventListener('fullscreenchange', sync);
  });

  /* `requestFullscreen` rejects outside a user gesture or where an embedding frame forbids it.
     There is no toast layer to report it, so the row's label stays as it was, which is true. */
  const toggleFullScreen = async () => {
    setOpen(false);
    try {
      if (document.fullscreenElement) await document.exitFullscreen();
      else await document.documentElement.requestFullscreen();
    } catch {
      /* Refused: nothing changed, and the row still says so. */
    }
  };

  /* The menu closes first and the sign-out lands on the next flush, so focus is back on the
     avatar before the avatar is replaced; the bar then hands it to the pill that replaces it. */
  const logOut = () => {
    setOpen(false);
    const done = props.onLogOut;
    if (done) onFlush(done);
  };

  return (
    <Popover
      trigger={
        <button
          type="button"
          /* The avatar IS the control: 44px, the last thing in the bar, its right edge the
             cards' right edge. */
          class="press-sm busy grid rounded-full"
          aria-label={t('profile.openMenu')}
          aria-haspopup="dialog"
          aria-expanded={open() ? 'true' : 'false'}
          aria-busy={props.busy ? 'true' : undefined}
          ref={props.triggerRef}
        >
          <Avatar name={props.user.name} src={props.user.picture} boxClass="size-11" />
        </button>
      }
      placement="bottom-end"
      label={t('profile.menu')}
      /* 12px of padding round the 228px column: a 252px menu, the template's. */
      padClass="p-3"
      /* The wrapper reaches 2px below the avatar, cancelled by a margin of the same size, so the
         popper's 8px gutter becomes the template's 10 without moving anything. */
      triggerClass="flex -mb-0.5 pb-0.5"
      open={open()}
      onOpenChange={(next) => {
        setOpen(next);
        /* The expander belongs to the open panel. However the menu closed (Escape, a press
           outside, a row), it reopens collapsed. */
        if (!next) setLangOpen(false);
      }}
    >
      <div class="w-[228px]">
        <div class="flex items-center gap-3 px-1 pb-3">
          <Avatar name={props.user.name} src={props.user.picture} size="lg" />
          <div class="min-w-0 flex-1">
            <p class="truncate text-sm font-semibold text-ink">{props.user.name}</p>
            <Show when={props.user.email}>
              <p class="truncate text-xs text-ink-3">{props.user.email}</p>
            </Show>
          </div>
        </div>

        {/* The mode, between two hairlines: a well with one raised thumb that TRAVELS (one
            element moved by the chosen index), three 32px segments in a 38px track, each
            label's region grown to 44. Radios, so the arrow keys move between them. */}
        <div class="mb-2 border-y border-line px-1 py-3">
          <div class="relative grid grid-cols-3 rounded-full surface-well p-[3px]" role="radiogroup" aria-label={t('theme.appearance')}>
            <span
              aria-hidden="true"
              class="absolute inset-y-[3px] left-[3px] w-[calc((100%-6px)/3)] rounded-full surface-raised transition-[translate] duration-[240ms] ease-[var(--ease-out-quart)] motion-reduce:transition-none"
              style={{ translate: `${modeOptions.findIndex((m) => m.id === themeStore.mode()) * 100}% 0` }}
            />
            <For each={modeOptions}>
              {(m) => (
                <label
                  class="relative grid h-8 cursor-pointer place-items-center rounded-full text-ink-3 transition-colors after:absolute after:inset-x-0 after:-inset-y-1.5 after:content-[''] has-[:checked]:text-ink has-[:focus-visible]:outline-2 has-[:focus-visible]:-outline-offset-2 has-[:focus-visible]:outline-ink"
                  title={t(m.label)}
                >
                  <input
                    type="radio"
                    name="profile-mode"
                    class="pointer-events-none absolute opacity-0"
                    checked={themeStore.mode() === m.id}
                    onChange={() => themeStore.setMode(m.id)}
                    aria-label={t(m.label)}
                  />
                  <Icon name={m.icon} size={18} />
                </label>
              )}
            </For>
          </div>
        </div>

        <div class="flex flex-col gap-0.5 max-md:gap-1">
          <MenuRow
            icon={isFullScreen() ? 'fullscreen_exit' : 'fullscreen'}
            label={isFullScreen() ? t('profile.exitFullScreen') : t('profile.fullScreen')}
            onClick={() => void toggleFullScreen()}
          />

          {/* An expander in the menu itself, not a second popover (a popover in a popover is a focus trap,
              and there is no room beside this one). The row shows only the chevron: the value
              is one tap away below, each name in its own script, the current one checked. */}
          <MenuRow
            icon="translate"
            label={t('profile.language')}
            trailing="expand_more"
            trailingClass={langOpen() ? 'rotate-180' : undefined}
            expanded={langOpen()}
            onClick={() => setLangOpen((v) => !v)}
          />
          <Show when={langOpen()}>
            <div class="mt-1 flex animate-drop flex-col gap-0.5 max-md:gap-1">
              <For each={LOCALES}>
                {(option) => (
                  <MenuRow
                    label={option.label}
                    active={locale() === option.code}
                    trailing={locale() === option.code ? 'check' : undefined}
                    onClick={() => {
                      setLangOpen(false);
                      setOpen(false);
                      setLocale(option.code);
                    }}
                  />
                )}
              </For>
            </div>
          </Show>

          <Show when={props.onLogOut}>
            <MenuSeparator />
            <MenuRow icon="logout" label={t('profile.logOut')} danger onClick={logOut} />
          </Show>
        </div>
      </div>
    </Popover>
  );
};

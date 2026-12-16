import { createEffect, createMemo, createRoot, createSignal } from 'solid-js';

/**
 * The mode: light, dark, or the system's (`auto`). Porcelain only: the template's store also holds
 * a theme and a finish, which this app does not have.
 *
 *     themeStore.mode()            // 'light' | 'dark' | 'auto'
 *     themeStore.setMode('dark')   // applied at once, kept under `app-theme-mode`
 *
 * The mode is one class on `<html>`, `dark` or `light`, and exactly one is always set once this
 * module has run. `light` matters as much as `dark`: the stylesheet paints a dark ground for a
 * dark system while NEITHER is set, and a reader on a dark system who chose light needs that rule
 * to stop applying. `PREPAINT` in `Document.tsx` sets the same class before the first paint, from
 * the same key; this store sets it again, synchronously when it is evaluated (an effect would run
 * only after the first render), and on every change after.
 */

export type ThemeMode = 'light' | 'dark' | 'auto';

const MODE_KEY = 'app-theme-mode';
const MODES: readonly ThemeMode[] = ['light', 'dark', 'auto'];
const DARK_QUERY = '(prefers-color-scheme: dark)';

function readMode(): ThemeMode {
  try {
    const saved = localStorage.getItem(MODE_KEY);
    return MODES.includes(saved as ThemeMode) ? (saved as ThemeMode) : 'auto';
  } catch {
    return 'auto';
  }
}

function createThemeStore() {
  const [mode, setModeSignal] = createSignal<ThemeMode>(readMode());
  const media = typeof window === 'undefined' ? undefined : window.matchMedia(DARK_QUERY);
  const [systemDark, setSystemDark] = createSignal(!!media?.matches);

  /* `auto` follows the system while the page is open, not only at load. The store lives for the
     life of the page, so the listener is never removed. */
  media?.addEventListener('change', (e) => setSystemDark(e.matches));

  const isDark = createMemo(() => mode() === 'dark' || (mode() === 'auto' && systemDark()));

  const apply = (dark: boolean): void => {
    if (typeof document === 'undefined') return;
    const root = document.documentElement;
    root.classList.toggle('dark', dark);
    root.classList.toggle('light', !dark);
    /* Safari tints its own chrome from this meta. Read back off the root's painted ground rather
       than held as a literal, so it cannot drift from the canvas token; written into both metas (one
       per system scheme), so the mode that was chosen is the one that shows. */
    const ground = getComputedStyle(root).backgroundColor;
    for (const meta of document.querySelectorAll('meta[name="theme-color"]')) meta.setAttribute('content', ground);
  };

  /* Now, synchronously, before the app's first render. */
  apply(mode() === 'dark' || (mode() === 'auto' && systemDark()));
  /* And whenever it changes afterwards. */
  createEffect(isDark, apply);

  const setMode = (next: ThemeMode): void => {
    setModeSignal(next);
    try {
      localStorage.setItem(MODE_KEY, next);
    } catch {
      /* Storage refused: the mode holds until reload. */
    }
  };

  return { mode, setMode };
}

export const themeStore = createRoot(createThemeStore);

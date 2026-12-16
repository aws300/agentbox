/**
 * Keyboard predicates shared by every text field that acts on a key.
 *
 * ── Why `e.key === 'Enter'` is not enough ────────────────────────────────────
 *
 * Chinese, Japanese and Korean input methods use Enter to CONFIRM a candidate. While a
 * composition is open the keystroke still reaches `keydown` with `key === 'Enter'`, so a
 * bare check submitted the form on the Enter that was only meant to pick 「租户」 out of
 * the pinyin list — a tenant created with half its name, a search for `zuhu`.
 *
 * Two conditions, because one engine gets the first wrong:
 *
 *   - `e.isComposing` is the standard signal and is right in Chromium and Firefox.
 *   - `e.keyCode === 229` ("IME is processing this key") catches Safari, which fires
 *     `compositionend` BEFORE the confirming `keydown` (WebKit bug 165004), so by the
 *     time the handler runs `isComposing` is already `false`. `keyCode` is deprecated
 *     and this is the one place it is still the only honest answer.
 *
 * Applies to single-line `<input>` exactly as much as `<textarea>`. A modified chord
 * (`Ctrl/Cmd+Enter`) does not need the check — no IME confirms with a modifier held.
 *
 * Escape is the same trap from the other side: it CANCELS a composition, so an Escape
 * handler that also collapses or closes throws away the candidate AND the field.
 *
 * Every Enter or Escape handler on a text field goes through these:
 *
 * ```tsx
 * <input
 *   onKeyDown={(e) => {
 *     if (isCommitEnter(e)) submit();
 *     else if (isDismissEscape(e)) close();
 *   }}
 * />
 * ```
 */

/** True while an input method owns the keystroke. */
export function isComposing(e: KeyboardEvent): boolean {
  return e.isComposing || e.keyCode === 229;
}

/** Enter that the reader meant as "submit", not "pick this IME candidate". */
export function isCommitEnter(e: KeyboardEvent): boolean {
  return e.key === 'Enter' && !isComposing(e);
}

/** Escape that the reader meant as "dismiss", not "cancel this composition". */
export function isDismissEscape(e: KeyboardEvent): boolean {
  return e.key === 'Escape' && !isComposing(e);
}

/**
 * Tab and Shift+Tab kept inside a modal surface: call it from the surface's `keydown`.
 *
 *     <div role="dialog" tabindex="-1" onKeyDown={(e) => wrapTab(e, e.currentTarget)}>…</div>
 *
 * From the last stop Tab goes to the first, and Shift+Tab from the first (or from the surface
 * itself, where focus lands when nothing in it can take it) to the last; between two stops the
 * browser moves focus. With no stop at all focus stays where it is. A stop is rendered and not
 * disabled: a field in a collapsed region is not one. A Tab a field inside has already taken
 * (`defaultPrevented`) is left alone.
 *
 * A modal `<dialog>` needs it as much as a hand-made one: Chromium moves focus out of the top layer
 * to the browser's own controls once per cycle, which the page reads as focus on `<body>`.
 */
export function wrapTab(e: KeyboardEvent, root: HTMLElement): void {
  if (e.key !== 'Tab' || e.defaultPrevented) return;
  const stops = [...root.querySelectorAll<HTMLElement>('a[href],button,input,select,textarea,[tabindex],[contenteditable]')].filter(
    (el) => el.tabIndex >= 0 && !(el as HTMLButtonElement).disabled && (el.checkVisibility?.() ?? true),
  );
  const at = document.activeElement;
  if (!stops.length || (e.shiftKey ? at === stops[0] || at === root : at === stops.at(-1))) {
    e.preventDefault();
    stops.at(e.shiftKey ? -1 : 0)?.focus();
  }
}

import type { Component } from 'solid-js';
import { Show } from 'solid-js';
import { cn } from '@/lib/cn';
import { Icon } from './Icon';

interface MenuRowProps {
  /** Leading glyph. */
  icon?: string;
  label: string;
  onClick?: () => void;
  /** The destructive row: red in label and glyph. */
  danger?: boolean;
  /** The current choice: filled, and it no longer responds (there is nothing to activate). */
  active?: boolean;
  /** Trailing glyph: a chevron, a check. */
  trailing?: string;
  /**
   * Classes for the trailing glyph: a rotation while an expander is open. Not a colour: the
   * glyph is the muted ink, and the ink on the active row (the template passes the primary for
   * its check, which in Porcelain IS the ink). Two colours on one element would be a conflict
   * with no merge to settle it.
   */
  trailingClass?: string;
  /** The row opens and closes an expander: whether it is open, said as `aria-expanded`. */
  expanded?: boolean;
}

/**
 * MenuRow: one pill-shaped row in a menu, the template's `MenuRow` in look and size.
 *
 *     <MenuRow icon="logout" label={t('profile.logOut')} danger onClick={logOut} />
 *
 * 36px tall from `md` with a 14px label; below `md` 44px with a 17px label and 16px of padding at
 * each end, the platform's menu row and the 44px target. A plain `<button>`, not a `menuitem`:
 * that role obliges the panel round it to give arrow-key focus, Home/End and typeahead, which a
 * row in a free-form popover cannot promise.
 *
 * No colour animation utility is written beside `press`: here `press` is a utility, so a second
 * `transition-property` on the element would win or lose by emission order, and `press` already
 * lists the colours.
 */
export const MenuRow: Component<MenuRowProps> = (props) => (
  <button
    type="button"
    class={cn(
      'press flex w-full items-center gap-2.5 rounded-full px-3 py-2 text-left text-sm',
      'max-md:min-h-11 max-md:gap-3 max-md:px-4 max-md:text-[1.0625rem]',
      props.danger
        ? 'text-fail-ink hover:bg-fail/10'
        : props.active
          ? 'bg-fill text-ink'
          : 'text-ink-2 hover:bg-fill hover:text-ink',
      props.active && 'pointer-events-none',
    )}
    disabled={props.active}
    aria-expanded={props.expanded === undefined ? undefined : props.expanded ? 'true' : 'false'}
    onClick={() => props.onClick?.()}
  >
    <Show when={props.icon}>
      {(icon) => <Icon name={icon()} size={20} class={cn('shrink-0', !props.danger && 'text-ink-3')} />}
    </Show>
    <span class="min-w-0 flex-1">
      <span class="block truncate">{props.label}</span>
    </span>
    <Show when={props.trailing}>
      {(trailing) => (
        <Icon
          name={trailing()}
          size={18}
          class={cn(
            'shrink-0 transition-transform duration-200',
            props.active ? 'text-ink' : 'text-ink-3',
            props.trailingClass,
          )}
        />
      )}
    </Show>
  </button>
);

/** A hairline between groups of rows. */
export const MenuSeparator: Component = () => <div class="mx-2 my-1.5 h-px bg-line" />;

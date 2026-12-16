import type { Component } from 'solid-js';
import { cn } from '@/lib/cn';

interface IconProps {
  /** A Material Symbols glyph name. It must be written where `scripts/icon-scan.mjs` can read it. */
  name: string;
  /** The glyph's size in px. 24 unless said. */
  size?: number;
  class?: string;
}

/**
 * Icon: a Material Symbols glyph from the cut font.
 *
 *     <Icon name="logout" size={20} class="text-ink-3" />
 *
 * The glyph NAME is the text child, which is how a ligature font draws: the letters `logout`
 * are substituted for one glyph. So the span is `aria-hidden` (a screen reader would read the
 * name), `translate="no"` (Chrome's translator would rewrite the name into a word no ligature
 * matches) and `select-none` (a dragged selection would copy it).
 *
 * The size is a `font-size` in the style attribute, not a class: the glyph's own rule sets a size,
 * and a size utility beside it would be a second rule for one property, its winner decided by
 * the order the sheet happens to emit them in.
 */
export const Icon: Component<IconProps> = (props) => (
  <span
    aria-hidden="true"
    translate="no"
    class={cn('material-symbols-outlined select-none', props.class)}
    style={props.size ? { 'font-size': `${props.size}px` } : undefined}
  >
    {props.name}
  </span>
);

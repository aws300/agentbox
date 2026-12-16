import { createEffect, createMemo } from 'solid-js';

/**
 * popper: place a floating panel above or below its trigger, and keep it placed while open.
 * `Popover` calls `createPlacement`; nothing else needs to.
 *
 * The template's `lib/popper.ts` cut to the vertical placements, the only ones a bar opens. The
 * template's file also places a panel beside its trigger (`right-end`); bring those across from
 * there when a menu needs them, the arithmetic is the same.
 *
 * What it must keep, and why:
 *
 *   - ONE pinned edge. A `bottom-*` panel pins its top and a `top-*` panel pins its bottom, and
 *     the other edge is left to CSS, so content that grows after opening (the language
 *     expander) grows away from the trigger instead of being re-measured.
 *   - The LAYOUT size (`offsetWidth`), not the bounding box: the panel is measured on the first
 *     frame of its entry animation, at 95% scale, and an `-end` alignment computed from the
 *     scaled width would stand the menu past the trigger's right edge.
 *   - `--popper-pin`, how far the pinned edge is from its viewport edge, which the panel's
 *     `max-height` is derived from in CSS.
 *   - `--kb-popper-content-transform-origin`: the trigger's centre in the panel's own box, so the
 *     entrance grows out of the trigger. The name is Kobalte's and is kept because the template's
 *     stylesheet consumes it under that name.
 *   - No `requestAnimationFrame`: it is throttled in a background tab, which is where this repo's
 *     browser checks run.
 */

export type Placement = 'bottom' | 'bottom-start' | 'bottom-end' | 'top' | 'top-start' | 'top-end';

/** Between the trigger and the panel, and between the panel and the window's edge, in px. */
const GUTTER = 8;
const EDGE = 8;

const clamp = (value: number, min: number, max: number): number => Math.min(Math.max(value, min), max);

const place = (anchor: HTMLElement, floating: HTMLElement, placement: Placement): void => {
  const a = anchor.getBoundingClientRect();
  const w = floating.offsetWidth;
  const h = floating.offsetHeight;
  const vw = window.innerWidth;
  const vh = window.innerHeight;
  const [requested, align] = placement.split('-') as ['bottom' | 'top', 'start' | 'end' | undefined];

  /* Flip only when the requested side cannot hold the panel AND the other side is roomier, so a
     menu that fits does not jump between openings. */
  const below = vh - a.bottom - GUTTER - EDGE;
  const above = a.top - GUTTER - EDGE;
  let side = requested;
  if (requested === 'bottom' && h > below && above > below) side = 'top';
  if (requested === 'top' && h > above && below > above) side = 'bottom';

  const pin = Math.max(side === 'bottom' ? a.bottom + GUTTER : vh - a.top + GUTTER, EDGE);
  const raw = align === 'start' ? a.left : align === 'end' ? a.right - w : a.left + (a.width - w) / 2;
  const left = clamp(raw, EDGE, Math.max(EDGE, vw - w - EDGE));

  /* The unused offset is cleared to `auto`: a fixed box with both `top` and `bottom` set is
     over-constrained, and `place()` runs again on the same element after a flip. */
  floating.style.left = `${Math.round(left)}px`;
  floating.style.top = side === 'bottom' ? `${Math.round(pin)}px` : 'auto';
  floating.style.bottom = side === 'top' ? `${Math.round(pin)}px` : 'auto';
  floating.style.setProperty('--popper-pin', `${Math.round(pin)}px`);
  floating.style.setProperty(
    '--kb-popper-content-transform-origin',
    `${Math.round(clamp(a.left + a.width / 2 - left, 0, w))}px ${side === 'bottom' ? 0 : h}px`,
  );
};

/** Keep a panel placed for as long as it is open: once on open, then on scroll and resize. */
export const createPlacement = (opts: {
  open: () => boolean;
  anchor: () => HTMLElement | undefined;
  floating: () => HTMLElement | undefined;
  placement: () => Placement;
}): void => {
  /* Through a memo: Solid 2 effects never compare, so the boolean's `===` has to come from here. */
  createEffect(createMemo(() => opts.open()), (isOpen) => {
    if (!isOpen) return;
    const run = () => {
      const anchor = opts.anchor();
      const floating = opts.floating();
      if (anchor && floating) place(anchor, floating, opts.placement());
    };
    run();
    window.addEventListener('scroll', run, { capture: true, passive: true });
    window.addEventListener('resize', run, { passive: true });
    return () => {
      window.removeEventListener('scroll', run, { capture: true });
      window.removeEventListener('resize', run);
    };
  });
};

import type { Component } from 'solid-js';
import { Show, createEffect, createMemo } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Portal } from '@solidjs/web';
import { cn } from '@/lib/cn';
import { createPlacement, type Placement } from '@/lib/popper';

interface PopoverProps {
  trigger: JSX.Element;
  children: JSX.Element;
  placement?: Placement;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** The wrapper round the trigger. Replaces its default `inline-block`. */
  triggerClass?: string;
  /** The panel's padding. Replaces its default `p-4`. */
  padClass?: string;
  /** The panel's name, for assistive technology: what it is a panel of ("Account"). */
  label: string;
}

/**
 * Popover: a free-form floating panel on the pop material, the template's `Popover` without the
 * menu keyboard model its `Dropdown` adds. The caller holds the open state:
 *
 *     <Popover trigger={<button type="button" aria-haspopup="dialog" aria-expanded={open()}>…</button>}
 *       label={t('profile.menu')} placement="bottom-end" open={open()} onOpenChange={setOpen}>…</Popover>
 *
 * `placement` defaults to `bottom-start`; `triggerClass` and `padClass` below.
 *
 *   - The panel is PORTALLED to `<body>` and `position: fixed`, so no card can cover it and the
 *     placement is in viewport coordinates.
 *   - It takes focus when it opens, so Escape and Tab have somewhere to land, and gives focus
 *     back to whatever had it when it closes, except after a press OUTSIDE, where the reader has
 *     already aimed at something else and pulling focus back would fight them for it.
 *   - Escape and a press outside close it. The outside listener is added on the next tick, so the
 *     press that opened the panel is not also the press that closes it.
 *   - The trigger is a `<span>` round the caller's own button (a button inside a button is
 *     invalid HTML). The span takes the press; the BUTTON carries `aria-haspopup="dialog"` and
 *     `aria-expanded`, since only the focused control's state is announced, and the caller,
 *     which holds the open state, writes them.
 *   - The panel is a `dialog` named by `label`, so what a screen reader enters is said.
 *
 * `triggerClass` replaces the wrapper's `inline-block` and `padClass` the panel's `p-4`, rather
 * than merging with them: `cn` does not merge (`lib/cn.ts`), so a default and an override never
 * meet on one element.
 */
export const Popover: Component<PopoverProps> = (props) => {
  let triggerEl: HTMLSpanElement | undefined;
  let panelEl: HTMLDivElement | undefined;
  let restore: HTMLElement | null = null;
  let restoreOnClose = true;

  createPlacement({
    open: () => props.open,
    anchor: () => triggerEl,
    floating: () => panelEl,
    placement: () => props.placement ?? 'bottom-start',
  });

  createEffect(
    createMemo(() => props.open),
    (open) => {
      if (!open) {
        if (restoreOnClose) restore?.focus({ preventScroll: true });
        restore = null;
        return;
      }
      restore = document.activeElement as HTMLElement | null;
      restoreOnClose = true;
      /* `preventScroll`: the panel is fixed and in view, and without it Chromium scrolls the
         document to "reveal" it. */
      panelEl?.focus({ preventScroll: true });

      const onPointerDown = (e: PointerEvent) => {
        const target = e.target as Node | null;
        if (!target || panelEl?.contains(target) || triggerEl?.contains(target)) return;
        restoreOnClose = false;
        props.onOpenChange(false);
      };
      const onKeyDown = (e: KeyboardEvent) => {
        if (e.key !== 'Escape') return;
        e.stopPropagation();
        props.onOpenChange(false);
      };
      const tick = setTimeout(() => document.addEventListener('pointerdown', onPointerDown), 0);
      document.addEventListener('keydown', onKeyDown);
      return () => {
        clearTimeout(tick);
        document.removeEventListener('pointerdown', onPointerDown);
        document.removeEventListener('keydown', onKeyDown);
      };
    },
  );

  return (
    <>
      <span
        ref={triggerEl}
        class={cn('cursor-pointer', props.triggerClass ?? 'inline-block')}
        onClick={() => props.onOpenChange(!props.open)}
      >
        {props.trigger}
      </span>
      <Show when={props.open}>
        <Portal>
          <div
            ref={panelEl}
            tabindex={-1}
            role="dialog"
            aria-label={props.label}
            class={cn(
              /* The pop material: opaque, a hairline and the deepest shadow. The panel radius, a
                 squircle where the browser draws one. */
              'fixed z-[200] max-w-[calc(100vw-1rem)] surface-pop rounded-panel squircle origin-trigger',
              /* The height is CSS's: the cap is the window less the pinned edge's distance from
                 it, and past it the panel scrolls rather than clipping rows nobody can reach. */
              'max-h-[calc(100dvh-var(--popper-pin,0px)-1rem)] overflow-y-auto no-scrollbar',
              /* A scale and a fade out of the trigger. The panel takes focus programmatically,
                 and without this reset the base focus rule would draw round the whole menu. */
              'animate-pop focus:outline-hidden',
              props.padClass ?? 'p-4',
            )}
          >
            {props.children}
          </div>
        </Portal>
      </Show>
    </>
  );
};

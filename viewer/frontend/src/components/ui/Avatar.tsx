import type { Component } from 'solid-js';
import { Show, createMemo, createSignal } from 'solid-js';
import { cn, tw } from '@/lib/cn';
import { initialsOf, nameColor } from '@/lib/nameColor';

const BOXES = { sm: tw`size-8`, lg: tw`size-12` };
const TEXT = { sm: tw`text-xs`, lg: tw`text-base` };

interface AvatarProps {
  name: string;
  /** A photo. Shown over the initials once it has loaded; a missing or broken one leaves them. */
  src?: string;
  size?: keyof typeof BOXES;
  /**
   * Replaces the size's box AND its 2px edge (`cn` does not merge, so a caller's box is taken
   * instead of the default, never beside it): the menu's trigger passes `size-11` for a 44px
   * circle with no edge.
   */
  boxClass?: string;
  class?: string;
}

/**
 * Avatar: initials on the name's colour, in a circle with a 2px edge of the surface, and the
 * person's photo over them when there is one.
 *
 * The initials are always drawn underneath, and the photo fades
 * in only when it has LOADED, so a slow or broken URL never leaves an empty circle.
 */
export const Avatar: Component<AvatarProps> = (props) => {
  /* Whether the CURRENT `src` has loaded: a writable derived signal, so a new `src` resets it
     and one person's photo is never shown under another's name. `src` goes through a memo
     first, because a computation does not compare its inputs: read directly, any change
     upstream of the prop would reset it and flash the initials back in for the same URL. */
  const src = createMemo(() => props.src);
  const [loaded, setLoaded] = createSignal<boolean>(() => {
    src();
    return false;
  });

  return (
    <span
      class={cn(
        'relative inline-flex shrink-0 items-center justify-center overflow-hidden rounded-full',
        props.boxClass ?? ['border-2 border-surface', BOXES[props.size ?? 'sm']],
        props.class,
      )}
    >
      {/* A literal white: the fill is the name's colour in both modes, so its label is white in both. */}
      <span
        class={cn(
          'absolute inset-0 flex items-center justify-center font-bold tracking-[0.02em] text-[#fff]',
          TEXT[props.size ?? 'sm'],
        )}
        style={{ 'background-color': nameColor(props.name) }}
      >
        {initialsOf(props.name)}
      </span>
      <Show when={src()}>
        {(url) => (
          <img
            src={url()}
            alt=""
            /* Many identity providers serve a photo only to a request that carries no referrer. */
            referrerpolicy="no-referrer"
            class={cn('absolute inset-0 size-full object-cover transition-opacity', !loaded() && 'opacity-0')}
            onLoad={() => setLoaded(true)}
            onError={() => setLoaded(false)}
          />
        )}
      </Show>
    </span>
  );
};

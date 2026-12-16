import type { ParentComponent } from 'solid-js';
import { Show } from 'solid-js';
import { cn } from '@/lib/cn';
import { Spinner } from './Spinner';

interface ButtonProps {
  /** A request is in flight: the spinner, the sweep, and no second press. */
  loading?: boolean;
  onClick?: () => void;
  /** `button` (the default) or `submit`. */
  type?: 'button' | 'submit';
  /** The button's look. Replaces the default, an ink pill 44px tall. */
  faceClass?: string;
  ref?: (el: HTMLButtonElement) => void;
}

/**
 * Button: a button that can send a request.
 *
 *     const save = createSubmit(async () => { await api.save(draft()); });
 *     <Button loading={save.busy()} onClick={save.run}>Save</Button>
 *
 * While `loading`, the spinner stands before the label, a sweep crosses the button and it takes
 * no press. The label stays and the button is not dimmed: a request in flight reads as working,
 * not as unavailable. It is busy by `aria-busy` and not by `disabled`, because a disabled
 * element cannot hold focus and the reader's place would be lost mid-request.
 *
 * `faceClass` replaces the look rather than adding to it (`cn` does not merge, `lib/cn.ts`).
 */
export const Button: ParentComponent<ButtonProps> = (props) => (
  <button
    ref={props.ref}
    type={props.type ?? 'button'}
    class={cn(
      'press busy inline-flex shrink-0 items-center justify-center gap-2',
      props.faceClass ?? 'h-11 rounded-full bg-ink px-5 text-sm font-semibold text-surface',
    )}
    aria-busy={props.loading ? 'true' : undefined}
    onClick={() => props.onClick?.()}
  >
    <Show when={props.loading}>
      <Spinner />
    </Show>
    {props.children}
  </button>
);

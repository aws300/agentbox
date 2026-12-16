import { createSignal } from 'solid-js';
import type { Accessor } from 'solid-js';

/**
 * A signal whose reader always returns the LATEST written value.
 *
 * Solid 2 batches signal writes to the microtask queue, so `set(x); get()` still returns the
 * old value until the flush (see `stores/settings.ts` for the trap at length). The auth
 * coordinator is an imperative flow — clear the session, then decide; refresh the token, then
 * read it to load the profile — and every one of those steps is a read-after-write. Reading a
 * stale `credentials()` there sends the old token, or none.
 *
 * The reader tracks the signal (so components and memos still re-run when it changes) but
 * answers from a plain variable the setter updates synchronously. In a render the two agree,
 * because the render runs after the flush; in imperative code the variable is the truth.
 * `flush()` after each write would also be correct, and drains the whole app's queue to answer
 * one local question — the blunt instrument the template reserves for "write, then touch the DOM".
 */
export function createLatest<T>(initial: T): [get: Accessor<T>, set: (value: T) => void] {
  let current = initial;
  // A version counter rather than a `Signal<T>`: v2's `createSignal(fn)` is a DERIVED signal,
  // so storing a `T` that may itself be a function would be ambiguous. The counter is only the
  // dependency edge; the value lives in `current`.
  const [version, setVersion] = createSignal(0);
  const get: Accessor<T> = () => {
    version();
    return current;
  };
  const set = (value: T): void => {
    current = value;
    setVersion((n) => n + 1);
  };
  return [get, set];
}

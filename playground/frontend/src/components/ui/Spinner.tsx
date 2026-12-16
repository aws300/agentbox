import type { Component } from 'solid-js';

/**
 * Spinner: the circle a button shows while its request is in flight.
 *
 *     <Spinner />
 *
 * 16px, in the text's colour, so it reads on any button. It is the one spinner in the app: a
 * page that waits shows a `Skeleton`, and content being replaced is dimmed in place
 * (`docs/principles.md`, 1.4). `Button` draws it; a caller rarely writes it.
 */
export const Spinner: Component = () => (
  <span aria-hidden="true" class="size-4 shrink-0 animate-spin rounded-full border-2 border-current border-t-transparent" />
);

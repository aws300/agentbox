import type { Component } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { tw } from '@/lib/cn';

/** The shapes a skeleton comes in: lines of text, the rows of a list, a grid of cards. */
export const SKELETONS = ['text', 'rows', 'cards'] as const;
export type SkeletonKind = (typeof SKELETONS)[number];

/** `n` plates on the card material, each a little fainter than the one before. */
const plates = (n: number, plate: string): JSX.Element =>
  Array.from({ length: n }, (_, i) => (
    <div class={`squircle skel-sheen surface-card rounded-card ${plate}`} style={{ opacity: 1 - i * 0.07 }} />
  ));

/* Each plate is ONE element painted by gradients (the `skel-` utilities in `styles/index.css`),
   so a skeleton costs a handful of nodes whatever it pictures. */
const SHAPES: Record<SkeletonKind, () => JSX.Element> = {
  text: () => plates(1, tw`skel-heading h-[260px] p-5 [background-origin:content-box]`),
  rows: () => plates(1, tw`skel-rows h-[520px]`),
  cards: () => (
    <div class="grid gap-4 sm:grid-cols-[repeat(auto-fill,minmax(280px,1fr))]">{plates(6, tw`skel-card h-[140px]`)}</div>
  ),
};

/**
 * Skeleton: what stands where content has never been on screen, in the shape of what is coming.
 *
 *     <Loading fallback={<Skeleton kind="rows" />}>…</Loading>
 *
 * `kind` is `text` (a card with a heading and two lines), `rows` (a list's rows) or `cards` (a grid of
 * six). A page names the one that pictures it in its route file (`info.skeleton`, see
 * `src/router.ts`); the document paints it at the first paint and `Shell` shows it the moment a
 * link to the page is pressed. A page none of them pictures names none: a skeleton that does not
 * look like the page shows the reader something that is not coming.
 *
 * It draws no label and takes no part in the accessibility tree; the region that holds it says
 * it is busy. A new shape is a line in `SHAPES` and a name in `SKELETONS`, and a rule for it
 * beside the other three under "The launch" in `styles/index.css`.
 */
export const Skeleton: Component<{ kind: SkeletonKind }> = (props) => (
  <div aria-hidden="true" class="flex flex-col gap-4">
    {SHAPES[props.kind]()}
  </div>
);

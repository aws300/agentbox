import type { Component } from 'solid-js';
import { For, Match, Switch, createMemo } from 'solid-js';
import { cn, tw } from '@/lib/cn';
import { parseMarkdown, type Align, type Block, type Inline } from './markdown';

/**
 * The agent's text, drawn from the tree `markdown.ts` reads out of it.
 *
 * Every piece of the text reaches the page as a text node, a child of an element this file
 * names; no string is ever handed to the page as markup. A link's address is one `linkHref`
 * let through (absolute `http(s)` only), and it opens in a new tab that cannot reach this one.
 *
 * The text grows while a turn runs and is read again from the start each time. Rows are kept
 * by their place, not by their value (`keyed={false}`): the paragraphs already drawn keep their
 * elements, a text node that has not changed is not written, and only the last piece of the
 * tree moves. A place whose kind changes (a paragraph that turns out to be the first row of a
 * grid) is drawn again, and nothing before it is.
 */

type InlineOf<K extends Inline['kind']> = Extract<Inline, { kind: K }>;
type BlockOf<K extends Block['kind']> = Extract<Block, { kind: K }>;
const inlineAs = <K extends Inline['kind']>(node: Inline, kind: K): InlineOf<K> | false =>
  node.kind === kind && (node as InlineOf<K>);
const blockAs = <K extends Block['kind']>(node: Block, kind: K): BlockOf<K> | false =>
  node.kind === kind && (node as BlockOf<K>);

const ALIGN: Record<Align, string> = { start: tw`text-start`, center: tw`text-center`, end: tw`text-end` };

const Inlines: Component<{ nodes: Inline[] }> = (props) => (
  <For each={props.nodes} keyed={false}>
    {(node) => (
      <Switch>
        <Match when={inlineAs(node(), 'text')}>{(text) => <>{text().text}</>}</Match>
        <Match when={inlineAs(node(), 'strong')}>
          {(strong) => (
            <strong class="font-semibold">
              <Inlines nodes={strong().children} />
            </strong>
          )}
        </Match>
        <Match when={inlineAs(node(), 'em')}>
          {(em) => (
            <em class="italic">
              <Inlines nodes={em().children} />
            </em>
          )}
        </Match>
        <Match when={inlineAs(node(), 'code')}>
          {(code) => <code class="rounded-md bg-fill-2 px-1 py-0.5 font-mono text-xs">{code().text}</code>}
        </Match>
        <Match when={inlineAs(node(), 'link')}>
          {(link) => (
            <a href={link().href} target="_blank" rel="noopener noreferrer" class="font-medium underline underline-offset-2">
              <Inlines nodes={link().children} />
            </a>
          )}
        </Match>
      </Switch>
    )}
  </For>
);

const Blocks: Component<{ nodes: Block[] }> = (props) => (
  <For each={props.nodes} keyed={false}>
    {(node) => (
      <Switch>
        <Match when={blockAs(node(), 'para')}>
          {(para) => (
            <p class="whitespace-pre-wrap">
              <Inlines nodes={para().children} />
            </p>
          )}
        </Match>
        <Match when={blockAs(node(), 'heading')}>
          {(heading) => (
            /* The page's own headings are its outline; the agent's start two levels below. */
            <p
              role="heading"
              aria-level={Math.min(heading().level + 2, 6)}
              class={heading().level <= 2 ? 'pt-1 text-base font-semibold' : 'pt-1 font-semibold'}
            >
              <Inlines nodes={heading().children} />
            </p>
          )}
        </Match>
        <Match when={blockAs(node(), 'fence')}>
          {(fence) => (
            <pre class="overflow-x-auto rounded-xl bg-fill p-3 font-mono text-xs leading-relaxed whitespace-pre" tabindex="0">
              <code>{fence().text}</code>
            </pre>
          )}
        </Match>
        <Match when={blockAs(node(), 'list')}>
          {(list) => (
            <Switch>
              <Match when={list().ordered}>
                <ol start={list().start} class="flex list-decimal flex-col gap-1 pl-6">
                  <Items items={list().items} />
                </ol>
              </Match>
              <Match when={!list().ordered}>
                <ul class="flex list-disc flex-col gap-1 pl-5">
                  <Items items={list().items} />
                </ul>
              </Match>
            </Switch>
          )}
        </Match>
        <Match when={blockAs(node(), 'rows')}>
          {(rows) => (
            <div class="overflow-x-auto" tabindex="0">
              {/* The element's name is also a utility's, and the sheet's scan reads it here as one:
                  the class is written so that rule is one the markup uses. It changes nothing. */}
              <table class="table w-full border-collapse">
                <thead>
                  <tr>
                    <For each={rows().head} keyed={false}>
                      {(cell, column) => (
                        <th scope="col" class={cn('border-b border-line-2 px-2 py-1.5 align-bottom font-semibold', ALIGN[rows().align[column] ?? 'start'])}>
                          <Inlines nodes={cell()} />
                        </th>
                      )}
                    </For>
                  </tr>
                </thead>
                <tbody>
                  <For each={rows().body} keyed={false}>
                    {(row) => (
                      <tr>
                        <For each={row()} keyed={false}>
                          {(cell, column) => (
                            <td class={cn('border-b border-line px-2 py-1.5 align-top', ALIGN[rows().align[column] ?? 'start'])}>
                              <Inlines nodes={cell()} />
                            </td>
                          )}
                        </For>
                      </tr>
                    )}
                  </For>
                </tbody>
              </table>
            </div>
          )}
        </Match>
      </Switch>
    )}
  </For>
);

const Items: Component<{ items: Block[][] }> = (props) => (
  <For each={props.items} keyed={false}>
    {(item) => (
      /* The item keeps the browser's own marker; what it holds is stacked in a box inside it. */
      <li>
        <div class="flex flex-col gap-1">
          <Blocks nodes={item()} />
        </div>
      </li>
    )}
  </For>
);

/** `text` as the agent wrote it, read as Markdown. */
export const Markdown: Component<{ text: string }> = (props) => {
  const blocks = createMemo(() => parseMarkdown(props.text));
  return <Blocks nodes={blocks()} />;
};

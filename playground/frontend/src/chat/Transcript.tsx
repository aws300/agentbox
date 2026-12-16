import type { Component } from 'solid-js';
import { For, Match, Show, Switch } from 'solid-js';
import { Icon } from '@/components/ui/Icon';
import { t, type MessageKey } from '@/stores/i18n';
import { Markdown } from './Markdown';
import type { Item, ToolCall } from './model';

const STATUS_TEXT: Record<ToolCall['status'], MessageKey> = {
  running: 'chat.toolRunning',
  done: 'chat.toolDone',
  failed: 'chat.toolFailed',
  stopped: 'chat.toolStopped',
};

/**
 * One tool call: a compact row that opens to what the call did and how its answer began. It is
 * the platform's own disclosure (`<details>`), so it opens by a press, Enter or Space and says
 * whether it is open. The state is a word, not a colour (`docs/principles.md`, 9.2), and a call
 * still running has no spinner of its own: the turn's one wait is the Send button's (1.4).
 */
const ToolRow: Component<{ call: ToolCall }> = (props) => (
  <details class="group rounded-2xl bg-fill">
    <summary class="press flex min-h-11 cursor-pointer list-none items-center gap-2 rounded-2xl px-3 text-sm [&::-webkit-details-marker]:hidden">
      <span class="shrink-0 font-mono text-xs font-semibold text-ink">{props.call.tool}</span>
      <span class="min-w-0 flex-1 truncate text-ink-2">{props.call.summary}</span>
      <span class={props.call.status === 'failed' ? 'shrink-0 text-xs font-semibold text-fail-ink' : 'shrink-0 text-xs text-ink-3'}>
        {t(STATUS_TEXT[props.call.status])}
      </span>
      <Icon name="expand_more" size={20} class="shrink-0 text-ink-3 transition-transform group-open:rotate-180 motion-reduce:transition-none" />
    </summary>
    <div class="flex flex-col gap-2 px-3 pb-3 text-sm break-words whitespace-pre-wrap text-ink-2">
      <Show when={props.call.summary}>
        <p>{props.call.summary}</p>
      </Show>
      <Show when={props.call.result} fallback={<p class="text-ink-3">{t(props.call.status === 'running' ? 'chat.toolNoResultYet' : 'chat.toolNoResult')}</p>}>
        <p class="rounded-xl bg-fill-2 p-2 font-mono text-xs">{props.call.result}</p>
      </Show>
    </div>
  </details>
);

/**
 * The conversation so far: the reader's messages, the agent's text as it streams, and its tool
 * calls. The agent's text is read as Markdown (`Markdown.tsx`) and drawn as elements and text
 * nodes: nothing in it is ever markup. The reader's own message is drawn as written.
 * A row is keyed by its item's id, so a bubble that grows keeps its element.
 */
export const Transcript: Component<{ items: Item[] }> = (props) => (
  <ol class="flex flex-col gap-3" aria-label={t('chat.transcript')}>
    <For each={props.items} keyed={(item) => item.id}>
      {(item) => (
        <li class="flex flex-col">
          <Switch>
            <Match when={item().kind === 'user' && (item() as Extract<Item, { kind: 'user' }>)}>
              {(message) => (
                <p class="max-w-[85%] self-end rounded-3xl bg-ink px-4 py-2.5 text-sm break-words whitespace-pre-wrap text-surface">
                  <span class="sr-only">{t('chat.you')}: </span>
                  {message().text}
                </p>
              )}
            </Match>
            <Match when={item().kind === 'assistant' && (item() as Extract<Item, { kind: 'assistant' }>)}>
              {(message) => (
                <div class="flex min-w-0 flex-col gap-3 text-sm leading-relaxed break-words text-ink">
                  <span class="sr-only">{t('chat.agent')}: </span>
                  <Markdown text={message().text} />
                </div>
              )}
            </Match>
            <Match when={item().kind === 'tool' && (item() as ToolCall)}>{(call) => <ToolRow call={call()} />}</Match>
            <Match when={item().kind === 'note'}>
              <p class="text-sm text-ink-3">{t('chat.stopped')}</p>
            </Match>
          </Switch>
        </li>
      )}
    </For>
  </ol>
);

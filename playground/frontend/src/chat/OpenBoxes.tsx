import type { Component } from 'solid-js';
import { For, Show, createSignal, onSettled } from 'solid-js';
import { Button } from '@/components/ui/Button';
import { createSubmit } from '@/lib/createSubmit';
import { cn, tw } from '@/lib/cn';
import { t } from '@/stores/i18n';
import { age, kindKey, shortId, stateKey } from './boxes';
import { openDesktop } from './desktop';
import type { BoxRow } from './model';

/** The quiet pill: a secondary action's face. `tw`, so the build renames a class held in a constant. */
const QUIET = tw`h-11 rounded-full bg-fill-2 px-4 text-sm font-semibold text-ink`;

/** How often an age is brought up to date, in ms. Ages are in minutes. */
const AGE_EVERY_MS = 30_000;

interface OpenBoxesProps {
  /** The conversation the boxes belong to. */
  conversationId: string;
  boxes: BoxRow[];
  /** A turn of this conversation is running: its boxes are in use and cannot be closed now. */
  running: boolean;
  /** The last attempt to bring the list up to date failed: what is drawn is what was in hand. */
  stale: boolean;
  onClose: (boxId: string) => void;
  onRefresh: () => void;
}

/**
 * What the conversation has open in agentbox, each with a button that closes it: the box it
 * works in, its cloud browser, its conversation with a sub-agent. They stay open between
 * turns, so a follow-up continues where the last one stopped, and they cost money and count
 * against a quota until they are closed; hence the list, where the cost can be seen.
 *
 * A row says what it is (the Box's name, the environment or agent, the beginning of its id in
 * agentbox), its state as a word and how long it has been open. Its button is busy from the
 * press until agentbox has answered, and the row goes with the answer, not before: a box is
 * open until it is known to be closed (`docs/principles.md`, 1.3, 5.2). A close that failed
 * leaves the row, says "not closed" in words, and the same button is the retry (9.2, 9.4); the
 * sentence that explains it is the page's, above the conversation, so it is said once (4.2).
 *
 * The box of a custom image has a desktop: "Open the desktop" opens its live stream in a new
 * tab, also while the agent works, since watching it work is the point (`desktop.ts`). A
 * failure is said under the button, and the button is the retry (9.2).
 *
 * While the agent works the boxes are in use: the buttons give way to a sentence that says so
 * (10.1). A list that could not be brought up to date keeps what was in hand under a notice
 * with "Try again" (9.5), and is never drawn as an empty one (9.1).
 */
export const OpenBoxes: Component<OpenBoxesProps> = (props) => {
  const [now, setNow] = createSignal(Date.now());
  onSettled(() => {
    const tick = setInterval(() => setNow(Date.now()), AGE_EVERY_MS);
    return () => clearInterval(tick);
  });
  const desktop = createSubmit(() => openDesktop(props.conversationId));
  const ageOf = (box: BoxRow): string => {
    const opened = age(box.openTime, now());
    return opened ? t(opened.key).replace('{n}', String(opened.n)) : '';
  };

  return (
    <section class="flex flex-col gap-2" aria-labelledby="boxes-title">
      <h3 id="boxes-title" class="text-sm font-semibold">
        {t('boxes.title')}
      </h3>

      <Show when={props.stale}>
        <div role="alert" class="flex flex-wrap items-center gap-2 text-sm text-ink-2">
          <p class="min-w-0 flex-1 basis-40">{t('boxes.listFailed')}</p>
          <Button onClick={props.onRefresh} faceClass={QUIET}>
            {t('failed.retry')}
          </Button>
        </div>
      </Show>

      <Show when={props.boxes.length > 0} fallback={<p class="text-sm text-ink-2">{t('boxes.empty')}</p>}>
        <ul class="flex flex-col gap-2">
          <For each={props.boxes} keyed={(box) => box.boxId}>
            {(box) => (
              <li class="flex items-center gap-3 rounded-2xl bg-fill p-2 pl-3">
                <div class="min-w-0 flex-1">
                  <p class="truncate text-sm font-semibold text-ink">{t(kindKey(box().kind))}</p>
                  <p class="truncate text-xs text-ink-2" title={box().boxId}>
                    {box().name}
                    <Show when={box().name}> · </Show>
                    <span class="font-mono">{shortId(box().boxId)}</span>
                  </p>
                  <p class={cn('text-xs', box().failed && !box().closing ? 'font-semibold text-fail-ink' : 'text-ink-3')}>
                    {t(stateKey(box()))}
                    <Show when={ageOf(box())}> · {ageOf(box())}</Show>
                  </p>
                  <Show when={box().kind === 'customImage' && box().state === 'open' && !box().closing}>
                    <div class="mt-2 flex flex-col items-start gap-1">
                      <Button loading={desktop.busy()} onClick={desktop.run} faceClass={QUIET}>
                        {t('boxes.openDesktop')}
                        <span class="sr-only">({t('artifacts.newTab')})</span>
                      </Button>
                      <Show when={desktop.error()}>
                        <p role="alert" class="text-xs font-semibold text-fail-ink">
                          {t('boxes.openDesktopFailed')}
                        </p>
                      </Show>
                    </div>
                  </Show>
                </div>
                <Show when={!props.running}>
                  <Button loading={box().closing} onClick={() => props.onClose(box().boxId)} faceClass={QUIET}>
                    <span aria-hidden="true">{t('boxes.close')}</span>
                    <span class="sr-only">
                      {t('boxes.closeOne').replace('{name}', `${t(kindKey(box().kind))} ${shortId(box().boxId)}`)}
                    </span>
                  </Button>
                </Show>
              </li>
            )}
          </For>
        </ul>
        <Show when={props.running}>
          <p class="text-xs text-ink-3">{t('boxes.inUse')}</p>
        </Show>
      </Show>
    </section>
  );
};

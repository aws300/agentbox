import { For, Show, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { defineFileRoute } from '@solidjs/router/fs';
import { playgroundClient } from '@/api/client';
import { errorReason, isRpcError } from '@/api/errors';
import type { Scenario } from '@/api/types';
import { ArtifactPanel } from '@/chat/ArtifactPanel';
import { beginClose, closeTargets, failClose, finishClose, replaceBoxes } from '@/chat/boxes';
import { Transcript } from '@/chat/Transcript';
import { applyEvent, endTurn, failureKey, isEmpty, newConversation, startTurn, type Conversation } from '@/chat/model';
import { Button } from '@/components/ui/Button';
import { Failed } from '@/components/ui/Failed';
import { cn, tw } from '@/lib/cn';
import { FAILURE_AFTER_MS, createSubmit } from '@/lib/createSubmit';
import { isCommitEnter } from '@/lib/keys';
import { errorStore } from '@/stores/errors';
import { userStore } from '@/stores/user';
import { t } from '@/stores/i18n';

/** The quiet pill: a secondary action's face. `tw`, so the build renames a class held in a constant. */
const QUIET = tw`h-11 rounded-full bg-fill-2 px-4 text-sm font-semibold text-ink`;

/** How often the open boxes of the conversation in view are checked against agentbox, in ms. */
const BOXES_EVERY_MS = 60_000;

/** How near the foot of the document counts as "reading the newest line", in px. */
const FOLLOW_WITHIN_PX = 96;

/** A failure for `createSubmit`: `code` picks `Failed`'s title, `message` is its sentence. */
const failure = (message: string, code = 'refused'): Error => Object.assign(new Error(message), { code });

/**
 * `/`, the playground: pick a scenario (a "Box"), chat with the agent, see what it shows.
 *
 * It is PUBLIC: a visitor reads what the page is and the bar's "Log in" starts the sign-in
 * (a failed sign-in lands here too, with the reason, as in the template). Someone signed in
 * (or the guest of a backend with auth disabled) gets the scenarios (`ListScenarios`, one
 * read), a conversation per scenario, and the results panel.
 *
 * ── A turn ──
 *
 * `send` is the page's one request that changes anything, a `createSubmit`: busy from the press
 * until the turn's stream has ended, one turn at a time (its re-entry guard is the client's
 * half of the server's rule), its failure said above the composer with "Try again", which
 * sends the same message again (`docs/principles.md`, 1.3, 5.1, 9). The message is drawn in the
 * conversation at the press; the field is emptied when the server has accepted the turn
 * (`started`) and no sooner, and a turn the server never accepted takes its bubble back, so
 * what was typed is in exactly one place at any moment (3.3, 5.2). "Stop the agent" aborts the
 * stream, which cancels the turn on the server.
 *
 * The conversations live in a plain record beside the signal that draws them: Solid applies a
 * write at the next microtask, and the turn's task must read the state it has just written.
 *
 * ── What the page never does ──
 *
 * It does not move the reader (3.5): new text scrolls into view only for a reader who was
 * already at the foot of the page. Switching scenario shows that scenario's conversation and
 * discards nothing of what was said; "New conversation" can be taken back until the next
 * message is sent (3.4).
 *
 * ── Closing what a conversation opened ──
 *
 * A conversation opens things in agentbox that stay open between its turns: a box, a cloud
 * browser, a conversation with a sub-agent. They are listed in the results panel as they open
 * (`boxOpened` and `boxClosed` in the turn's stream), each with a "Close" button, and the
 * conversation's heading has "Close boxes" for all of them (`chat/boxes.ts`, `OpenBoxes.tsx`).
 * The page also closes them itself when the reader leaves a conversation: on "New
 * conversation" and on a switch to another scenario (when a turn is still running there, as
 * soon as it has ended). The words stay: closing ends the boxes, not the conversation, and its
 * next turn opens again what it needs. Leaving the page altogether is the backend's to notice
 * (sign-out closes everything first, `stores/user.ts`; the rest is in the playground's README).
 *
 * The list is what agentbox has, not what the page remembers: agentbox ends an idle box by
 * itself, so while boxes are listed the list is read again (`ListOpenBoxes`) every minute the
 * page is in view, when the reader comes back to the tab, and when a conversation is shown
 * again. One request, for the conversation on screen (7.3).
 *
 * ── The scenario switch ──
 *
 * The backend offers the scenarios in order, from the simplest Box to all of them together.
 * They are one group of radios drawn as compact tiles (a name and, in small text, what does the
 * work behind it), so seven of them stay in view on a phone as on a desktop and the arrow keys
 * move between them (4.1, 6.1). Only the chosen one is spelled out, under the tiles: its
 * description and its starter prompts, which are buttons that send the prompt.
 *
 * The page names no skeleton: none of the three shapes pictures it. What it waits for (the
 * scenarios) stands as a plate of the switch's height in its own place (1.4, 1.7).
 */
export const route = defineFileRoute('/', { info: { title: 'page.title' } });

export default function Playground() {
  const user = createMemo(() => (userStore.ready() ? userStore.user() : null));

  // ── The scenarios ──
  const [scenarios, setScenarios] = createSignal<Scenario[] | undefined>(undefined);
  const [selected, setSelected] = createSignal('');
  const readScenarios = createSubmit(async () => {
    // Said by the `Failed` under the heading, so not on the error channel as well.
    const list = (await playgroundClient.listScenarios({ handled: () => true })).scenarios;
    setScenarios(list);
    if (!list.some((s) => s.scenarioId === selected())) setSelected(list[0]?.scenarioId ?? '');
  });
  createEffect(
    createMemo(() => user() !== null),
    (signedIn) => {
      if (signedIn && scenarios() === undefined) readScenarios.run();
    },
  );
  const scenario = () => scenarios()?.find((s) => s.scenarioId === selected());

  // ── The conversations, one per scenario ──
  let state: Record<string, Conversation> = {};
  let cleared: Record<string, Conversation> = {};
  const [conversations, setConversations] = createSignal(state);
  const [restorable, setRestorable] = createSignal(cleared);
  const read = (id: string): Conversation => state[id] ?? newConversation(id);
  const write = (id: string, change: (c: Conversation) => Conversation): void => {
    state = { ...state, [id]: change(read(id)) };
    setConversations(state);
  };
  const forget = (id: string): void => {
    if (!(id in cleared)) return;
    const { [id]: _, ...rest } = cleared;
    cleared = rest;
    setRestorable(cleared);
  };
  const current = () => conversations()[selected()] ?? newConversation(selected());
  /** Apply a change to one conversation wherever it is kept now: in view, set aside, or nowhere. */
  const patch = (scenarioId: string, conversationId: string, change: (c: Conversation) => Conversation): void => {
    if (state[scenarioId]?.conversationId === conversationId) write(scenarioId, change);
    else {
      const aside = cleared[scenarioId];
      if (aside?.conversationId !== conversationId) return;
      cleared = { ...cleared, [scenarioId]: change(aside) };
      setRestorable(cleared);
    }
  };
  const find = (scenarioId: string, conversationId: string): Conversation | undefined =>
    [state[scenarioId], cleared[scenarioId]].find((c) => c?.conversationId === conversationId);

  // ── What the conversations have open in agentbox ──
  /** The list in view could not be brought up to date: it shows what was in hand. */
  const [stale, setStale] = createSignal(false);
  /** The conversation whose boxes are all being closed: "Close boxes" is busy for it. */
  const [closingAll, setClosingAll] = createSignal('');
  /** A conversation the reader left whose boxes the page could not close. */
  const [leftOpen, setLeftOpen] = createSignal<{ scenarioId: string; conversationId: string } | undefined>(undefined);

  /**
   * Close boxes of a conversation: the ones named, or (no `ids`) everything it opened. The
   * rows are busy from the call and go with the answer; a failure is said on the rows when the
   * conversation is in view, else as the notice above the conversation, no sooner than a
   * request that failed at once would have been seen (9.6).
   */
  const closeBoxes = async (scenarioId: string, conversationId: string, ids?: string[]): Promise<void> => {
    if (!conversationId) return;
    const held = find(scenarioId, conversationId);
    const targets = held ? closeTargets(held, ids) : [];
    // "Everything" is asked of the server even when the page lists nothing: it knows best.
    if (ids !== undefined && targets.length === 0) return;
    patch(scenarioId, conversationId, (c) => beginClose(c, targets));
    if (ids === undefined) setClosingAll(conversationId);
    const inView = (): boolean => selected() === scenarioId && state[scenarioId]?.conversationId === conversationId;
    const pressed = performance.now();
    let failed: boolean;
    try {
      const answer = await playgroundClient.closeBoxes(
        { conversationId, boxIds: ids === undefined ? [] : targets },
        { handled: () => true },
      );
      patch(scenarioId, conversationId, (c) => finishClose(c, targets, answer));
      failed = answer.failedBoxIds.length > 0;
    } catch (error: unknown) {
      // The server no longer has the conversation: it closes what that one had open itself.
      if (errorReason(error, 'playground.v1') === 'CONVERSATION_NOT_FOUND') {
        patch(scenarioId, conversationId, (c) => finishClose(c, targets, { closedBoxIds: targets, failedBoxIds: [] }));
        return;
      }
      const rest = FAILURE_AFTER_MS - (performance.now() - pressed);
      if (rest > 0) await new Promise((resolve) => setTimeout(resolve, rest));
      patch(scenarioId, conversationId, (c) => failClose(c, targets));
      failed = true;
    } finally {
      if (ids === undefined) setClosingAll((now) => (now === conversationId ? '' : now));
    }
    if (failed && !inView()) setLeftOpen({ scenarioId, conversationId });
  };

  /** Read again what the conversation in this scenario has open. One read at a time. */
  let refreshing = false;
  const refreshBoxes = async (scenarioId: string): Promise<void> => {
    const { conversationId, running } = read(scenarioId);
    // During a turn the stream says what opens and closes.
    if (!conversationId || running || refreshing) return;
    refreshing = true;
    const settle = (boxes: Parameters<typeof replaceBoxes>[1]): void => {
      write(scenarioId, (c) => (c.conversationId === conversationId && !c.running ? replaceBoxes(c, boxes) : c));
      if (selected() === scenarioId) setStale(false);
    };
    try {
      settle((await playgroundClient.listOpenBoxes({ conversationId }, { handled: () => true })).boxes);
    } catch (error: unknown) {
      // A conversation the server has dropped has nothing open; any other failure is not an
      // answer, and the list keeps what was in hand under a notice (9.1, 9.5).
      if (errorReason(error, 'playground.v1') === 'CONVERSATION_NOT_FOUND') settle([]);
      else if (selected() === scenarioId) setStale(true);
    } finally {
      refreshing = false;
    }
  };

  onSettled(() => {
    const check = (): void => {
      if (!document.hidden && read(selected()).boxes.length > 0) void refreshBoxes(selected());
    };
    const timer = setInterval(check, BOXES_EVERY_MS);
    document.addEventListener('visibilitychange', check);
    return () => {
      clearInterval(timer);
      document.removeEventListener('visibilitychange', check);
    };
  });

  /**
   * Another scenario is chosen. The conversation being left keeps its words and has its boxes
   * closed; while its turn still runs they are in use, and `send` closes them when it ends.
   */
  const select = (scenarioId: string): void => {
    const left = selected();
    if (left === scenarioId) return;
    setSelected(scenarioId);
    setStale(false);
    const leaving = read(left);
    if (left && leaving.conversationId && turn()?.scenarioId !== left) void closeBoxes(left, leaving.conversationId);
    if (read(scenarioId).boxes.length > 0) void refreshBoxes(scenarioId);
  };

  // ── The composer and the turn ──
  const [draft, setDraft] = createSignal('');
  const [needsText, setNeedsText] = createSignal(false);
  /** The scenario whose turn is running, and the message that started it. */
  const [turn, setTurn] = createSignal<{ scenarioId: string; message: string } | undefined>(undefined);
  let field: HTMLTextAreaElement | undefined;
  let stop: AbortController | undefined;

  const atFoot = (): boolean =>
    window.innerHeight + window.scrollY >= document.documentElement.scrollHeight - FOLLOW_WITHIN_PX;
  const follow = (wasAtFoot: boolean): void => {
    if (wasAtFoot) requestAnimationFrame(() => window.scrollTo({ top: document.documentElement.scrollHeight }));
  };

  const send = createSubmit(async (scenarioId: string, message: string) => {
    const controller = new AbortController();
    stop = controller;
    forget(scenarioId);
    const conversationId = read(scenarioId).conversationId;
    write(scenarioId, (c) => startTurn(c, message));
    setTurn({ scenarioId, message });
    follow(true);

    let how: 'ended' | 'stopped' | 'rejected' = 'ended';
    try {
      const events = playgroundClient.chat({ scenarioId, conversationId, message }, { signal: controller.signal });
      for await (const event of events) {
        const wasAtFoot = atFoot();
        if (event.type === 'started' && draft().trim() === message) setDraft('');
        write(scenarioId, (c) => applyEvent(c, event));
        follow(wasAtFoot);
      }
      // Stopped before the server accepted the turn: it never was one, so the bubble goes back.
      if (controller.signal.aborted) how = read(scenarioId).accepted ? 'stopped' : 'rejected';
    } catch (error: unknown) {
      how = 'rejected';
      const key = failureKey(errorReason(error, 'playground.v1'));
      if (key) throw failure(t(key));
      // A stream cut before its end is not "no server": the turn may have run. Say that.
      if (isRpcError(error, 'unavailable') && read(scenarioId).accepted) throw failure(t('chat.errInterrupted'));
      throw error;
    } finally {
      write(scenarioId, (c) => endTurn(c, how));
      setTurn(undefined);
      stop = undefined;
      // The reader moved to another scenario while this turn ran: its boxes were in use then
      // and are closed now, as they would have been at the switch.
      const ended = read(scenarioId);
      if (selected() !== scenarioId && ended.conversationId) void closeBoxes(scenarioId, ended.conversationId);
    }

    // The stream ended cleanly but the turn said it failed: the same notice, the same retry.
    const failed = read(scenarioId).failure;
    if (failed) {
      const key = failureKey(failed.reason);
      throw failure(key ? `${t(key)}${failed.message ? ` ${failed.message}` : ''}` : failed.message || failed.reason);
    }
  });

  const submit = (): void => {
    const message = draft().trim();
    if (!message) {
      setNeedsText(true);
      field?.focus();
      return;
    }
    if (!selected()) return;
    send.run(selected(), message);
  };

  const startOver = (): void => {
    const id = selected();
    const left = read(id);
    cleared = { ...cleared, [id]: left };
    setRestorable(cleared);
    write(id, () => newConversation(id));
    send.dismiss();
    setStale(false);
    // The conversation being left can be taken back, with its words; its boxes are closed.
    void closeBoxes(id, left.conversationId);
  };
  const restore = (): void => {
    const id = selected();
    const previous = cleared[id];
    if (!previous) return;
    write(id, () => previous);
    forget(id);
    // Its boxes were closed when it was left; the list says what is the case now.
    void refreshBoxes(id);
  };

  const runningHere = () => turn()?.scenarioId === selected();
  const runningElsewhere = () => {
    const running = turn();
    if (!running || running.scenarioId === selected()) return undefined;
    return scenarios()?.find((s) => s.scenarioId === running.scenarioId)?.title ?? running.scenarioId;
  };

  return (
    <div class="flex flex-1 flex-col gap-4 pb-6">
      <div>
        <h1 class="text-xl font-semibold">{t('page.title')}</h1>
        <p class="mt-1 max-w-3xl text-sm text-ink-2">{t('page.intro')}</p>
        {/* Said only once the session has answered "nobody": a probe that has not answered, or
            that failed, is not "signed out" (`docs/principles.md`, 9.1). */}
        <Show when={userStore.ready() && !userStore.user()}>
          <p class="mt-1 text-sm font-semibold text-ink">{t('page.signedOut')}</p>
        </Show>
      </div>

      {/* The last error, in the backend's own words: where a failed sign-in lands after the
          callback page sends the reader back here. Not translated: a message that has been
          through a dictionary cannot be searched for. */}
      <Show when={errorStore.last()}>
        {(error) => (
          <div class="rounded-2xl bg-fail/10 p-3 text-sm text-fail-ink" role="alert">
            <p class="font-semibold break-all">
              {error().error}
              <Show when={error().error_code !== undefined}> ({error().error_code})</Show>
            </p>
            <p class="mt-0.5 break-words">
              {error().error_description}
              <Show when={error().cause}> · {error().cause}</Show>
            </p>
          </div>
        )}
      </Show>

      <Show when={user()}>
        <Failed error={readScenarios.error()} onRetry={readScenarios.retry} />

        {/* The scenario switch: a group of radios, each a compact tile, so the arrow keys move
            between them. Under the tiles stands the chosen scenario: what it is, and its starter
            prompts as buttons that send the prompt (the 5000 characters of the field are well
            under the API's limit of 16384 bytes in any script). */}
        <Show
          when={scenarios()}
          fallback={
            <Show when={!readScenarios.error()}>
              <div aria-hidden="true" class="skel-sheen squircle surface-card h-56 rounded-card" />
            </Show>
          }
        >
          {(list) => (
            <Show when={list().length > 0} fallback={<p class="text-sm text-ink-2">{t('scenarios.none')}</p>}>
              <div class="squircle surface-card flex flex-col gap-4 rounded-card p-4 md:p-5">
                <div class="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-4" role="radiogroup" aria-label={t('scenarios.label')}>
                  <For each={list()} keyed={(s) => s.scenarioId}>
                    {(s) => (
                      <label class="press flex min-h-14 cursor-pointer flex-col justify-center rounded-2xl bg-fill px-3 py-2 outline-ink has-[:checked]:bg-ink has-[:checked]:text-surface has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-2">
                        <input
                          type="radio"
                          name="scenario"
                          class="sr-only"
                          checked={selected() === s().scenarioId}
                          onChange={() => select(s().scenarioId)}
                        />
                        <span class="text-sm leading-snug font-semibold">{s().title}</span>
                        <Show when={s().component}>
                          <span class="text-xs leading-snug opacity-70">{s().component}</span>
                        </Show>
                      </label>
                    )}
                  </For>
                </div>
                <Show when={scenario()}>
                  {(chosen) => (
                    <div class="flex flex-col gap-3">
                      <p class="max-w-3xl text-sm text-ink-2">{chosen().description}</p>
                      <div class="flex flex-wrap gap-2">
                        <For each={chosen().starterPrompts}>
                          {(prompt) => (
                            <Button
                              loading={turn()?.scenarioId === chosen().scenarioId && turn()?.message === prompt}
                              onClick={() => {
                                // One turn runs at a time: while one does, the prompt goes into
                                // the field instead, so the press is still answered.
                                if (send.busy()) {
                                  setDraft(prompt);
                                  field?.focus();
                                } else send.run(chosen().scenarioId, prompt);
                              }}
                              faceClass="min-h-11 max-w-full rounded-2xl bg-fill-2 px-3 py-2 text-left text-sm text-ink"
                            >
                              {prompt}
                            </Button>
                          )}
                        </For>
                      </div>
                    </div>
                  )}
                </Show>
              </div>
            </Show>
          )}
        </Show>

        <Show when={scenario()}>
          {(chosen) => (
            <div class="grid items-start gap-4 lg:grid-cols-[minmax(0,1fr)_22rem]">
              <section class="squircle surface-card flex min-w-0 flex-col gap-4 rounded-card p-4 md:p-5" aria-labelledby="chat-title">
                <div class="flex flex-wrap items-center gap-3">
                  <h2 id="chat-title" class="min-w-0 flex-1 basis-48 text-base font-semibold">
                    {t('chat.title')}: {chosen().title}
                  </h2>
                  {/* Both leave when a turn runs: the boxes are in use, and the conversation is too. */}
                  <Show when={current().boxes.length > 0 && !runningHere()}>
                    <Button
                      loading={closingAll() !== '' && closingAll() === current().conversationId}
                      onClick={() => void closeBoxes(selected(), current().conversationId)}
                      faceClass={QUIET}
                    >
                      {t('boxes.closeAll')}
                    </Button>
                  </Show>
                  <Show when={!isEmpty(current()) && !runningHere()}>
                    <Button onClick={startOver} faceClass={QUIET}>
                      {t('chat.newConversation')}
                    </Button>
                  </Show>
                </div>

                {/* A close the page sent by itself (a new conversation, another scenario) and that
                    failed: said here, since the conversation it was for is no longer in view. */}
                <Show when={leftOpen()}>
                  {(left) => (
                    <div role="alert" class="flex flex-wrap items-center gap-3 rounded-2xl bg-fail/10 p-3 text-sm text-fail-ink">
                      <p class="min-w-0 flex-1 basis-48">{t('boxes.leftOpen')}</p>
                      <Button
                        onClick={() => {
                          const { scenarioId, conversationId } = left();
                          setLeftOpen(undefined);
                          void closeBoxes(scenarioId, conversationId);
                        }}
                        faceClass={QUIET}
                      >
                        {t('boxes.leftOpenRetry')}
                      </Button>
                    </div>
                  )}
                </Show>
                {/* Said beside the button that sent it too: on a phone the list is far below. */}
                <Show when={!runningHere() && current().boxes.some((box) => box.failed && !box.closing)}>
                  <p role="alert" class="text-sm text-fail-ink">
                    {t('boxes.closeFailed')}
                  </p>
                </Show>

                <Show
                  when={!isEmpty(current())}
                  fallback={
                    <div class="flex flex-col items-start gap-3 text-sm text-ink-2">
                      <p>{t(chosen().starterPrompts.length > 0 ? 'chat.empty' : 'chat.emptyNoPrompts')}</p>
                      <Show when={restorable()[selected()]}>
                        <Button onClick={restore} faceClass={QUIET}>
                          {t('chat.restore')}
                        </Button>
                      </Show>
                    </div>
                  }
                >
                  <Transcript items={current().items} />
                </Show>

                <Show when={runningHere()}>
                  <div class="flex flex-wrap items-center gap-3" role="status">
                    <p class="min-w-0 flex-1 basis-48 text-sm text-ink-2">{t('chat.working')}</p>
                    <Button onClick={() => stop?.abort()} faceClass={QUIET}>
                      {t('chat.stop')}
                    </Button>
                  </div>
                </Show>
                <Show when={runningElsewhere()}>
                  {(title) => (
                    <p class="text-sm text-ink-2" role="status">
                      {t('chat.workingElsewhere').replace('{scenario}', title())}
                    </p>
                  )}
                </Show>

                <Failed error={send.error()} onRetry={send.retry} />

                <form
                  class="flex flex-col gap-2"
                  onSubmit={(event) => {
                    event.preventDefault();
                    submit();
                  }}
                >
                  <label for="chat-message" class="text-sm font-semibold">
                    {t('chat.message')}
                  </label>
                  <textarea
                    id="chat-message"
                    ref={(el) => (field = el)}
                    rows={3}
                    maxlength={5000}
                    class="w-full resize-y rounded-2xl border border-line bg-surface px-3 py-2.5 text-base text-ink outline-ink focus-visible:outline-2"
                    aria-describedby="chat-hint"
                    aria-invalid={needsText() ? 'true' : undefined}
                    value={draft()}
                    onInput={(event) => {
                      setDraft(event.currentTarget.value);
                      setNeedsText(false);
                    }}
                    onKeyDown={(event) => {
                      // Enter sends; with Shift it is a new line; while an input method is
                      // choosing a candidate it is neither (`lib/keys.ts`).
                      if (isCommitEnter(event) && !event.shiftKey) {
                        event.preventDefault();
                        submit();
                      }
                    }}
                  />
                  <div class="flex flex-wrap items-center gap-3">
                    <p
                      id="chat-hint"
                      class={cn('min-w-0 flex-1 basis-48 text-sm', needsText() ? 'font-semibold text-fail-ink' : 'text-ink-3')}
                      role={needsText() ? 'alert' : undefined}
                    >
                      {needsText() ? t('chat.needsText') : t('chat.hint')}
                    </p>
                    <Button type="submit" loading={send.busy()}>
                      {t('chat.send')}
                    </Button>
                  </div>
                </form>
              </section>

              <ArtifactPanel
                artifacts={current().artifacts}
                watchLink={current().watchLink}
                started={current().conversationId !== ''}
                conversationId={current().conversationId}
                boxes={current().boxes}
                running={runningHere()}
                boxesStale={stale()}
                onCloseBox={(boxId) => void closeBoxes(selected(), current().conversationId, [boxId])}
                onRefreshBoxes={() => void refreshBoxes(selected())}
              />
            </div>
          )}
        </Show>
      </Show>
    </div>
  );
}

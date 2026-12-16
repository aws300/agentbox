import type { Artifact, ChatEvent, OpenBox } from '@/api/types';
import type { MessageKey } from '@/stores/i18n';

/**
 * A conversation as the page draws it, and the pure functions that move it on. Nothing here
 * touches the network, the DOM or a signal, so every step is tested in Node
 * (`model.test.ts`); `routes/index.tsx` holds one `Conversation` per scenario in a signal and
 * feeds it the events of `playgroundClient.chat`.
 */

/** A tool call, from its `toolStarted` event to its `toolFinished` one. */
export interface ToolCall {
  kind: 'tool';
  id: number;
  callId: string;
  tool: string;
  /** What the call does, in a few words. */
  summary: string;
  /** The beginning of the tool's answer; empty until the call has finished. */
  result: string;
  /** `stopped`: the turn ended (or was stopped) before the call finished. */
  status: 'running' | 'done' | 'failed' | 'stopped';
}

export type Item =
  | { kind: 'user'; id: number; text: string }
  | { kind: 'assistant'; id: number; text: string }
  | ToolCall
  /** A line the page says itself, from the dictionary: the reader stopped the turn. */
  | { kind: 'note'; id: number; note: 'stopped' };

/** Why a turn failed, as the server said it in an `error` event. */
export interface TurnFailure {
  reason: string;
  message: string;
}

/**
 * An open box as the page draws it: what agentbox says, and what the page itself knows about a
 * close it has asked for (`boxes.ts`).
 */
export interface BoxRow extends OpenBox {
  /** A close was asked for and has not been answered. */
  closing: boolean;
  /** The last close failed: the box is still open. */
  failed: boolean;
}

export interface Conversation {
  scenarioId: string;
  /** Empty until the first turn's `started` event; sent with every later turn. */
  conversationId: string;
  items: Item[];
  artifacts: Artifact[];
  /** The view page of the conversation's cloud browser, or empty. */
  watchLink: string;
  /** What the conversation has open in agentbox: its box, its browser, its sub-agents. */
  boxes: BoxRow[];
  /** A turn is in flight. */
  running: boolean;
  /** The running turn has been accepted by the server (`started` has arrived). */
  accepted: boolean;
  /** The `error` event of the turn that ran last, if it had one. */
  failure: TurnFailure | undefined;
  /** The next item's id: items are keyed by it, so a row keeps its element as it changes. */
  nextId: number;
}

export const newConversation = (scenarioId: string): Conversation => ({
  scenarioId,
  conversationId: '',
  items: [],
  artifacts: [],
  watchLink: '',
  boxes: [],
  running: false,
  accepted: false,
  failure: undefined,
  nextId: 1,
});

/** True when there is nothing to show yet: the place for the starter prompts. */
export const isEmpty = (c: Conversation): boolean => c.items.length === 0 && c.artifacts.length === 0;

/** The reader sent `message`: it is shown at once, and the turn runs. */
export function startTurn(c: Conversation, message: string): Conversation {
  return {
    ...c,
    items: [...c.items, { kind: 'user', id: c.nextId, text: message }],
    nextId: c.nextId + 1,
    running: true,
    accepted: false,
    failure: undefined,
  };
}

const replaceLast = (items: Item[], item: Item): Item[] => [...items.slice(0, -1), item];

/** One event of the running turn. Events of a turn that is not running are dropped. */
export function applyEvent(c: Conversation, event: ChatEvent): Conversation {
  if (!c.running) return c;
  switch (event.type) {
    case 'started':
      return { ...c, conversationId: event.conversationId, scenarioId: event.scenarioId || c.scenarioId, accepted: true };
    case 'textDelta': {
      if (event.text === '') return c;
      const last = c.items.at(-1);
      // Text continues the bubble it follows; after a tool call it starts a new one.
      if (last?.kind === 'assistant') return { ...c, items: replaceLast(c.items, { ...last, text: last.text + event.text }) };
      return { ...c, items: [...c.items, { kind: 'assistant', id: c.nextId, text: event.text }], nextId: c.nextId + 1 };
    }
    case 'toolStarted':
      return {
        ...c,
        items: [
          ...c.items,
          { kind: 'tool', id: c.nextId, callId: event.callId, tool: event.tool, summary: event.summary, result: '', status: 'running' },
        ],
        nextId: c.nextId + 1,
      };
    case 'toolFinished': {
      const status = event.failed ? 'failed' : 'done';
      const known = c.items.some((item) => item.kind === 'tool' && item.callId === event.callId);
      // A finish whose start was never seen still gets its row.
      if (!known) {
        return {
          ...c,
          items: [
            ...c.items,
            { kind: 'tool', id: c.nextId, callId: event.callId, tool: event.tool, summary: '', result: event.summary, status },
          ],
          nextId: c.nextId + 1,
        };
      }
      return {
        ...c,
        items: c.items.map((item) =>
          item.kind === 'tool' && item.callId === event.callId ? { ...item, result: event.summary, status } : item,
        ),
      };
    }
    case 'artifactAdded':
      if (c.artifacts.some((a) => a.artifactId === event.artifact.artifactId)) return c;
      return { ...c, artifacts: [...c.artifacts, event.artifact] };
    case 'watchLink':
      return { ...c, watchLink: event.url };
    case 'boxOpened': {
      if (event.box.boxId === '') return c;
      const row: BoxRow = { ...event.box, closing: false, failed: false };
      // Announced again at the next turn: the same row, where it stood.
      if (c.boxes.some((box) => box.boxId === row.boxId)) {
        return { ...c, boxes: c.boxes.map((box) => (box.boxId === row.boxId ? { ...row, openTime: row.openTime || box.openTime } : box)) };
      }
      return { ...c, boxes: [...c.boxes, row] };
    }
    case 'boxClosed':
      return { ...c, boxes: c.boxes.filter((box) => box.boxId !== event.boxId) };
    case 'error':
      return { ...c, failure: { reason: event.reason, message: event.message } };
    case 'done':
    case 'unknown':
      return c;
  }
}

/**
 * The turn is over, however it ended: the stream closed, the reader stopped it, or the call
 * failed. Tool calls that never finished are `stopped`, so no row spins for ever.
 *
 * `rejected` is a call that failed before the server accepted the turn: the message was never
 * part of the conversation, so its bubble is taken back (the composer still holds the text).
 */
export function endTurn(c: Conversation, how: 'ended' | 'stopped' | 'rejected'): Conversation {
  if (!c.running) return c;
  let items = c.items.map((item): Item => (item.kind === 'tool' && item.status === 'running' ? { ...item, status: 'stopped' } : item));
  let nextId = c.nextId;
  if (how === 'rejected' && !c.accepted && items.at(-1)?.kind === 'user') items = items.slice(0, -1);
  if (how === 'stopped') items = [...items, { kind: 'note', id: nextId++, note: 'stopped' }];
  return { ...c, items, nextId, running: false, accepted: false };
}

/** A size for a person: `812 B`, `1.4 KB`, `3.2 MB`. */
export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '';
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

/** Media types a browser draws in an `<img>`. SVG is left out: it is a document, offered as a download. */
export const isImage = (mediaType: string): boolean =>
  /^image\/(png|jpeg|gif|webp|avif|bmp)$/i.test((mediaType.split(';')[0] ?? '').trim());

/** A link the page may put in an `href`: absolute http(s) only, so a tool cannot hand it a script. */
export function safeLink(url: string): string {
  try {
    const parsed = new URL(url);
    return parsed.protocol === 'https:' || parsed.protocol === 'http:' ? parsed.href : '';
  } catch {
    return '';
  }
}

/**
 * The sentence for a failure the server named: an `ErrorInfo` reason of a refused call
 * (domain `playground.v1`) or the `reason` of a turn's `error` event. A reason this page does
 * not know has no sentence, and the server's own message is shown.
 */
const FAILURE_TEXT: Record<string, MessageKey> = {
  TURN_IN_PROGRESS: 'chat.errTurnInProgress',
  SIGN_IN_REQUIRED: 'chat.errSignInRequired',
  SCENARIO_NOT_FOUND: 'chat.errScenarioNotFound',
  CONVERSATION_NOT_FOUND: 'chat.errConversationNotFound',
  AGENT_FAILED: 'chat.errAgentFailed',
  AGENTBOX_UNAVAILABLE: 'chat.errAgentboxUnavailable',
  DELEGATION_FAILED: 'chat.errDelegationFailed',
  TIMEOUT: 'chat.errTimeout',
};

export const failureKey = (reason: string): MessageKey | undefined =>
  Object.hasOwn(FAILURE_TEXT, reason) ? FAILURE_TEXT[reason] : undefined;

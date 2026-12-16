import type { BoxKind, CloseBoxesResponse, OpenBox } from '@/api/types';
import type { MessageKey } from '@/stores/i18n';
import type { BoxRow, Conversation } from './model';

/**
 * The open boxes of a conversation, and the steps of closing them. Pure, like `model.ts`: the
 * page (`routes/index.tsx`) sends the requests and feeds the answers in, so every state a row
 * and its button can be in is tested in Node (`boxes.test.ts`).
 *
 * A close has three moments, and a row shows each (`docs/principles.md`, 1.3, 5.2, 9):
 *
 *   beginClose    the press: the row says "closing" and its button is busy, at once;
 *   finishClose   the answer: a row that was closed goes; one that could not be closed stays,
 *                 says so, and its button is at rest again, so the next press is the retry;
 *   failClose     no answer at all: every row that was closing is "not closed".
 *
 * A row is removed only by an answer, never at the press: the box is open until agentbox said
 * otherwise, and the list is what is open.
 */

/** The ids a close is for: the ones named, or every row's; rows already closing are left out. */
export function closeTargets(c: Conversation, ids?: string[]): string[] {
  return c.boxes.filter((box) => !box.closing && (ids === undefined || ids.includes(box.boxId))).map((box) => box.boxId);
}

export function beginClose(c: Conversation, targets: string[]): Conversation {
  if (targets.length === 0) return c;
  return { ...c, boxes: c.boxes.map((box) => (targets.includes(box.boxId) ? { ...box, closing: true, failed: false } : box)) };
}

/**
 * The server answered. What it could not close stays, marked; everything else that was asked
 * for is no longer open: closed, gone before, or never this conversation's.
 */
export function finishClose(c: Conversation, targets: string[], answer: CloseBoxesResponse): Conversation {
  const failed = new Set(answer.failedBoxIds);
  return {
    ...c,
    boxes: c.boxes
      .filter((box) => !targets.includes(box.boxId) || failed.has(box.boxId))
      .map((box) => (targets.includes(box.boxId) ? { ...box, closing: false, failed: true } : box)),
  };
}

/** The request itself failed: nothing is known to be closed. */
export function failClose(c: Conversation, targets: string[]): Conversation {
  return { ...c, boxes: c.boxes.map((box) => (targets.includes(box.boxId) ? { ...box, closing: false, failed: true } : box)) };
}

/**
 * The list as agentbox has it now (`ListOpenBoxes`): a box that ended there is dropped, so the
 * list shows no ghost. A row keeps what the page knows about its own close.
 */
export function replaceBoxes(c: Conversation, listed: OpenBox[]): Conversation {
  const known = new Map(c.boxes.map((box) => [box.boxId, box]));
  return {
    ...c,
    boxes: listed.map((box) => {
      const row = known.get(box.boxId);
      return { ...box, openTime: box.openTime || row?.openTime || 0, closing: row?.closing ?? false, failed: row?.failed ?? false };
    }),
  };
}

const KIND_TEXT: Record<BoxKind, MessageKey> = {
  codeInterpreter: 'boxes.kindCode',
  browser: 'boxes.kindBrowser',
  customImage: 'boxes.kindCustom',
  subAgent: 'boxes.kindSubAgent',
  unknown: 'boxes.kindUnknown',
};

export const kindKey = (kind: BoxKind): MessageKey => KIND_TEXT[kind];

/** The word for a row's state. What the page knows about its own close comes first. */
export function stateKey(box: BoxRow): MessageKey {
  if (box.closing) return 'boxes.stateClosing';
  if (box.failed) return 'boxes.stateNotClosed';
  if (box.state === 'starting') return 'boxes.stateStarting';
  if (box.state === 'closing') return 'boxes.stateClosing';
  return 'boxes.stateOpen';
}

/** Enough of an id to tell two boxes apart and to find one in agentbox's own list. */
export const shortId = (boxId: string): string => (boxId.length > 8 ? boxId.slice(0, 8) : boxId);

/** How long a box has been open: the dictionary key and the number that goes into it. */
export function age(openTime: number, now: number): { key: MessageKey; n: number } | undefined {
  if (openTime <= 0) return undefined;
  const minutes = Math.floor(Math.max(0, now - openTime) / 60_000);
  if (minutes < 1) return { key: 'boxes.ageNow', n: 0 };
  if (minutes < 60) return { key: 'boxes.ageMinutes', n: minutes };
  return { key: 'boxes.ageHours', n: Math.floor(minutes / 60) };
}

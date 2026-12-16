import { describe, expect, it } from 'vitest';
import type { ChatEvent, OpenBox } from '@/api/types';
import { age, beginClose, closeTargets, failClose, finishClose, kindKey, replaceBoxes, shortId, stateKey } from './boxes';
import { applyEvent, endTurn, newConversation, startTurn, type BoxRow, type Conversation } from './model';

const box = (boxId: string, over: Partial<OpenBox> = {}): OpenBox => ({ boxId, kind: 'codeInterpreter', name: 'code', state: 'open', openTime: 1000, ...over });
const opened = (boxId: string, over: Partial<OpenBox> = {}): ChatEvent => ({ type: 'boxOpened', box: box(boxId, over) });
const run = (c: Conversation, ...events: ChatEvent[]): Conversation => events.reduce(applyEvent, c);
const ids = (c: Conversation): string[] => c.boxes.map((b) => b.boxId);
/** What a row's button and state word show: `[busy, the state's key]`. */
const face = (c: Conversation, boxId: string): [boolean, string] => {
  const row = c.boxes.find((b) => b.boxId === boxId) as BoxRow;
  return [row.closing, stateKey(row)];
};

/** A conversation after a turn that opened a box, a browser and a sub-agent. */
const withThree = (): Conversation =>
  endTurn(
    run(
      startTurn(newConversation('research-desk'), 'go'),
      { type: 'started', conversationId: 'c-1', scenarioId: 'research-desk' },
      opened('box-1'),
      opened('br-1', { kind: 'browser', name: 'browser' }),
      opened('sub-1', { kind: 'subAgent', name: 'assistant' }),
    ),
    'ended',
  );

describe('the open boxes of a conversation', () => {
  it('lists a box when the turn announces it, once, and drops one the turn says is gone', () => {
    let c = withThree();
    expect(ids(c)).toEqual(['box-1', 'br-1', 'sub-1']);
    expect(c.boxes[0]).toEqual({ ...box('box-1'), closing: false, failed: false });
    // The next turn announces the same box again: still one row, in its place.
    c = run(startTurn(c, 'again'), opened('box-1', { openTime: 0 }));
    expect(ids(c)).toEqual(['box-1', 'br-1', 'sub-1']);
    expect(c.boxes[0]?.openTime).toBe(1000);
    // agentbox ended the box between the turns: the old row goes, the new box is listed.
    c = run(c, { type: 'boxClosed', boxId: 'box-1' }, opened('box-2'), { type: 'boxClosed', boxId: 'never-listed' });
    expect(ids(c)).toEqual(['br-1', 'sub-1', 'box-2']);
    // An event without an id is not a row.
    expect(ids(run(c, opened('')))).toEqual(['br-1', 'sub-1', 'box-2']);
  });

  it('starts with none, and a new conversation has none', () => {
    expect(newConversation('search-box').boxes).toEqual([]);
  });

  it('names each kind as the Box it is, and shortens an id', () => {
    expect((['codeInterpreter', 'browser', 'customImage', 'subAgent', 'unknown'] as const).map(kindKey)).toEqual([
      'boxes.kindCode',
      'boxes.kindBrowser',
      'boxes.kindCustom',
      'boxes.kindSubAgent',
      'boxes.kindUnknown',
    ]);
    expect(shortId('0123456789abcdef0123456789abcdef')).toBe('01234567');
    expect(shortId('box-1')).toBe('box-1');
  });

  it('says how long a box has been open, and nothing when it does not know', () => {
    const start = 1_700_000_000_000;
    expect(age(0, start)).toBeUndefined();
    expect(age(start, start + 20_000)).toEqual({ key: 'boxes.ageNow', n: 0 });
    expect(age(start, start + 3 * 60_000 + 5)).toEqual({ key: 'boxes.ageMinutes', n: 3 });
    expect(age(start, start + 125 * 60_000)).toEqual({ key: 'boxes.ageHours', n: 2 });
    // A clock that disagrees with the server's is not a negative age.
    expect(age(start, start - 5000)).toEqual({ key: 'boxes.ageNow', n: 0 });
  });
});

describe('closing a box', () => {
  it('is busy from the press and the row goes with the answer, not before', () => {
    let c = withThree();
    expect(face(c, 'box-1')).toEqual([false, 'boxes.stateOpen']);
    const targets = closeTargets(c, ['box-1']);
    expect(targets).toEqual(['box-1']);
    c = beginClose(c, targets);
    // The press: the row is still there, says "closing", its button is busy; the others are at rest.
    expect(ids(c)).toEqual(['box-1', 'br-1', 'sub-1']);
    expect(face(c, 'box-1')).toEqual([true, 'boxes.stateClosing']);
    expect(face(c, 'br-1')).toEqual([false, 'boxes.stateOpen']);
    // A second press while it is busy asks for nothing (one press, one request).
    expect(closeTargets(c, ['box-1'])).toEqual([]);
    // The answer: closed, so the row goes.
    c = finishClose(c, targets, { closedBoxIds: ['box-1'], failedBoxIds: [] });
    expect(ids(c)).toEqual(['br-1', 'sub-1']);
  });

  it('keeps a box that could not be closed, says so in words, and the next press is the retry', () => {
    let c = withThree();
    const all = closeTargets(c);
    expect(all).toEqual(['box-1', 'br-1', 'sub-1']);
    c = finishClose(beginClose(c, all), all, { closedBoxIds: ['box-1', 'sub-1'], failedBoxIds: ['br-1'] });
    expect(ids(c)).toEqual(['br-1']);
    // At rest again, not busy, and "not closed" rather than "open".
    expect(face(c, 'br-1')).toEqual([false, 'boxes.stateNotClosed']);
    // The retry: busy again, the failure taken back until the new answer.
    const again = closeTargets(c, ['br-1']);
    expect(again).toEqual(['br-1']);
    c = beginClose(c, again);
    expect(face(c, 'br-1')).toEqual([true, 'boxes.stateClosing']);
    expect(ids(finishClose(c, again, { closedBoxIds: ['br-1'], failedBoxIds: [] }))).toEqual([]);
  });

  it('marks every box it asked for as not closed when no answer came', () => {
    const c = withThree();
    const targets = closeTargets(c, ['box-1', 'br-1']);
    const after = failClose(beginClose(c, targets), targets);
    expect(ids(after)).toEqual(['box-1', 'br-1', 'sub-1']);
    expect(face(after, 'box-1')).toEqual([false, 'boxes.stateNotClosed']);
    expect(face(after, 'br-1')).toEqual([false, 'boxes.stateNotClosed']);
    expect(face(after, 'sub-1')).toEqual([false, 'boxes.stateOpen']);
  });

  it('drops a box the server did not name at all: it was not open any more', () => {
    const c = withThree();
    const targets = closeTargets(c);
    // The server ignored `sub-1` (not this conversation's any more): neither closed nor failed.
    expect(ids(finishClose(beginClose(c, targets), targets, { closedBoxIds: ['box-1', 'br-1'], failedBoxIds: [] }))).toEqual([]);
  });

  it('asks for nothing when nothing named is listed', () => {
    const c = withThree();
    expect(closeTargets(c, ['somebody-elses'])).toEqual([]);
    expect(beginClose(c, [])).toBe(c);
  });
});

describe('the list as agentbox has it', () => {
  it('shows no ghost: a box that ended in agentbox is dropped, a new one is listed', () => {
    const c = replaceBoxes(withThree(), [box('br-1', { kind: 'browser', name: 'browser', openTime: 0 }), box('box-9', { state: 'starting' })]);
    expect(ids(c)).toEqual(['br-1', 'box-9']);
    // The time the page knew is kept when the answer has none.
    expect(c.boxes[0]?.openTime).toBe(1000);
    expect(face(c, 'box-9')).toEqual([false, 'boxes.stateStarting']);
    expect(ids(replaceBoxes(c, []))).toEqual([]);
  });

  it('keeps what the page knows about a close of its own', () => {
    let c = withThree();
    c = beginClose(c, ['box-1']);
    c = failClose(c, ['br-1']);
    c = replaceBoxes(c, [box('box-1', { state: 'closing' }), box('br-1', { kind: 'browser' })]);
    expect(face(c, 'box-1')).toEqual([true, 'boxes.stateClosing']);
    expect(face(c, 'br-1')).toEqual([false, 'boxes.stateNotClosed']);
  });
});

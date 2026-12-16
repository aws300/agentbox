import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { HEARTBEAT_MS, HIDDEN_GRACE_MS, afterBeat, createHeartbeat } from './heartbeat';

/** A page: whether it is hidden, what it sent, and what it was told. */
function page(answerWith: () => Promise<string> = () => Promise.resolve('ok')) {
  const state = { hidden: false, sent: 0, answers: [] as [string, boolean][], errors: 0 };
  const heartbeat = createHeartbeat<string>({
    send: () => {
      state.sent += 1;
      return answerWith();
    },
    onAnswer: (answer, lapsed) => state.answers.push([answer, lapsed]),
    onError: () => {
      state.errors += 1;
    },
    isHidden: () => state.hidden,
  });
  const show = (shown: boolean): void => {
    state.hidden = !shown;
    heartbeat.visibilityChanged();
  };
  return { state, heartbeat, show };
}

describe('createHeartbeat', () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('sends at once and then every interval, while the page is open', async () => {
    const { state, heartbeat } = page();
    heartbeat.start();
    expect(state.sent).toBe(1);

    await vi.advanceTimersByTimeAsync(HEARTBEAT_MS - 1);
    expect(state.sent).toBe(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(state.sent).toBe(2);

    await vi.advanceTimersByTimeAsync(10 * HEARTBEAT_MS);
    expect(state.sent).toBe(12);
    expect(state.answers.every(([, lapsed]) => !lapsed)).toBe(true);

    /* A second start is not a second heartbeat. */
    heartbeat.start();
    await vi.advanceTimersByTimeAsync(HEARTBEAT_MS);
    expect(state.sent).toBe(13);
  });

  it('stops when it is told to, and drops the answer of a beat in flight', async () => {
    let answer: (value: string) => void = () => {};
    const { state, heartbeat } = page(() => new Promise((resolve) => (answer = resolve)));
    heartbeat.start();
    heartbeat.stop();
    answer('late');
    await vi.advanceTimersByTimeAsync(5 * HEARTBEAT_MS);
    expect(state.sent).toBe(1);
    expect(state.answers).toEqual([]);
  });

  it('does not send a second beat while one is unanswered', async () => {
    let answer: (value: string) => void = () => {};
    const { state, heartbeat } = page(() => new Promise((resolve) => (answer = resolve)));
    heartbeat.start();
    await vi.advanceTimersByTimeAsync(3 * HEARTBEAT_MS);
    expect(state.sent).toBe(1);

    answer('ok');
    await vi.advanceTimersByTimeAsync(HEARTBEAT_MS);
    expect(state.sent).toBe(2);
  });

  it('keeps sending from a hidden page within the grace', async () => {
    const { state, heartbeat, show } = page();
    heartbeat.start();
    show(false);
    await vi.advanceTimersByTimeAsync(HIDDEN_GRACE_MS - HEARTBEAT_MS);
    const within = state.sent;
    expect(within).toBeGreaterThan(3);

    show(true);
    await vi.advanceTimersByTimeAsync(4 * HEARTBEAT_MS);
    expect(state.sent).toBe(within + 4);
    expect(state.answers.every(([, lapsed]) => !lapsed)).toBe(true);
  });

  it('stops sending from a page hidden past the grace, and sends at once when it is shown again', async () => {
    const { state, heartbeat, show } = page();
    heartbeat.start();
    show(false);
    await vi.advanceTimersByTimeAsync(HIDDEN_GRACE_MS + HEARTBEAT_MS);
    const before = state.sent;

    await vi.advanceTimersByTimeAsync(20 * HEARTBEAT_MS);
    expect(state.sent).toBe(before);

    show(true);
    expect(state.sent).toBe(before + 1);
    await vi.advanceTimersByTimeAsync(0);
    /* The first answer after the pause says that beats were missed; the next does not. */
    expect(state.answers.at(-1)).toEqual(['ok', true]);

    await vi.advanceTimersByTimeAsync(HEARTBEAT_MS);
    expect(state.sent).toBe(before + 2);
    expect(state.answers.at(-1)).toEqual(['ok', false]);
  });

  it('counts the grace from when the page was hidden, not from each time it is asked', async () => {
    const { state, heartbeat, show } = page();
    heartbeat.start();
    show(false);
    await vi.advanceTimersByTimeAsync(HIDDEN_GRACE_MS / 2);
    show(false);
    await vi.advanceTimersByTimeAsync(HIDDEN_GRACE_MS / 2 + HEARTBEAT_MS);
    const before = state.sent;
    await vi.advanceTimersByTimeAsync(4 * HEARTBEAT_MS);
    expect(state.sent).toBe(before);
  });

  it('a page that starts hidden is hidden from its start', async () => {
    const { state, heartbeat } = page();
    state.hidden = true;
    heartbeat.start();
    await vi.advanceTimersByTimeAsync(HIDDEN_GRACE_MS + 10 * HEARTBEAT_MS);
    expect(state.sent).toBe(Math.ceil(HIDDEN_GRACE_MS / HEARTBEAT_MS));
  });

  it('tries again after a beat that failed, and says that one was missed', async () => {
    let fail = true;
    const { state, heartbeat } = page(() => (fail ? Promise.reject(new Error('offline')) : Promise.resolve('ok')));
    heartbeat.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(state.errors).toBe(1);

    fail = false;
    await vi.advanceTimersByTimeAsync(HEARTBEAT_MS);
    expect(state.sent).toBe(2);
    expect(state.answers).toEqual([['ok', true]]);
  });

  it('restart sends at once, and only its own answer counts', async () => {
    const answers: ((value: string) => void)[] = [];
    const { state, heartbeat } = page(() => new Promise((resolve) => answers.push(resolve)));
    heartbeat.start();
    heartbeat.restart();
    expect(state.sent).toBe(2);

    answers[0]?.('stale');
    answers[1]?.('fresh');
    await vi.advanceTimersByTimeAsync(0);
    expect(state.answers).toEqual([['fresh', false]]);
  });
});

describe('afterBeat', () => {
  const answer = (control: 'CONTROL_AGENT' | 'CONTROL_HUMAN' | 'CONTROL_UNSPECIFIED', ended = false) => ({
    control,
    ended,
    expireTime: '',
  });

  it('changes nothing when the server agrees with the page', () => {
    expect(afterBeat('CONTROL_AGENT', answer('CONTROL_AGENT'), false)).toEqual({ kind: 'same' });
    expect(afterBeat('CONTROL_HUMAN', answer('CONTROL_HUMAN'), true)).toEqual({ kind: 'same' });
    expect(afterBeat('CONTROL_HUMAN', answer('CONTROL_UNSPECIFIED'), false)).toEqual({ kind: 'same' });
  });

  it('says that the browser has ended, whoever was driving', () => {
    expect(afterBeat('CONTROL_HUMAN', answer('CONTROL_UNSPECIFIED', true), false)).toEqual({ kind: 'over' });
    expect(afterBeat('CONTROL_AGENT', answer('CONTROL_AGENT', true), true)).toEqual({ kind: 'over' });
  });

  it('says why the reader no longer drives', () => {
    expect(afterBeat('CONTROL_HUMAN', answer('CONTROL_AGENT'), true)).toEqual({
      kind: 'control',
      control: 'CONTROL_AGENT',
      notice: 'inactive',
    });
    expect(afterBeat('CONTROL_HUMAN', answer('CONTROL_AGENT'), false)).toEqual({
      kind: 'control',
      control: 'CONTROL_AGENT',
      notice: 'returned',
    });
  });

  it('follows a takeover made in another tab, without a notice', () => {
    expect(afterBeat('CONTROL_AGENT', answer('CONTROL_HUMAN'), false)).toEqual({
      kind: 'control',
      control: 'CONTROL_HUMAN',
    });
  });
});

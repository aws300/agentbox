import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { FAILURE_AFTER_MS, createSubmit, failureOf } from './createSubmit';

/** A task the test settles by hand, counting its calls. */
const held = () => {
  const calls: { resolve: () => void; reject: (err: unknown) => void }[] = [];
  const task = () => new Promise<void>((resolve, reject) => void calls.push({ resolve, reject }));
  return { calls, task };
};

describe('createSubmit', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.spyOn(console, 'error').mockImplementation(() => {});
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('is busy from the press, and a second press sends nothing', async () => {
    const { calls, task } = held();
    const submit = createSubmit(task);
    submit.run();
    submit.run();
    flush();
    expect(submit.busy()).toBe(true);
    expect(calls).toHaveLength(1);

    calls[0]!.resolve();
    await vi.advanceTimersByTimeAsync(0);
    flush();
    expect(submit.busy()).toBe(false);
    expect(submit.error()).toBeUndefined();
  });

  it('holds a failure until the busy state has been seen, and never a success', async () => {
    const { calls, task } = held();
    const submit = createSubmit(task);
    submit.run();
    calls[0]!.reject(new TypeError('Failed to fetch'));
    await vi.advanceTimersByTimeAsync(FAILURE_AFTER_MS - 1);
    flush();
    expect(submit.busy()).toBe(true);
    expect(submit.error()).toBeUndefined();

    await vi.advanceTimersByTimeAsync(1);
    flush();
    expect(submit.busy()).toBe(false);
    expect(submit.error()).toEqual({ code: 'unavailable', message: 'Failed to fetch' });
  });

  it('retries with the last arguments, clearing the failure as it goes', async () => {
    const seen: string[] = [];
    let fail = true;
    const submit = createSubmit(async (name: string) => {
      seen.push(name);
      if (fail) throw Object.assign(new Error('taken'), { code: 'already_exists' });
    });
    submit.run('a');
    await vi.advanceTimersByTimeAsync(FAILURE_AFTER_MS);
    flush();
    expect(submit.error()).toEqual({ code: 'already_exists', message: 'taken' });

    fail = false;
    submit.retry();
    flush();
    expect(submit.error()).toBeUndefined();
    expect(submit.busy()).toBe(true);
    await vi.advanceTimersByTimeAsync(0);
    flush();
    expect(submit.busy()).toBe(false);
    expect(seen).toEqual(['a', 'a']);
  });

  it('names a failure by what rejected', () => {
    expect(failureOf(new TypeError('Failed to fetch')).code).toBe('unavailable');
    expect(failureOf(Object.assign(new Error('no'), { code: 'permission_denied' })).code).toBe('permission_denied');
    expect(failureOf(new Error('boom'))).toEqual({ code: 'unknown', message: 'boom' });
    expect(failureOf('text')).toEqual({ code: 'unknown', message: 'text' });
  });
});

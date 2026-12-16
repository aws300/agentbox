import { createMemo, createRoot, flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import { createLatest } from './latest';

describe('createLatest', () => {
  it('returns a write immediately, before the batch flushes', () => {
    const [get, set] = createLatest<string | null>('a');
    set('b');
    expect(get()).toBe('b');
    set(null);
    expect(get()).toBeNull();
  });

  it('still drives reactive readers', () => {
    const [get, set] = createLatest(1);
    const { doubled, dispose } = createRoot((d) => ({ doubled: createMemo(() => get() * 2), dispose: d }));
    expect(doubled()).toBe(2);
    set(5);
    flush();
    expect(doubled()).toBe(10);
    dispose();
  });
});

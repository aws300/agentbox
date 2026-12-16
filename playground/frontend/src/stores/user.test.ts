import { beforeEach, describe, expect, it, vi } from 'vitest';

const order: string[] = [];
const playgroundClient = vi.hoisted(() => ({ closeAllBoxes: vi.fn() }));
const authStore = vi.hoisted(() => ({
  logout: vi.fn(),
  userInfo: vi.fn(() => null),
  userInfoLoaded: vi.fn(() => true),
  sessionError: vi.fn(() => null),
  ensureAuthenticated: vi.fn(),
  startAuthFlow: vi.fn(),
}));

vi.mock('@/api/client', () => ({ playgroundClient }));
vi.mock('@/auth/flow', () => ({ authStore }));

import { userStore } from './user';

beforeEach(() => {
  order.length = 0;
  vi.clearAllMocks();
  authStore.logout.mockImplementation(() => {
    order.push('logout');
    return Promise.resolve();
  });
});

describe('signing out', () => {
  it('closes the boxes of every conversation first, while there is still a session to ask with', async () => {
    let answer: () => void = () => {};
    playgroundClient.closeAllBoxes.mockImplementation(() => {
      order.push('closeAllBoxes');
      return new Promise<void>((resolve) => (answer = resolve));
    });

    const leaving = userStore.signOut();
    await Promise.resolve();
    // The session is not touched until the close has been answered.
    expect(order).toEqual(['closeAllBoxes']);
    answer();
    await leaving;
    expect(order).toEqual(['closeAllBoxes', 'logout']);

    // A 401 is an answer (no sign-in is started for it), the failure is the caller's to
    // handle, and the wait is bounded.
    const [options] = playgroundClient.closeAllBoxes.mock.calls[0] as [{ probe: boolean; handled: () => boolean; signal: AbortSignal }];
    expect(options.probe).toBe(true);
    expect(options.handled()).toBe(true);
    expect(options.signal).toBeInstanceOf(AbortSignal);
  });

  it('signs out all the same when the boxes could not be closed', async () => {
    playgroundClient.closeAllBoxes.mockImplementation(() => {
      order.push('closeAllBoxes');
      return Promise.reject(new Error('no server answered'));
    });
    await expect(userStore.signOut()).resolves.toBeUndefined();
    expect(order).toEqual(['closeAllBoxes', 'logout']);
  });
});

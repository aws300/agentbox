import { RpcError } from '@/api/errors';
import { describe, expect, it } from 'vitest';
import { fetchUserInfo, hasIdentity, mapUserInfo } from './profile';

const emptyProfile = { sub: '', name: '', email: '', picture: '', groups: [] };

describe('profile hydration', () => {
  it('maps backend identity fields without changing the UI shape', () => {
    const response = {
      sub: 'user-1',
      name: 'Ada',
      email: 'ada@example.test',
      picture: 'https://example.test/ada.png',
      groups: ['admin'],
    };

    expect(hasIdentity(response)).toBe(true);
    expect(mapUserInfo(response)).toEqual(response);
  });

  it('retries empty identity responses with exponential backoff', async () => {
    let calls = 0;
    const waits: number[] = [];
    const result = await fetchUserInfo(
      () => {
        calls += 1;
        return Promise.resolve(calls === 1
          ? emptyProfile
          : { ...emptyProfile, sub: 'user-2', name: 'Grace' });
      },
      2,
      (milliseconds) => {
        waits.push(milliseconds);
        return Promise.resolve();
      },
    );

    expect(result?.name).toBe('Grace');
    expect(calls).toBe(2);
    expect(waits).toEqual([200]);
  });

  it('does not retry a definitive unauthenticated response', async () => {
    let calls = 0;
    const error = new RpcError({ code: 'unauthenticated', message: 'expired' });

    await expect(fetchUserInfo(() => {
      calls += 1;
      return Promise.reject(error);
    })).rejects.toBe(error);
    expect(calls).toBe(1);
  });

  it('does not retry a permission_denied response (group rule not met)', async () => {
    let calls = 0;
    const error = new RpcError({ code: 'permission_denied', message: 'access denied' });

    await expect(fetchUserInfo(() => {
      calls += 1;
      return Promise.reject(error);
    })).rejects.toBe(error);
    expect(calls).toBe(1);
  });

  it('retries transient unavailable responses', async () => {
    let calls = 0;
    const result = await fetchUserInfo(
      () => {
        calls += 1;
        return calls === 1
          ? Promise.reject(new RpcError({ code: 'unavailable', message: 'down' }))
          : Promise.resolve({ ...emptyProfile, sub: 'user-3', name: 'Lin' });
      },
      2,
      () => Promise.resolve(),
    );

    expect(result?.name).toBe('Lin');
    expect(calls).toBe(2);
  });
});

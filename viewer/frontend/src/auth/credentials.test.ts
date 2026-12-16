import { describe, expect, it } from 'vitest';
import type { Credentials } from './types';
import {
  COOKIE_TOKEN_TYPE,
  clearCredentials,
  createCookieMarker,
  isCookieCredentials,
  isTokenExpired,
  loadCredentials,
  saveCredentials,
} from './credentials';

class MemoryStorage implements Storage {
  private readonly values = new Map<string, string>();

  get length(): number { return this.values.size; }
  clear(): void { this.values.clear(); }
  getItem(key: string): string | null { return this.values.get(key) ?? null; }
  key(index: number): string | null { return [...this.values.keys()][index] ?? null; }
  removeItem(key: string): void { this.values.delete(key); }
  setItem(key: string, value: string): void { this.values.set(key, value); }
}

describe('credential persistence', () => {
  it('round-trips legacy credentials through local storage', () => {
    const storage = new MemoryStorage();
    const credentials: Credentials = {
      token_type: 'Bearer',
      sub: 'user-1',
      access_token: 'access',
      expires_at: '2030-01-01T00:00:00.000Z',
    };

    saveCredentials(credentials, storage);
    expect(loadCredentials(storage)).toEqual(credentials);
    clearCredentials(storage);
    expect(loadCredentials(storage)).toBeNull();
  });

  it('uses the exact Cookie marker shape and delegates expiry to the server', () => {
    const marker = createCookieMarker('user-2');
    expect(marker).toEqual({ token_type: COOKIE_TOKEN_TYPE, sub: 'user-2' });
    expect(isCookieCredentials(marker)).toBe(true);
    expect(isTokenExpired(marker, Date.UTC(2030, 0, 1))).toBe(false);
  });

  it('applies the existing five-minute Bearer expiry window', () => {
    const now = Date.UTC(2030, 0, 1, 0, 0, 0);
    const fresh: Credentials = {
      token_type: 'Bearer',
      sub: 'user-3',
      expires_at: new Date(now + 10 * 60 * 1000).toISOString(),
    };
    const nearlyExpired = {
      ...fresh,
      expires_at: new Date(now + 4 * 60 * 1000).toISOString(),
    };

    expect(isTokenExpired(fresh, now)).toBe(false);
    expect(isTokenExpired(nearlyExpired, now)).toBe(true);
  });

  it('rejects malformed or invalid JSON values', () => {
    const storage = new MemoryStorage();
    storage.setItem('credentials', '{bad json');
    expect(loadCredentials(storage)).toBeNull();
    storage.setItem('credentials', JSON.stringify({ token_type: 'Bearer' }));
    expect(loadCredentials(storage)).toBeNull();
  });
});

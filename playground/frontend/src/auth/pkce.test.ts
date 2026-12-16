import { describe, expect, it } from 'vitest';
import {
  AUTO_SIGN_IN_COOLDOWN_MS,
  OAUTH_RETURN_URL_KEY,
  OAUTH_STATE_KEY,
  PKCE_KEY,
  SIGNED_IN_AT_KEY,
  clearOAuthSession,
  createAuthorizationRequest,
  forgetSignIn,
  markSignedIn,
  readCallbackSession,
  signedInRecently,
} from './pkce';

class MemoryStorage implements Storage {
  private readonly values = new Map<string, string>();

  get length(): number { return this.values.size; }
  clear(): void { this.values.clear(); }
  getItem(key: string): string | null { return this.values.get(key) ?? null; }
  key(index: number): string | null { return [...this.values.keys()][index] ?? null; }
  removeItem(key: string): void { this.values.delete(key); }
  setItem(key: string, value: string): void { this.values.set(key, value); }
}

const location = {
  origin: 'https://example.test',
  pathname: '/app/projects',
  search: '?tab=active',
};

describe('PKCE session coordination', () => {
  it('stores verifier, state, and root-relative return URL in session storage', async () => {
    const storage = new MemoryStorage();
    const request = await createAuthorizationRequest(undefined, '/app', location, storage);

    expect(storage.getItem(PKCE_KEY)).toHaveLength(64);
    expect(storage.getItem(OAUTH_STATE_KEY)).toHaveLength(32);
    expect(storage.getItem(OAUTH_RETURN_URL_KEY)).toBe('/projects?tab=active');
    expect(request.redirectUri).toBe('https://example.test/app/auth/oidc/callback');
    expect(request.challenge).toMatch(/^[A-Za-z0-9_-]+$/);

    expect(readCallbackSession(request.state, '/app', location, storage)).toEqual({
      redirectUri: request.redirectUri,
      returnUrl: '/projects?tab=active',
      verifier: storage.getItem(PKCE_KEY),
    });
  });

  it('never stores an auth callback path as the post-login destination', async () => {
    const storage = new MemoryStorage();
    const request = await createAuthorizationRequest(undefined, '/app', {
      ...location,
      pathname: '/app/auth/oidc/callback',
      search: '?code=secret',
    }, storage);

    expect(storage.getItem(OAUTH_RETURN_URL_KEY)).toBe('/');
    expect(readCallbackSession(request.state, '/app', location, storage)?.returnUrl).toBe('/');
  });

  it('rejects state mismatches and clears all OAuth session keys', async () => {
    const storage = new MemoryStorage();
    await createAuthorizationRequest('/home', '/app', location, storage);

    expect(readCallbackSession('wrong:ignored', '/app', location, storage)).toBeNull();
    clearOAuthSession(storage);
    expect(storage.getItem(PKCE_KEY)).toBeNull();
    expect(storage.getItem(OAUTH_STATE_KEY)).toBeNull();
    expect(storage.getItem(OAUTH_RETURN_URL_KEY)).toBeNull();
  });

  it('keeps the hash of the page the sign-in started on', async () => {
    const storage = new MemoryStorage();
    await createAuthorizationRequest(undefined, '/app', { ...location, hash: '#top' }, storage);
    expect(storage.getItem(OAUTH_RETURN_URL_KEY)).toBe('/projects?tab=active#top');
  });

  it('reduces a destination that came back through the IdP to a same-origin app path', async () => {
    const storage = new MemoryStorage();
    await createAuthorizationRequest('/home', '/app', location, storage);
    const csrf = storage.getItem(OAUTH_STATE_KEY) ?? '';
    for (const forged of ['//evil.com', 'https://evil.com/', '/\\evil.com', '/auth/oidc/login']) {
      const state = `${csrf}:${btoa(encodeURIComponent(forged))}`;
      expect(readCallbackSession(state, '/app', location, storage)?.returnUrl, forged).toBe('/');
    }
  });

  it('refuses an explicit destination under /auth when the sign-in starts', async () => {
    const storage = new MemoryStorage();
    await createAuthorizationRequest('/auth/oidc/login?redirect_uri=/x', '/app', location, storage);
    expect(storage.getItem(OAUTH_RETURN_URL_KEY)).toBe('/');
  });
});

describe('the automatic sign-in loop guard', () => {
  it('is set by a completed sign-in for AUTO_SIGN_IN_COOLDOWN_MS, then lapses', () => {
    const storage = new MemoryStorage();
    expect(signedInRecently(storage, 1_000)).toBe(false);

    markSignedIn(storage, 1_000);
    expect(signedInRecently(storage, 1_000)).toBe(true);
    expect(signedInRecently(storage, 1_000 + AUTO_SIGN_IN_COOLDOWN_MS - 1)).toBe(true);
    expect(signedInRecently(storage, 1_000 + AUTO_SIGN_IN_COOLDOWN_MS)).toBe(false);
  });

  it('outlives a cleared OAuth session and is forgotten by a log-out', () => {
    const storage = new MemoryStorage();
    markSignedIn(storage, 1_000);
    clearOAuthSession(storage);
    expect(signedInRecently(storage, 2_000)).toBe(true);

    forgetSignIn(storage);
    expect(storage.getItem(SIGNED_IN_AT_KEY)).toBeNull();
    expect(signedInRecently(storage, 2_000)).toBe(false);
  });

  it('ignores a clock that went backwards and a value that is not a time', () => {
    const storage = new MemoryStorage();
    markSignedIn(storage, 5_000);
    expect(signedInRecently(storage, 4_000)).toBe(false);
    storage.setItem(SIGNED_IN_AT_KEY, 'soon');
    expect(signedInRecently(storage, 5_000)).toBe(false);
  });
});

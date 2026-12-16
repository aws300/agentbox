import { RpcError } from '@/api/errors';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { errorStore } from '@/stores/errors';
import { loadCredentials } from './credentials';
import { SIGNED_IN_AT_KEY } from './pkce';
import { isGuestMode, setGuestMode } from './session';

const authClient = vi.hoisted(() => ({
  authorize: vi.fn(),
  getUserInfo: vi.fn(),
  logout: vi.fn(),
  token: vi.fn(),
}));

vi.mock('@/api/client', () => ({ authClient }));
vi.mock('@/config', () => ({ COOKIE_ENABLED: true, ROOT_PATH: '' }));

import { authStore } from './flow';

function prepareCallback(returnUrl = '/home'): string {
  const csrf = 'contract-csrf';
  sessionStorage.setItem('oauth_state', csrf);
  sessionStorage.setItem('pkce_verifier', 'contract-verifier');
  sessionStorage.setItem('oauth_return_url', returnUrl);
  return `${csrf}:${btoa(encodeURIComponent(returnUrl))}`;
}

beforeEach(() => {
  authStore.clearSession();
  localStorage.clear();
  sessionStorage.clear();
  setGuestMode(false);
  errorStore.clear();
  vi.clearAllMocks();
});

describe('authentication coordinator', () => {
  it('stores only the Cookie marker after callback and defers profile hydration', async () => {
    authClient.token.mockResolvedValue({
      tokenType: 'Bearer',
      accessToken: 'must-not-be-stored',
      refreshToken: 'must-not-be-stored',
      idToken: 'must-not-be-stored',
      expiresIn: 3600,
      sub: 'cookie-user',
    });

    await expect(authStore.handleCallback('authorization-code', prepareCallback())).resolves.toBe(true);

    expect(loadCredentials()).toEqual({ token_type: 'Cookie', sub: 'cookie-user' });
    expect(authStore.credentials()).toEqual({ token_type: 'Cookie', sub: 'cookie-user' });
    expect(authClient.getUserInfo).not.toHaveBeenCalled();
    expect(sessionStorage.getItem('pkce_verifier')).toBeNull();
    expect(sessionStorage.getItem('oauth_state')).toBeNull();
    expect(sessionStorage.getItem('oauth_return_url')).toBe('/home');
  });

  it('clears a stale Cookie marker after an authoritative 401 probe', async () => {
    authClient.token.mockResolvedValue({ sub: 'stale-user' });
    await authStore.handleCallback('authorization-code', prepareCallback());
    authClient.getUserInfo.mockRejectedValue(
      new RpcError({ code: 'unauthenticated', message: 'expired' }),
    );

    await expect(authStore.ensureAuthenticated()).resolves.toBe(false);

    expect(authStore.credentials()).toBeNull();
    expect(loadCredentials()).toBeNull();
    expect(authStore.userInfo()).toBeNull();
    expect(authStore.userInfoLoaded()).toBe(true);
  });

  it('says nobody knows, not "signed out", when the probe itself fails', async () => {
    const down = new RpcError({ code: 'unavailable', message: 'Network error: Failed to fetch' });
    authClient.getUserInfo.mockRejectedValue(down);

    await expect(authStore.ensureAuthenticated()).resolves.toBe(false);

    expect(authStore.userInfoLoaded()).toBe(true);
    expect(authStore.sessionError()).toBe(down);
  });

  it('has no session error when the probe answers 401, and drops one when it next answers', async () => {
    authClient.getUserInfo.mockRejectedValueOnce(new RpcError({ code: 'unavailable', message: 'down' }));
    await authStore.ensureAuthenticated();
    expect(authStore.sessionError()).not.toBeNull();

    authClient.getUserInfo.mockRejectedValueOnce(new RpcError({ code: 'unauthenticated', message: 'nobody' }));
    await expect(authStore.ensureAuthenticated()).resolves.toBe(false);
    expect(authStore.sessionError()).toBeNull();
  });

  it('recognizes explicit guest responses without creating credentials', async () => {
    authClient.getUserInfo.mockResolvedValue({
      sub: 'guest',
      name: '',
      email: '',
      picture: '',
      groups: [],
    });

    await expect(authStore.ensureAuthenticated()).resolves.toBe(true);

    expect(isGuestMode()).toBe(true);
    expect(authStore.userInfo()?.sub).toBe('guest');
    expect(authStore.credentials()).toBeNull();
    expect(loadCredentials()).toBeNull();
  });

  it('cleans stale credentials and OAuth state when a guest probe succeeds', async () => {
    authClient.token.mockResolvedValue({ sub: 'stale-user' });
    await authStore.handleCallback('authorization-code', prepareCallback());
    sessionStorage.setItem('pkce_verifier', 'stale-verifier');
    sessionStorage.setItem('oauth_state', 'stale-state');
    authClient.getUserInfo.mockResolvedValue({
      sub: 'guest',
      name: '',
      email: '',
      picture: '',
      groups: [],
    });

    await expect(authStore.ensureAuthenticated()).resolves.toBe(true);

    expect(authStore.credentials()).toBeNull();
    expect(loadCredentials()).toBeNull();
    expect(sessionStorage.getItem('pkce_verifier')).toBeNull();
    expect(sessionStorage.getItem('oauth_state')).toBeNull();
    expect(sessionStorage.getItem('oauth_return_url')).toBeNull();
  });

  it('resets guest mode after a non-guest probe and when clearing a session', async () => {
    setGuestMode(true);
    authClient.getUserInfo.mockResolvedValue({
      sub: 'user-1',
      name: 'User One',
      email: 'user@example.test',
      picture: '',
      groups: [],
    });

    await expect(authStore.ensureAuthenticated()).resolves.toBe(true);
    expect(isGuestMode()).toBe(false);

    setGuestMode(true);
    authStore.clearSession();
    expect(isGuestMode()).toBe(false);
    expect(authStore.userInfo()).toBeNull();
    expect(authStore.userInfoLoaded()).toBe(false);
  });

  it('does not call the token endpoint when refreshing Cookie credentials', async () => {
    authClient.token.mockResolvedValue({ sub: 'cookie-user' });
    await authStore.handleCallback('authorization-code', prepareCallback());
    authClient.token.mockClear();

    await expect(authStore.refreshToken()).resolves.toBeUndefined();
    expect(authClient.token).not.toHaveBeenCalled();
  });

  it('starts one authorize request for concurrent authentication flows', async () => {
    let release: (() => void) | undefined;
    authClient.authorize.mockImplementation((): Promise<{ authorizeUrl: string }> =>
      new Promise<{ authorizeUrl: string }>((resolve) => {
        release = (): void => { resolve({ authorizeUrl: '' }); };
      }),
    );

    const first = authStore.startAuthFlow('/first');
    const second = authStore.startAuthFlow('/second');
    await vi.waitFor(() => { expect(authClient.authorize).toHaveBeenCalledOnce(); });

    expect(sessionStorage.getItem('oauth_return_url')).toBe('/first');
    const state = sessionStorage.getItem('oauth_state');
    expect(state).toBeTruthy();

    release?.();
    await expect(Promise.all([first, second])).resolves.toEqual([false, false]);
    expect(errorStore.last()?.error).toBe('no_authorize_url');
    expect(sessionStorage.getItem('oauth_state')).toBe(state);
  });

  it('keeps the authorize flow latched after navigation starts', async () => {
    authClient.authorize.mockResolvedValue({ authorizeUrl: '#authorize' });

    await authStore.startAuthFlow('/first');
    const state = sessionStorage.getItem('oauth_state');
    await authStore.startAuthFlow('/late-401');

    expect(authClient.authorize).toHaveBeenCalledOnce();
    expect(sessionStorage.getItem('oauth_state')).toBe(state);
    expect(sessionStorage.getItem('oauth_return_url')).toBe('/first');
  });

  it('records a completed sign-in, and a log-out forgets it', async () => {
    authClient.token.mockResolvedValue({ sub: 'cookie-user' });
    await authStore.handleCallback('authorization-code', prepareCallback());
    expect(sessionStorage.getItem(SIGNED_IN_AT_KEY)).toMatch(/^\d+$/);

    authClient.logout.mockResolvedValue({ logoutUrl: '' });
    await authStore.logout();
    expect(sessionStorage.getItem(SIGNED_IN_AT_KEY)).toBeNull();
  });
});

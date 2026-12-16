import { RpcError } from '@/api/errors';
import { errorStore } from '@/stores/errors';
import { beforeEach, describe, expect, it, vi } from 'vitest';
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
vi.mock('@/config', () => ({ COOKIE_ENABLED: false, ROOT_PATH: '' }));

import { authStore } from './flow';

function prepareCallback(returnUrl = '/home'): string {
  const csrf = 'bearer-csrf';
  sessionStorage.setItem('oauth_state', csrf);
  sessionStorage.setItem('pkce_verifier', 'bearer-verifier');
  sessionStorage.setItem('oauth_return_url', returnUrl);
  return `${csrf}:${btoa(encodeURIComponent(returnUrl))}`;
}

function mockProfile(): void {
  authClient.getUserInfo.mockResolvedValue({
    sub: 'bearer-user',
    name: 'Bearer User',
    email: 'bearer@example.test',
    picture: '',
    groups: ['users'],
  });
}

beforeEach(() => {
  authStore.clearSession();
  localStorage.clear();
  sessionStorage.clear();
  setGuestMode(false);
  vi.clearAllMocks();
  mockProfile();
});

describe('Bearer authentication coordinator', () => {
  it('stores callback tokens and hydrates the profile when Cookie mode is disabled', async () => {
    authClient.token.mockResolvedValue({
      tokenType: 'Bearer',
      accessToken: 'access-1',
      refreshToken: 'refresh-1',
      idToken: 'id-1',
      expiresIn: 3600,
      sub: 'bearer-user',
    });

    await expect(authStore.handleCallback('authorization-code', prepareCallback())).resolves.toBe(true);

    expect(loadCredentials()).toEqual(expect.objectContaining({
      token_type: 'Bearer',
      access_token: 'access-1',
      refresh_token: 'refresh-1',
      id_token: 'id-1',
      sub: 'bearer-user',
    }));
    expect(authStore.userInfo()?.email).toBe('bearer@example.test');
    expect(authStore.userInfoLoaded()).toBe(true);
    expect(isGuestMode()).toBe(false);
  });

  it('settles a profile 401 during callback and clears the new Bearer session', async () => {
    authClient.token.mockResolvedValue({
      tokenType: 'Bearer',
      accessToken: 'rejected-access',
      refreshToken: 'rejected-refresh',
      idToken: 'rejected-id',
      expiresIn: 3600,
      sub: 'bearer-user',
    });
    authClient.getUserInfo.mockRejectedValue(
      new RpcError({ code: 'unauthenticated', message: 'token rejected' }),
    );

    await expect(authStore.handleCallback('authorization-code', prepareCallback())).resolves.toBe(false);
    expect(authStore.credentials()).toBeNull();
    expect(loadCredentials()).toBeNull();
    expect(authStore.userInfoLoaded()).toBe(true);
  });

  it('refreshes Bearer credentials and preserves omitted identity fields', async () => {
    authClient.token.mockResolvedValueOnce({
      tokenType: 'Bearer',
      accessToken: 'access-old',
      refreshToken: 'refresh-old',
      idToken: 'id-old',
      expiresIn: 3600,
      sub: 'bearer-user',
    });
    await authStore.handleCallback('authorization-code', prepareCallback());
    authClient.token.mockResolvedValueOnce({
      tokenType: 'Bearer',
      accessToken: 'access-new',
      expiresIn: 1800,
    });

    await expect(authStore.refreshToken()).resolves.toBeUndefined();

    expect(authClient.token).toHaveBeenLastCalledWith({
      grantType: 'refresh_token',
      refreshToken: 'refresh-old',
    });
    expect(loadCredentials()).toEqual(expect.objectContaining({
      access_token: 'access-new',
      refresh_token: 'refresh-old',
      id_token: 'id-old',
      sub: 'bearer-user',
    }));
  });

  it('settles a callback 401 as failure without storing credentials', async () => {
    authClient.token.mockRejectedValue(
      new RpcError({ code: 'unauthenticated', message: 'invalid authorization code' }),
    );

    await expect(authStore.handleCallback('bad-code', prepareCallback())).resolves.toBe(false);
    expect(authStore.credentials()).toBeNull();
    expect(loadCredentials()).toBeNull();
  });

  it('clears expired Bearer credentials when a refresh receives 401', async () => {
    authClient.token.mockResolvedValueOnce({
      tokenType: 'Bearer',
      accessToken: 'expired-access',
      refreshToken: 'refresh-old',
      idToken: 'expired-id',
      expiresIn: -1,
      sub: 'bearer-user',
    });
    await authStore.handleCallback('authorization-code', prepareCallback());
    authClient.token.mockRejectedValueOnce(
      new RpcError({ code: 'unauthenticated', message: 'refresh expired' }),
    );

    await expect(authStore.getAccessToken()).resolves.toBeNull();
    expect(authStore.credentials()).toBeNull();
    expect(loadCredentials()).toBeNull();
  });

  it('reports a permission_denied profile read after the code exchange and clears the session', async () => {
    authClient.token.mockResolvedValue({
      tokenType: 'Bearer',
      accessToken: 'access-token',
      idToken: 'id-token',
      refreshToken: 'refresh-token',
      expiresIn: 3600,
      sub: 'user-1',
    });
    authClient.getUserInfo.mockRejectedValue(
      new RpcError({ code: 'permission_denied', error: 'permission_denied', errorCode: 7, message: 'access denied: claim "group" must contain one of [labs admin]' }),
    );

    await expect(authStore.handleCallback('authorization-code', prepareCallback())).resolves.toBe(false);

    expect(authClient.getUserInfo).toHaveBeenCalledOnce();
    expect(authStore.credentials()).toBeNull();
    expect(loadCredentials()).toBeNull();
    expect(errorStore.last()).toEqual({
      error: 'permission_denied',
      error_code: 7,
      error_description: 'access denied: claim "group" must contain one of [labs admin]',
    });
  });

  it('reports an invalid callback state instead of failing silently', async () => {
    await expect(authStore.handleCallback('code', 'not-the-pending-state')).resolves.toBe(false);
    expect(errorStore.last()?.error).toBe('invalid_state');
  });

  it('replaces a locally valid credential the backend refuses with a fresh sign-in', async () => {
    authClient.token.mockResolvedValue({
      tokenType: 'Bearer',
      accessToken: 'access-1',
      idToken: 'id-1',
      expiresIn: 3600,
      sub: 'bearer-user',
    });
    await authStore.handleCallback('authorization-code', prepareCallback());
    // Not the loop the guard is for: the sign-in completed long ago.
    sessionStorage.removeItem(SIGNED_IN_AT_KEY);
    authClient.getUserInfo.mockRejectedValue(new RpcError({ code: 'unauthenticated', message: 'revoked' }));
    authClient.authorize.mockResolvedValue({ authorizeUrl: 'https://idp.example.test/authorize' });

    await expect(authStore.signInTo('/settings')).resolves.toBe('redirecting');

    expect(loadCredentials()).toBeNull();
    expect(authClient.authorize).toHaveBeenCalledOnce();
  });
});

import { beforeEach, describe, expect, it, vi } from 'vitest';
import { RpcError } from '@/api/errors';
import { createCookieMarker, saveCredentials } from './credentials';
import { setGuestMode, setUnauthenticatedHandler } from './session';
import { authorizationHeader, handleUnauthenticated, shouldReportError } from './transport';

const expired = (): RpcError => new RpcError({ code: 'unauthenticated', message: 'expired' });

beforeEach(() => {
  localStorage.clear();
  setGuestMode(false);
  setUnauthenticatedHandler(() => Promise.resolve());
  window.history.replaceState({}, '', '/home');
});

describe('authentication transport rules', () => {
  it('selects Bearer, Cookie, and guest request modes from live state', () => {
    saveCredentials({ token_type: 'Bearer', sub: 'user-1', id_token: 'id-token', access_token: 'access-token' });
    expect(authorizationHeader()).toBe('Bearer id-token');

    saveCredentials(createCookieMarker('user-1'));
    expect(authorizationHeader()).toBeNull();

    saveCredentials({ token_type: 'Bearer', sub: 'user-1', access_token: 'access-token' });
    setGuestMode(true);
    expect(authorizationHeader()).toBeNull();
  });

  it('routes unauthenticated errors through the registered handler, on any page', async () => {
    const handler = vi.fn(() => Promise.resolve());
    setUnauthenticatedHandler(handler);
    await expect(handleUnauthenticated(expired())).resolves.toBe(true);
    window.history.replaceState({}, '', '/');
    await expect(handleUnauthenticated(expired())).resolves.toBe(true);
    expect(handler).toHaveBeenCalledTimes(2);
  });

  it('leaves an unauthenticated error on an /auth page to the caller', async () => {
    const handler = vi.fn(() => Promise.resolve());
    setUnauthenticatedHandler(handler);
    window.history.replaceState({}, '', '/auth/oidc/callback?code=expired');
    await expect(handleUnauthenticated(expired())).resolves.toBe(false);
    window.history.replaceState({}, '', '/auth/oidc/login?redirect_uri=%2Fsettings');
    await expect(handleUnauthenticated(expired())).resolves.toBe(false);
    expect(handler).not.toHaveBeenCalled();
  });

  it('does not treat other codes as a sign-in redirect', async () => {
    const handler = vi.fn(() => Promise.resolve());
    setUnauthenticatedHandler(handler);
    await expect(handleUnauthenticated(new RpcError({ code: 'permission_denied', message: 'no' }))).resolves.toBe(false);
    expect(handler).not.toHaveBeenCalled();
  });

  it('runs the unauthenticated handler once for concurrent 401 errors', async () => {
    let release: (() => void) | undefined;
    const handler = vi.fn(() => new Promise<void>((resolve) => { release = resolve; }));
    setUnauthenticatedHandler(handler);

    const first = handleUnauthenticated(expired());
    const second = handleUnauthenticated(expired());
    await vi.waitFor(() => { expect(handler).toHaveBeenCalledOnce(); });

    release?.();
    await expect(Promise.all([first, second])).resolves.toEqual([true, true]);
  });

  it('reports every error except anonymous 401s and unimplemented', () => {
    expect(shouldReportError(expired(), false)).toBe(false);
    expect(shouldReportError(expired(), true)).toBe(true);
    expect(shouldReportError(new RpcError({ code: 'unimplemented', message: 'auth is disabled' }), true)).toBe(false);
    expect(shouldReportError(new RpcError({ code: 'permission_denied', message: 'no' }), false)).toBe(true);
    expect(shouldReportError(new TypeError('boom'), false)).toBe(true);
  });
});

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { createCookieMarker, saveCredentials } from '@/auth/credentials';
import { setGuestMode, setUnauthenticatedHandler } from '@/auth/session';
import { errorStore } from '@/stores/errors';
import { RpcError } from './errors';
import { rpc } from './rpc';

const json = (body: unknown, status = 200): Response =>
  new Response(JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } });

const identity = (v: unknown): unknown => v;

beforeEach(() => {
  localStorage.clear();
  setGuestMode(false);
  setUnauthenticatedHandler(() => Promise.resolve());
  errorStore.clear();
  window.history.replaceState({}, '', '/home');
});

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('rpc', () => {
  it('POSTs Connect JSON with the bearer token and browser credentials', async () => {
    saveCredentials({ token_type: 'Bearer', sub: 'u1', id_token: 'id-token' });
    const fetchMock = vi.fn((_url: string, _init: RequestInit) => Promise.resolve(json({ sub: 'u1' })));
    vi.stubGlobal('fetch', fetchMock);

    await expect(rpc('auth.v1.AuthService/GetUserInfo', {}, identity)).resolves.toEqual({ sub: 'u1' });

    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe(`${window.location.origin}/auth.v1.AuthService/GetUserInfo`);
    expect(init).toMatchObject({ method: 'POST', body: '{}', credentials: 'include' });
    expect(init.headers).toMatchObject({
      'Content-Type': 'application/json',
      'Connect-Protocol-Version': '1',
      Authorization: 'Bearer id-token',
    });
  });

  it('sends no Authorization header in Cookie mode', async () => {
    saveCredentials(createCookieMarker('u1'));
    const fetchMock = vi.fn((_url: string, _init: RequestInit) => Promise.resolve(json({})));
    vi.stubGlobal('fetch', fetchMock);
    await rpc('viewer.v1.ViewerService/GetView', {}, identity);
    expect(fetchMock.mock.calls[0]![1].headers).not.toHaveProperty('Authorization');
  });

  it('keeps grpcmux error_description and reports the error', async () => {
    saveCredentials({ token_type: 'Bearer', sub: 'u1', id_token: 't' });
    vi.stubGlobal('fetch', () => Promise.resolve(json(
      { error: 'permission_denied', error_code: 7, error_description: 'access denied: claim "group" must contain one of [labs admin]' },
      403,
    )));

    const err = await rpc('viewer.v1.ViewerService/GetView', {}, identity).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(RpcError);
    expect(err).toMatchObject({ code: 'permission_denied', errorCode: 7, status: 403 });
    expect(errorStore.last()).toEqual({
      error: 'permission_denied',
      error_code: 7,
      error_description: 'access denied: claim "group" must contain one of [labs admin]',
    });
  });

  it('turns a 401 into the sign-in redirect and never settles', async () => {
    saveCredentials({ token_type: 'Bearer', sub: 'u1', id_token: 't' });
    const handler = vi.fn(() => Promise.resolve());
    setUnauthenticatedHandler(handler);
    vi.stubGlobal('fetch', () => Promise.resolve(json({ code: 'unauthenticated', message: 'expired' }, 401)));

    let settled = false;
    void rpc('viewer.v1.ViewerService/GetView', {}, identity).finally(() => { settled = true; });
    await vi.waitFor(() => { expect(handler).toHaveBeenCalledOnce(); });
    await new Promise((r) => setTimeout(r, 10));
    expect(settled).toBe(false);
    expect(errorStore.last()).toBeNull();
  });

  it('gives a probe its 401 as an answer: no redirect, no report, on any page', async () => {
    const handler = vi.fn(() => Promise.resolve());
    setUnauthenticatedHandler(handler);
    vi.stubGlobal('fetch', () => Promise.resolve(json({ error: 'unauthenticated', error_code: 16, error_description: 'missing authorization header' }, 401)));
    for (const page of ['/', '/settings']) {
      window.history.replaceState({}, '', page);
      await expect(rpc('auth.v1.AuthService/GetUserInfo', {}, identity, { probe: true })).rejects.toMatchObject({ code: 'unauthenticated' });
    }
    expect(handler).not.toHaveBeenCalled();
    expect(errorStore.last()).toBeNull();
  });

  it('still reports what a probe fails with when it is not a 401', async () => {
    vi.stubGlobal('fetch', () => Promise.resolve(json({ code: 'permission_denied', message: 'not in an allowed group' }, 403)));
    await expect(rpc('auth.v1.AuthService/GetUserInfo', {}, identity, { probe: true })).rejects.toMatchObject({ code: 'permission_denied' });
    expect(errorStore.last()).toMatchObject({ error: 'permission_denied' });
  });

  it('maps a network failure to unavailable and reports it', async () => {
    vi.stubGlobal('fetch', () => Promise.reject(new TypeError('Failed to fetch')));
    await expect(rpc('auth.v1.AuthService/Authorize', {}, identity)).rejects.toMatchObject({ code: 'unavailable', error: 'network_error' });
    expect(errorStore.last()).toMatchObject({ error: 'network_error', error_description: 'Network error: Failed to fetch' });
  });
});

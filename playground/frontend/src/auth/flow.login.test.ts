import { RpcError as FirstRpcError } from '@/api/errors';
import { beforeEach, describe, expect, it, vi } from 'vitest';

/*
 * `/auth/oidc/login` (`signInTo`) and the 401 handler, in Cookie mode.
 *
 * Each test imports the coordinator afresh: once a redirect has started, `startAuthFlow` keeps
 * that task latched until the page unloads (so a late 401 cannot replace the PKCE state), and a
 * test that sends the browser away would otherwise hand its task to the next one.
 */

const authClient = vi.hoisted(() => ({
  authorize: vi.fn(),
  getUserInfo: vi.fn(),
  logout: vi.fn(),
  token: vi.fn(),
}));

vi.mock('@/api/client', () => ({ authClient }));
vi.mock('@/config', () => ({ COOKIE_ENABLED: true, ROOT_PATH: '' }));

const IDP = 'https://idp.example.test/authorize?client_id=agentbox-playground';
const nobody = (): InstanceType<typeof RpcError> => new RpcError({ code: 'unauthenticated', message: 'no session' });
const user = { sub: 'user-1', name: 'User One', email: '', picture: '', groups: [] };

/**
 * The `RpcError` of the modules `fresh()` imported last: after `vi.resetModules()` the coordinator
 * checks errors with `instanceof` against its OWN copy of the class, so a test builds its errors
 * from that copy or every error looks foreign.
 */
let RpcError = FirstRpcError;

async function fresh() {
  vi.resetModules();
  ({ RpcError } = await import('@/api/errors'));
  const { authStore } = await import('./flow');
  const { errorStore } = await import('@/stores/errors');
  const { loadCredentials } = await import('./credentials');
  const { runUnauthenticatedHandler } = await import('./session');
  return { authStore, errorStore, loadCredentials, runUnauthenticatedHandler };
}

/** A completed sign-in, as `/auth/oidc/callback` leaves it. */
async function signIn(authStore: Awaited<ReturnType<typeof fresh>>['authStore']): Promise<void> {
  sessionStorage.setItem('oauth_state', 'csrf');
  sessionStorage.setItem('pkce_verifier', 'verifier');
  authClient.token.mockResolvedValue({ sub: 'cookie-user' });
  await authStore.handleCallback('code', `csrf:${btoa(encodeURIComponent('/home'))}`);
}

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  window.history.replaceState({}, '', '/');
  vi.clearAllMocks();
});

describe('/auth/oidc/login (signInTo)', () => {
  it('sends a signed-in reader straight on, without a new sign-in', async () => {
    const { authStore } = await fresh();
    authClient.getUserInfo.mockResolvedValue(user);

    await expect(authStore.signInTo('/settings')).resolves.toBe('signed-in');
    expect(authClient.authorize).not.toHaveBeenCalled();
  });

  it('sends a guest-mode backend straight on', async () => {
    const { authStore } = await fresh();
    authClient.getUserInfo.mockResolvedValue({ ...user, sub: 'guest', name: '' });

    await expect(authStore.signInTo('/settings')).resolves.toBe('signed-in');
    expect(authClient.authorize).not.toHaveBeenCalled();
  });

  it('starts the sign-in for nobody, replacing this page, and carries the destination', async () => {
    const { authStore } = await fresh();
    authClient.getUserInfo.mockRejectedValue(nobody());
    authClient.authorize.mockResolvedValue({ authorizeUrl: IDP });
    const replace = vi.spyOn(window.location, 'replace');

    await expect(authStore.signInTo('/settings?tab=a#top')).resolves.toBe('redirecting');

    expect(replace).toHaveBeenCalledWith(IDP);
    expect(sessionStorage.getItem('oauth_return_url')).toBe('/settings?tab=a#top');
    replace.mockRestore();
  });

  it('refuses an automatic sign-in moments after one completed, and says why', async () => {
    const { authStore, errorStore } = await fresh();
    await signIn(authStore);
    authClient.getUserInfo.mockRejectedValue(nobody());

    await expect(authStore.signInTo('/settings')).resolves.toBe('failed');

    expect(authClient.authorize).not.toHaveBeenCalled();
    expect(errorStore.last()?.error).toBe('sign_in_loop');
  });

  it('keeps the session and starts nothing when the backend fails for another reason', async () => {
    const { authStore, loadCredentials } = await fresh();
    await signIn(authStore);
    authClient.getUserInfo.mockRejectedValue(new RpcError({ code: 'permission_denied', message: 'not in group' }));

    await expect(authStore.signInTo('/settings')).resolves.toBe('failed');

    expect(authClient.authorize).not.toHaveBeenCalled();
    expect(loadCredentials()).toEqual({ token_type: 'Cookie', sub: 'cookie-user' });
  });

  it('starts nothing when the probe cannot be asked: nobody knows whether the reader is signed in', async () => {
    const { authStore } = await fresh();
    authClient.getUserInfo.mockRejectedValue(new RpcError({ code: 'unavailable', message: 'down' }));

    await expect(authStore.signInTo('/settings')).resolves.toBe('failed');

    expect(authClient.authorize).not.toHaveBeenCalled();
    expect(authStore.sessionError()).not.toBeNull();
  });

  it('fails, without leaving, when Authorize fails', async () => {
    const { authStore } = await fresh();
    authClient.getUserInfo.mockRejectedValue(nobody());
    authClient.authorize.mockRejectedValue(new RpcError({ code: 'unavailable', message: 'down' }));
    const replace = vi.spyOn(window.location, 'replace');

    await expect(authStore.signInTo('/settings')).resolves.toBe('failed');

    expect(replace).not.toHaveBeenCalled();
    replace.mockRestore();
  });
});

describe('the 401 handler', () => {
  it('clears the session and goes through /auth/oidc/login back to this exact URL', async () => {
    const { authStore, loadCredentials, runUnauthenticatedHandler } = await fresh();
    await signIn(authStore);
    window.history.replaceState({}, '', '/settings?tab=a#top');
    const replace = vi.spyOn(window.location, 'replace');

    await expect(runUnauthenticatedHandler()).resolves.toBe(true);

    expect(loadCredentials()).toBeNull();
    expect(authClient.authorize).not.toHaveBeenCalled();
    expect(replace).toHaveBeenCalledWith('/auth/oidc/login?redirect_uri=%2Fsettings%3Ftab%3Da%23top');
    replace.mockRestore();
  });
});

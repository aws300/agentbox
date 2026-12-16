import { describe, expect, it } from 'vitest';
import { LOGIN_PATH, appPath, isAuthPath, loginPath, safeReturnUrl } from './routes';

const ORIGIN = 'https://playground.example.test';
const safe = (raw: unknown): string => safeReturnUrl(raw, ORIGIN);

describe('appPath', () => {
  it('removes the sub-path the app is served under, and only that', () => {
    expect(appPath('/app/settings', '/app')).toBe('/settings');
    expect(appPath('/app', '/app')).toBe('/');
    expect(appPath('/app/', '/app')).toBe('/');
    expect(appPath('/application', '/app')).toBe('/application');
    expect(appPath('/settings', '')).toBe('/settings');
    expect(appPath('', '')).toBe('/');
  });
});

describe('isAuthPath', () => {
  it('is every path under /auth, the three sign-in pages included', () => {
    for (const p of ['/auth', '/auth/', '/auth/oidc/login', '/auth/oidc/callback', '/auth/oidc/logout', '/auth/x']) {
      expect(isAuthPath(p), p).toBe(true);
    }
  });

  it('is no other path', () => {
    for (const p of ['/', '/authx', '/settings', '/x/auth/oidc/login']) {
      expect(isAuthPath(p), p).toBe(false);
    }
  });
});

describe('safeReturnUrl', () => {
  it('keeps a same-origin path with its query and hash', () => {
    expect(safe('/')).toBe('/');
    expect(safe('/settings')).toBe('/settings');
    expect(safe('/settings?tab=mine#top')).toBe('/settings?tab=mine#top');
  });

  it('keeps a non-Latin path, percent-encoded the way location.pathname reports it', () => {
    expect(safe('/project/中文')).toBe('/project/%E4%B8%AD%E6%96%87');
  });

  it('refuses anything that does not start with exactly one slash', () => {
    for (const raw of [
      'https://evil.com',
      `${ORIGIN}/settings`,
      '//evil.com',
      '//evil.com/settings',
      'settings',
      'javascript:alert(1)',
      '',
      undefined,
      null,
      ['/settings'],
    ]) {
      expect(safe(raw), String(raw)).toBe('/');
    }
  });

  it('refuses the spellings a browser reads as another host', () => {
    expect(safe('/\\evil.com')).toBe('/');
    expect(safe('/\\/evil.com')).toBe('/');
    expect(safe('/\t/evil.com')).toBe('/');
    expect(safe('/\n/evil.com')).toBe('/');
    expect(safe('/\u0000/evil.com')).toBe('/');
  });

  it('never sends the reader back into /auth/*, judged after normalisation', () => {
    expect(safe('/auth/oidc/callback?code=x')).toBe('/');
    expect(safe(`${LOGIN_PATH}?redirect_uri=/settings`)).toBe('/');
    expect(safe('/./auth/oidc/login')).toBe('/');
    expect(safe('/x/../auth/oidc/login')).toBe('/');
    expect(safe('/%2e%2e/auth/oidc/login')).toBe('/');
    expect(safe('/auth')).toBe('/');
  });
});

describe('loginPath', () => {
  it('round-trips a destination through the query string', () => {
    const link = loginPath('/settings?tab=mine#top');
    expect(link).toBe('/auth/oidc/login?redirect_uri=%2Fsettings%3Ftab%3Dmine%23top');
    const back = new URL(link, ORIGIN).searchParams.get('redirect_uri');
    expect(safe(back)).toBe('/settings?tab=mine#top');
  });
});

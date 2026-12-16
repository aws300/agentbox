import type { Credentials } from './types';

export const CREDENTIALS_KEY = 'credentials';
export const COOKIE_TOKEN_TYPE = 'Cookie' as const;

export interface CookieCredentials extends Credentials {
  token_type: typeof COOKIE_TOKEN_TYPE;
  sub: string;
}

export function isCredentials(value: unknown): value is Credentials {
  return (
    typeof value === 'object' &&
    value !== null &&
    'token_type' in value &&
    typeof (value as Record<string, unknown>).token_type === 'string' &&
    'sub' in value &&
    typeof (value as Record<string, unknown>).sub === 'string'
  );
}

export function loadCredentials(storage: Storage = localStorage): Credentials | null {
  try {
    const raw = storage.getItem(CREDENTIALS_KEY);
    if (!raw) return null;
    const parsed: unknown = JSON.parse(raw);
    return isCredentials(parsed) ? parsed : null;
  } catch {
    return null;
  }
}

export function saveCredentials(
  credentials: Credentials,
  storage: Storage = localStorage,
): void {
  storage.setItem(CREDENTIALS_KEY, JSON.stringify(credentials));
}

export function clearCredentials(storage: Storage = localStorage): void {
  storage.removeItem(CREDENTIALS_KEY);
}

export function createCookieMarker(sub: string): CookieCredentials {
  return { token_type: COOKIE_TOKEN_TYPE, sub };
}

export function isCookieCredentials(
  credentials: Credentials | null,
): credentials is CookieCredentials {
  return credentials?.token_type === COOKIE_TOKEN_TYPE;
}

export function isTokenExpired(credentials: Credentials | null, now = Date.now()): boolean {
  // Cookie expiry is authoritative on the server; a 401 clears this marker.
  if (isCookieCredentials(credentials)) return false;
  if (!credentials?.expires_at) return true;
  const expiresAt = new Date(credentials.expires_at).getTime();
  return now > expiresAt - 5 * 60 * 1000;
}

export function bearerToken(credentials: Credentials | null): string | null {
  if (!credentials || isCookieCredentials(credentials)) return null;
  return credentials.id_token || credentials.access_token || null;
}

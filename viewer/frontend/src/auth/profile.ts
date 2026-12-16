import { isRpcError, type ConnectCode } from '@/api/errors';
import type { UserInfo } from './types';

interface UserInfoResponse {
  sub: string;
  name: string;
  email: string;
  picture: string;
  groups: string[];
}

/** Codes that may succeed on retry (network blips, overload, restarts). */
const RETRYABLE_CODES = new Set<ConnectCode>([
  'unavailable',
  'deadline_exceeded',
  'resource_exhausted',
  'aborted',
  'unknown',
  'internal',
]);

type GetUserInfo = () => Promise<UserInfoResponse>;
type Sleep = (milliseconds: number) => Promise<void>;

const sleep: Sleep = async (milliseconds) =>
  new Promise<void>((resolve) => setTimeout(resolve, milliseconds));

export function mapUserInfo(response: UserInfoResponse): UserInfo {
  return {
    sub: response.sub || '',
    name: response.name || '',
    email: response.email || '',
    picture: response.picture || '',
    groups: response.groups,
  };
}

export function hasIdentity(response: UserInfoResponse): boolean {
  return Boolean(response.sub || response.name || response.email || response.picture);
}

/** Fetches profile data with bounded exponential backoff for transient failures. */
export async function fetchUserInfo(
  getUserInfo: GetUserInfo,
  attempts = 4,
  wait: Sleep = sleep,
): Promise<UserInfo | null> {
  let delay = 200;
  for (let attempt = 0; attempt < attempts; attempt++) {
    try {
      const response = await getUserInfo();
      if (hasIdentity(response)) return mapUserInfo(response);
      if (attempt === attempts - 1) return null;
    } catch (error: unknown) {
      // Only transient failures are retried. A definitive answer such as
      // 401 (re-login) or 403 (not in an allowed group) is surfaced at once.
      if (isRpcError(error) && !RETRYABLE_CODES.has(error.code)) {
        throw error;
      }
      if (attempt === attempts - 1) {
        console.warn('[auth] getUserInfo failed after retries:', error);
        return null;
      }
    }
    await wait(delay);
    delay = Math.min(delay * 2, 1500);
  }
  return null;
}

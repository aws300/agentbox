/**
 * Returns the access token for the next request. The client calls it for every request, so it
 * may refresh the token at any time. It must return a JWT access token issued for agentbox by an
 * authorization server the deployment trusts. The SDK never obtains or stores tokens itself.
 */
export type TokenProvider = () => string | Promise<string>;

/** Always returns the same token. For tests and short demos: access tokens are short-lived. */
export function staticToken(token: string): TokenProvider {
  return () => token;
}

/** What a fetch function for cachedToken returns. */
export interface FetchedToken {
  token: string;
  /** When the token expires (a Date or epoch milliseconds). Absent: the token is not cached. */
  expiresAt?: Date | number;
}

/**
 * Keeps the token returned by `fetch` in memory until `leewayMs` before it expires. Concurrent
 * callers share one fetch. Nothing is written to storage.
 */
export function cachedToken(fetch: () => Promise<FetchedToken>, leewayMs = 60_000): TokenProvider {
  let token = "";
  let expiresAt = 0;
  let pending: Promise<string> | undefined;

  return () => {
    if (token && expiresAt - Date.now() > leewayMs) return token;
    pending ??= fetch()
      .then((t) => {
        token = t.token;
        expiresAt = t.expiresAt === undefined ? 0 : Number(t.expiresAt);
        return t.token;
      })
      .finally(() => {
        pending = undefined;
      });
    return pending;
  };
}

/** The Authorization header value. The token never appears in an error. */
export async function bearer(provider: TokenProvider): Promise<string> {
  const token: unknown = await provider();
  if (typeof token !== "string") throw new TypeError("agentbox: the token provider must return a string");
  const t = token.trim();
  if (!t || /\s/.test(t)) throw new Error("agentbox: the token provider returned an empty or malformed token");
  return `Bearer ${t}`;
}

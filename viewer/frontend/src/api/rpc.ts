import { BACKEND_URL, ROOT_PATH } from '@/config';
import { loadCredentials } from '@/auth/credentials';
import { authorizationHeader, handleUnauthenticated, shouldReportError } from '@/auth/transport';
import { reportError } from '@/stores/errors';
import { RpcError, parseErrorBody } from './errors';

/**
 * Connect unary over POST — the whole client.
 *
 * Connect's unary protocol is plain HTTP: `POST /<package>.<Service>/<Method>` with a JSON
 * body and a JSON answer, no framing (the template's `lib/streamClient.ts` makes the same
 * argument). Every backend serves it, so the frontend needs neither a generated client nor
 * a protobuf runtime; `types.ts` holds the message shapes. There is no server-streaming client
 * here: this app has no stream to read (`README.md` says where one is, for a product that does).
 *
 * What a generated client's interceptor used to do happens here, in order:
 *   1. `Authorization: Bearer …` from the live credentials (none in Cookie or guest mode),
 *      and `credentials: 'include'` ALWAYS — harmless without cookies, required in Cookie
 *      mode, where the browser attaches `credentials_refresh`/`credentials_token`.
 *   2. A 401 runs the single-flight sign-in redirect and the call never settles, so the page
 *      does not flash an error state while the browser is leaving. The exception is a PROBE
 *      (`RpcOptions.probe`): there a 401 is the answer "nobody is signed in", and it is thrown
 *      to the caller without a redirect and without a report.
 *   3. Every other failure is published to the error channel (`stores/errors.ts`) and thrown.
 */
export const rpcBase = (): string => (BACKEND_URL || window.location.origin) + ROOT_PATH;

export interface RpcOptions {
  /** Cancels the call. The promise then rejects with the fetch's own `AbortError`. */
  signal?: AbortSignal;
  /**
   * Return true for an error the CALLER will explain itself — a page that turns
   * `ETAG_MISMATCH` into its own localised sentence — so it is thrown without also raising
   * the global error channel. Everything else is still reported.
   */
  handled?: (error: RpcError) => boolean;
  /**
   * The call ASKS whether there is a session (`GetUserInfo`), so `unauthenticated` is an answer
   * and not a failure: it does not start the sign-in and is not reported. Without this a public
   * page could not find out that its visitor is anonymous without sending them to the IdP.
   */
  probe?: boolean;
}

/** The headers every call carries: the protocol version and, in token mode, the bearer. */
export function rpcHeaders(contentType: string): Record<string, string> {
  const headers: Record<string, string> = {
    'Content-Type': contentType,
    'Connect-Protocol-Version': '1',
  };
  const auth = authorizationHeader();
  if (auth) headers.Authorization = auth;
  return headers;
}

export const isAbortError = (cause: unknown): boolean =>
  typeof cause === 'object' && cause !== null && (cause as { name?: unknown }).name === 'AbortError';

/**
 * A fetch that never got an answer: offline, DNS, CORS, a TLS failure. `unavailable` is the
 * Connect code for "try again", which is what the retry rules key on.
 */
export function networkError(cause: unknown): RpcError {
  const message = cause instanceof Error ? cause.message : String(cause);
  return new RpcError({ code: 'unavailable', error: 'network_error', message: `Network error: ${message}` });
}

export async function rpc<T>(
  method: string,
  request: object,
  decode: (json: unknown) => T,
  options: RpcOptions = {},
): Promise<T> {
  let response: Response;
  let text: string;
  try {
    response = await fetch(`${rpcBase()}/${method}`, {
      method: 'POST',
      headers: rpcHeaders('application/json'),
      body: JSON.stringify(request),
      credentials: 'include',
      signal: options.signal,
    });
    text = await response.text();
  } catch (cause: unknown) {
    // An abort is the caller's own decision, not a failure to report.
    if (isAbortError(cause)) throw cause;
    throw fail(networkError(cause), options.handled);
  }

  if (!response.ok) {
    const error = parseErrorBody(response.status, text);
    if (options.probe && error.code === 'unauthenticated') throw error;
    if (await handleUnauthenticated(error)) return new Promise<never>(() => {});
    throw fail(error, options.handled);
  }
  return decode(text ? (JSON.parse(text) as unknown) : {});
}

/** Publishes `error` to the global error channel unless it is exempt, and returns it. */
export function fail(error: RpcError, handled?: (error: RpcError) => boolean): RpcError {
  if (handled?.(error)) return error;
  if (shouldReportError(error, loadCredentials() !== null)) reportError(error);
  return error;
}

import { handleUnauthenticated } from '@/auth/transport';
import { RpcError, connectError, parseErrorBody } from './errors';
import { isAbortError, networkError, rpcBase, rpcHeaders } from './rpc';

/**
 * Connect SERVER-STREAMING over `fetch` — the other half of the client (`rpc.ts` is unary).
 *
 * ── The protocol, which is small enough to write by hand ─────────────────────
 *
 * https://connectrpc.com/docs/protocol#streaming-rpcs
 *
 *   request   POST /<package>.<Service>/<Method>
 *             Content-Type: application/connect+json
 *             Connect-Protocol-Version: 1, Connect-Timeout-Ms: <deadline>
 *             body: ONE envelope holding the request message as JSON
 *   response  HTTP 200 and Content-Type application/connect+json, then a sequence of
 *             envelopes: N message envelopes and exactly one end-of-stream envelope
 *   envelope  1 flag byte · 4-byte big-endian length · that many bytes of payload
 *             flag 0x01  the payload is compressed (never requested here, so an error)
 *             flag 0x02  end of stream; the payload is JSON, an object with an optional
 *                        error (the same object a failed unary call answers) and optional
 *                        trailing metadata
 *
 * The HTTP status of a stream is 200 even when the call fails: the failure is the error
 * member of the last envelope. A non-200 answer (or one that is not connect+json) therefore
 * did not come from the handler but from something in front of it — the auth layer's 401/403,
 * a gateway's 502 — and is parsed like a unary error body.
 *
 * Only the RESPONSE streams. The request is a complete body, so this needs no request
 * streaming (`duplex: 'half'`) and works over HTTP/1.1 and in every current browser.
 *
 * ── One call, never repeated ─────────────────────────────────────────────────
 *
 * The stream this app reads is a turn of a conversation (`playgroundClient.chat`): a request
 * with an effect. A call that ends early is therefore reported to the reader, who decides
 * whether to send the message again; nothing here re-opens a stream by itself. (The template
 * this client was ported from had a re-subscribe loop for watch streams; it is left out.)
 */

const FLAG_COMPRESSED = 0x01;
const FLAG_END_STREAM = 0x02;
const HEADER_BYTES = 5;

/** Largest payload accepted for one envelope. Guards against reading garbage as a length. */
export const MAX_ENVELOPE_BYTES = 4 * 1024 * 1024;

export interface Envelope {
  flags: number;
  data: Uint8Array;
}

/** Wraps one payload in a Connect envelope. */
export function encodeEnvelope(data: Uint8Array, flags = 0): Uint8Array<ArrayBuffer> {
  const out = new Uint8Array(HEADER_BYTES + data.length);
  out[0] = flags;
  new DataView(out.buffer).setUint32(1, data.length, false);
  out.set(data, HEADER_BYTES);
  return out;
}

/**
 * Reassembles envelopes from network chunks.
 *
 * A chunk boundary has nothing to do with an envelope boundary: one read may hold several
 * envelopes, or stop in the middle of a payload, or in the middle of the five header bytes.
 * `push` returns the envelopes a chunk COMPLETED and keeps the remainder for the next one.
 */
export class EnvelopeReader {
  private buffer: Uint8Array = new Uint8Array(0);

  push(chunk: Uint8Array): Envelope[] {
    if (this.buffer.length === 0) this.buffer = chunk;
    else {
      const joined = new Uint8Array(this.buffer.length + chunk.length);
      joined.set(this.buffer, 0);
      joined.set(chunk, this.buffer.length);
      this.buffer = joined;
    }

    const out: Envelope[] = [];
    let offset = 0;
    while (this.buffer.length - offset >= HEADER_BYTES) {
      const view = new DataView(this.buffer.buffer, this.buffer.byteOffset + offset, HEADER_BYTES);
      const length = view.getUint32(1, false);
      if (length > MAX_ENVELOPE_BYTES) {
        throw new RpcError({
          code: 'resource_exhausted',
          message: `stream envelope of ${length} bytes exceeds the ${MAX_ENVELOPE_BYTES} byte limit`,
        });
      }
      if (this.buffer.length - offset - HEADER_BYTES < length) break;
      const start = offset + HEADER_BYTES;
      // `slice` copies: the envelope must not alias a buffer the next push replaces.
      out.push({ flags: view.getUint8(0), data: this.buffer.slice(start, start + length) });
      offset = start + length;
    }
    this.buffer = offset === 0 ? this.buffer : this.buffer.slice(offset);
    return out;
  }

  /** Bytes received that do not yet form a whole envelope. */
  get pending(): number {
    return this.buffer.length;
  }
}

export interface StreamOptions {
  /** Cancels the call; the iteration then simply ends. */
  signal?: AbortSignal;
  /**
   * The call's deadline, sent as `Connect-Timeout-Ms`. The server ends the stream with
   * `deadline_exceeded` when it passes.
   */
  timeoutMs?: number;
}

export const DEFAULT_STREAM_TIMEOUT_MS = 45_000;

/** How long past the deadline the client waits for the server's own `deadline_exceeded`. */
const DEADLINE_GRACE_MS = 5_000;

const utf8Encoder = new TextEncoder();

function parseJson(data: Uint8Array): unknown {
  try {
    return JSON.parse(new TextDecoder().decode(data)) as unknown;
  } catch {
    throw new RpcError({ code: 'internal', message: 'stream envelope is not valid JSON' });
  }
}

/**
 * Calls one server-streaming method and yields its messages as they arrive.
 *
 * The iteration ENDS when the server ends the stream cleanly or `options.signal` aborts, and
 * THROWS an `RpcError` when the stream ends with an error — including `deadline_exceeded`
 * when the deadline passes, and `unavailable` when the connection drops before the
 * end-of-stream envelope. Nothing is published to the global error channel from here: a
 * stream's errors are said by the control that opened it.
 *
 * Auth is the unary client's: the bearer header in token mode, cookies always, and a 401
 * runs the single-flight sign-in redirect, after which the call never settles.
 */
export async function* serverStream<T>(
  method: string,
  request: object,
  decode: (json: unknown) => T,
  options: StreamOptions = {},
): AsyncGenerator<T, void, void> {
  const outer = options.signal;
  if (outer?.aborted) return;
  const timeoutMs = options.timeoutMs ?? DEFAULT_STREAM_TIMEOUT_MS;

  // One controller for both ways the call is cut short: the caller's signal, and the local
  // deadline that backs up the server's in case its end-of-stream never arrives.
  const controller = new AbortController();
  let timedOut = false;
  const onOuterAbort = (): void => controller.abort();
  outer?.addEventListener('abort', onOuterAbort, { once: true });
  const timer = setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, timeoutMs + DEADLINE_GRACE_MS);

  const interrupted = (cause: unknown): RpcError | null => {
    if (!isAbortError(cause) && !controller.signal.aborted) return networkError(cause);
    if (timedOut) return new RpcError({ code: 'deadline_exceeded', message: 'stream deadline exceeded' });
    return null; // the caller aborted
  };

  let reader: ReadableStreamDefaultReader<Uint8Array> | undefined;
  try {
    let response: Response;
    try {
      response = await fetch(`${rpcBase()}/${method}`, {
        method: 'POST',
        headers: { ...rpcHeaders('application/connect+json'), 'Connect-Timeout-Ms': String(timeoutMs) },
        body: encodeEnvelope(utf8Encoder.encode(JSON.stringify(request))),
        credentials: 'include',
        signal: controller.signal,
      });
    } catch (cause: unknown) {
      const error = interrupted(cause);
      if (error) throw error;
      return;
    }

    const contentType = response.headers.get('content-type') ?? '';
    if (!response.ok || !contentType.startsWith('application/connect+json')) {
      let text = '';
      try {
        text = await response.text();
      } catch (cause: unknown) {
        const error = interrupted(cause);
        if (error) throw error;
        return;
      }
      const error = response.ok
        ? new RpcError({
            code: 'unknown',
            message: `expected application/connect+json, got ${contentType || 'no content type'}`,
            status: response.status,
          })
        : parseErrorBody(response.status, text);
      if (await handleUnauthenticated(error)) return await new Promise<never>(() => {});
      throw error;
    }
    if (!response.body) {
      throw new RpcError({ code: 'internal', message: 'streaming response has no body' });
    }

    reader = response.body.getReader();
    const envelopes = new EnvelopeReader();
    for (;;) {
      let chunk: ReadableStreamReadResult<Uint8Array>;
      try {
        chunk = await reader.read();
      } catch (cause: unknown) {
        const error = interrupted(cause);
        if (error) throw error;
        return;
      }
      if (outer?.aborted) return;
      if (chunk.done) {
        // The body closed without an end-of-stream envelope: a dropped connection, or a proxy
        // that cut the response. Not a clean end, so it must not read as one.
        throw new RpcError({ code: 'unavailable', message: 'stream closed before its end-of-stream envelope' });
      }
      for (const envelope of envelopes.push(chunk.value)) {
        if (envelope.flags & FLAG_COMPRESSED) {
          throw new RpcError({ code: 'internal', message: 'received a compressed envelope without asking for one' });
        }
        if (envelope.flags & FLAG_END_STREAM) {
          const end = parseJson(envelope.data);
          const failure = typeof end === 'object' && end !== null ? (end as { error?: unknown }).error : undefined;
          if (failure === undefined || failure === null) return;
          const error = connectError(failure, 'unknown', response.status);
          if (await handleUnauthenticated(error)) return await new Promise<never>(() => {});
          throw error;
        }
        yield decode(parseJson(envelope.data));
        if (outer?.aborted) return;
      }
    }
  } finally {
    clearTimeout(timer);
    outer?.removeEventListener('abort', onOuterAbort);
    // Also reached when the consumer stops iterating (a `break`, a thrown handler): release
    // the connection instead of leaving the response to be read by nobody.
    controller.abort();
    void reader?.cancel().catch(() => undefined);
  }
}

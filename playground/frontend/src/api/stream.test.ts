import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { saveCredentials } from '@/auth/credentials';
import { setGuestMode, setUnauthenticatedHandler } from '@/auth/session';
import { errorStore } from '@/stores/errors';
import { RpcError } from './errors';
import {
  EnvelopeReader,
  MAX_ENVELOPE_BYTES,
  encodeEnvelope,
  serverStream,
} from './stream';

const utf8 = new TextEncoder();
const message = (value: unknown): Uint8Array => encodeEnvelope(utf8.encode(JSON.stringify(value)));
const endOfStream = (value: unknown = {}): Uint8Array => encodeEnvelope(utf8.encode(JSON.stringify(value)), 0x02);

function concat(...parts: Uint8Array[]): Uint8Array {
  const out = new Uint8Array(parts.reduce((total, part) => total + part.length, 0));
  let offset = 0;
  for (const part of parts) {
    out.set(part, offset);
    offset += part.length;
  }
  return out;
}

/** A complete streaming response whose body arrives in exactly the given chunks. */
function streamResponse(chunks: Uint8Array[], init: { status?: number; contentType?: string } = {}): Response {
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) controller.enqueue(chunk);
      controller.close();
    },
  });
  return new Response(body, {
    status: init.status ?? 200,
    headers: { 'content-type': init.contentType ?? 'application/connect+json' },
  });
}

/**
 * A fetch whose response body stays open after `chunks`, and fails the way a real one does
 * when the request's signal aborts.
 */
function openEndedFetch(chunks: Uint8Array[]) {
  const state = { aborted: false };
  const fetchMock = vi.fn((_url: string, init: RequestInit) => {
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        for (const chunk of chunks) controller.enqueue(chunk);
        init.signal?.addEventListener('abort', () => {
          state.aborted = true;
          controller.error(new DOMException('The operation was aborted.', 'AbortError'));
        });
      },
    });
    return Promise.resolve(new Response(body, { headers: { 'content-type': 'application/connect+json' } }));
  });
  return { fetchMock, state };
}

async function collect<T>(iterable: AsyncIterable<T>): Promise<T[]> {
  const out: T[] = [];
  for await (const item of iterable) out.push(item);
  return out;
}

const identity = (value: unknown): unknown => value;

beforeEach(() => {
  localStorage.clear();
  setGuestMode(false);
  setUnauthenticatedHandler(() => Promise.resolve());
  errorStore.clear();
  window.history.replaceState({}, '', '/notes');
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe('EnvelopeReader', () => {
  it('returns several envelopes that arrive in one chunk', () => {
    const reader = new EnvelopeReader();
    const envelopes = reader.push(concat(message({ n: 1 }), message({ n: 2 }), endOfStream()));
    expect(envelopes.map((e) => e.flags)).toEqual([0, 0, 2]);
    expect(envelopes.map((e) => new TextDecoder().decode(e.data))).toEqual(['{"n":1}', '{"n":2}', '{}']);
    expect(reader.pending).toBe(0);
  });

  it('reassembles an envelope split anywhere, including inside its header', () => {
    const bytes = concat(message({ title: 'héllo ✓' }), message({ n: 2 }));
    for (let cut = 1; cut < bytes.length; cut++) {
      const reader = new EnvelopeReader();
      const got = [...reader.push(bytes.slice(0, cut)), ...reader.push(bytes.slice(cut))];
      expect(got.map((e) => JSON.parse(new TextDecoder().decode(e.data)) as unknown)).toEqual([
        { title: 'héllo ✓' },
        { n: 2 },
      ]);
      expect(reader.pending).toBe(0);
    }
  });

  it('reassembles an envelope delivered one byte at a time', () => {
    const reader = new EnvelopeReader();
    const bytes = message({ n: 7 });
    const got = [...bytes].flatMap((byte) => reader.push(Uint8Array.of(byte)));
    expect(got).toHaveLength(1);
    expect(new TextDecoder().decode(got[0]!.data)).toBe('{"n":7}');
  });

  it('keeps an incomplete tail pending and handles an empty payload', () => {
    const reader = new EnvelopeReader();
    const tail = message({ n: 1 }).slice(0, 7);
    const got = reader.push(concat(encodeEnvelope(new Uint8Array(0)), tail));
    expect(got).toHaveLength(1);
    expect(got[0]!.data).toHaveLength(0);
    expect(reader.pending).toBe(7);
  });

  it('does not alias the chunk it was given', () => {
    const reader = new EnvelopeReader();
    const chunk = message({ n: 1 });
    const [envelope] = reader.push(chunk);
    chunk.fill(0);
    expect(new TextDecoder().decode(envelope!.data)).toBe('{"n":1}');
  });

  it('rejects a length beyond the limit instead of buffering it', () => {
    const header = new Uint8Array(5);
    new DataView(header.buffer).setUint32(1, MAX_ENVELOPE_BYTES + 1, false);
    expect(() => new EnvelopeReader().push(header)).toThrowError(RpcError);
  });
});

describe('serverStream', () => {
  it('POSTs one enveloped JSON request with the stream headers and yields decoded messages', async () => {
    saveCredentials({ token_type: 'Bearer', sub: 'u1', id_token: 'id-token' });
    const all = concat(message({ type: 'A' }), message({ type: 'B' }), endOfStream({ metadata: { k: ['v'] } }));
    // Chunk boundaries that fall inside a header and inside a payload.
    const chunks = [all.slice(0, 3), all.slice(3, 20), all.slice(20)];
    const fetchMock = vi.fn((_url: string, _init: RequestInit) => Promise.resolve(streamResponse(chunks)));
    vi.stubGlobal('fetch', fetchMock);

    const got = await collect(serverStream('x.v1.S/Watch', { q: 1 }, identity, { timeoutMs: 30_000 }));
    expect(got).toEqual([{ type: 'A' }, { type: 'B' }]);

    const [url, init] = fetchMock.mock.calls[0]!;
    expect(url).toBe(`${window.location.origin}/x.v1.S/Watch`);
    expect(init).toMatchObject({ method: 'POST', credentials: 'include' });
    expect(init.headers).toMatchObject({
      'Content-Type': 'application/connect+json',
      'Connect-Protocol-Version': '1',
      'Connect-Timeout-Ms': '30000',
      Authorization: 'Bearer id-token',
    });
    const [envelope] = new EnvelopeReader().push(init.body as Uint8Array);
    expect(envelope!.flags).toBe(0);
    expect(new TextDecoder().decode(envelope!.data)).toBe('{"q":1}');
  });

  it('throws the end-of-stream error, with its ErrorInfo, after yielding what came before', async () => {
    const end = endOfStream({
      error: {
        code: 'aborted',
        message: 'etag mismatch',
        details: [{ type: 'google.rpc.ErrorInfo', value: '', debug: { reason: 'ETAG_MISMATCH', domain: 'note.v1' } }],
      },
    });
    vi.stubGlobal('fetch', () => Promise.resolve(streamResponse([message({ n: 1 }), end])));

    const got: unknown[] = [];
    const error = await (async () => {
      try {
        for await (const item of serverStream('x.v1.S/Watch', {}, identity)) got.push(item);
        return undefined;
      } catch (caught: unknown) {
        return caught;
      }
    })();
    expect(got).toEqual([{ n: 1 }]);
    expect(error).toBeInstanceOf(RpcError);
    expect(error).toMatchObject({ code: 'aborted', message: 'etag mismatch', reason: 'ETAG_MISMATCH' });
    // A stream's errors are the subscriber's to judge; nothing reaches the global toast here.
    expect(errorStore.last()).toBeNull();
  });

  it('reports a body that closes without an end-of-stream envelope as unavailable', async () => {
    vi.stubGlobal('fetch', () => Promise.resolve(streamResponse([message({ n: 1 })])));
    await expect(collect(serverStream('x.v1.S/Watch', {}, identity))).rejects.toMatchObject({ code: 'unavailable' });
  });

  it('parses a non-streaming error answer from the layer in front of the handler', async () => {
    saveCredentials({ token_type: 'Bearer', sub: 'u1', id_token: 't' });
    const body = JSON.stringify({ error: 'permission_denied', error_code: 7, error_description: 'no' });
    vi.stubGlobal('fetch', () =>
      Promise.resolve(new Response(body, { status: 403, headers: { 'content-type': 'application/json' } })),
    );
    await expect(collect(serverStream('x.v1.S/Watch', {}, identity))).rejects.toMatchObject({
      code: 'permission_denied',
      message: 'no',
      status: 403,
    });
  });

  it('maps a failed fetch to unavailable', async () => {
    vi.stubGlobal('fetch', () => Promise.reject(new TypeError('Failed to fetch')));
    await expect(collect(serverStream('x.v1.S/Watch', {}, identity))).rejects.toMatchObject({
      code: 'unavailable',
      error: 'network_error',
    });
  });

  it('runs the single-flight sign-in handler on a 401 and never settles', async () => {
    saveCredentials({ token_type: 'Bearer', sub: 'u1', id_token: 't' });
    const handler = vi.fn(() => Promise.resolve());
    setUnauthenticatedHandler(handler);
    vi.stubGlobal('fetch', () =>
      Promise.resolve(
        new Response(JSON.stringify({ code: 'unauthenticated', message: 'expired' }), {
          status: 401,
          headers: { 'content-type': 'application/json' },
        }),
      ),
    );
    let settled = false;
    void collect(serverStream('x.v1.S/Watch', {}, identity)).then(
      () => (settled = true),
      () => (settled = true),
    );
    await vi.waitFor(() => expect(handler).toHaveBeenCalledTimes(1));
    await new Promise((resolve) => setTimeout(resolve, 10));
    expect(settled).toBe(false);
  });

  it('runs the sign-in handler when the stream itself ends unauthenticated', async () => {
    saveCredentials({ token_type: 'Bearer', sub: 'u1', id_token: 't' });
    const handler = vi.fn(() => Promise.resolve());
    setUnauthenticatedHandler(handler);
    const end = endOfStream({ error: { code: 'unauthenticated', message: 'token expired' } });
    vi.stubGlobal('fetch', () => Promise.resolve(streamResponse([end])));
    void collect(serverStream('x.v1.S/Watch', {}, identity)).catch(() => undefined);
    await vi.waitFor(() => expect(handler).toHaveBeenCalledTimes(1));
  });

  it('ends quietly when the caller aborts, and cancels the request', async () => {
    const { fetchMock, state } = openEndedFetch([message({ n: 1 })]);
    vi.stubGlobal('fetch', fetchMock);
    const stop = new AbortController();

    const got: unknown[] = [];
    const done = (async () => {
      for await (const item of serverStream('x.v1.S/Watch', {}, identity, { signal: stop.signal })) got.push(item);
    })();
    await vi.waitFor(() => expect(got).toEqual([{ n: 1 }]));
    stop.abort();
    await expect(done).resolves.toBeUndefined();
    expect(state.aborted).toBe(true);
  });

  it('makes no request when the signal is already aborted', async () => {
    const fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
    const stop = new AbortController();
    stop.abort();
    await expect(collect(serverStream('x.v1.S/Watch', {}, identity, { signal: stop.signal }))).resolves.toEqual([]);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('cancels the request when the consumer stops iterating', async () => {
    const { fetchMock, state } = openEndedFetch([message({ n: 1 }), message({ n: 2 })]);
    vi.stubGlobal('fetch', fetchMock);
    for await (const item of serverStream('x.v1.S/Watch', {}, identity)) {
      expect(item).toEqual({ n: 1 });
      break;
    }
    expect(state.aborted).toBe(true);
  });

  it('gives up with deadline_exceeded when the server never ends the stream', async () => {
    vi.useFakeTimers();
    const { fetchMock, state } = openEndedFetch([message({ n: 1 })]);
    vi.stubGlobal('fetch', fetchMock);
    const result = collect(serverStream('x.v1.S/Watch', {}, identity, { timeoutMs: 1_000 })).catch(
      (error: unknown) => error,
    );
    await vi.advanceTimersByTimeAsync(1_000 + 5_000 + 1);
    expect(await result).toMatchObject({ code: 'deadline_exceeded' });
    expect(state.aborted).toBe(true);
  });
});

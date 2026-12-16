import { describe, expect, it } from 'vitest';
import {
  RpcError,
  codeFromHttpStatus,
  connectError,
  decodeErrorInfo,
  describeError,
  errorReason,
  parseErrorBody,
} from './errors';

describe('parseErrorBody', () => {
  it('reads grpcmux snake_case errors', () => {
    const err = parseErrorBody(403, JSON.stringify({ error: 'permission_denied', error_code: 7, error_description: 'access denied' }));
    expect(err).toMatchObject({ code: 'permission_denied', error: 'permission_denied', errorCode: 7, message: 'access denied', status: 403 });
  });

  it('reads the camelCase variant and keeps a custom error string', () => {
    const err = parseErrorBody(429, JSON.stringify({ error: 'quota_exceeded', errorCode: 1001, errorDescription: 'too many' }));
    expect(err).toMatchObject({ code: 'unavailable', error: 'quota_exceeded', errorCode: 1001, message: 'too many' });
  });

  it('reads Connect errors', () => {
    const err = parseErrorBody(401, JSON.stringify({ code: 'unauthenticated', message: 'expired' }));
    expect(err).toMatchObject({ code: 'unauthenticated', error: 'unauthenticated', errorCode: 16, message: 'expired' });
  });

  it('falls back to the HTTP status for bodies that say nothing', () => {
    expect(parseErrorBody(502, '<html>Bad gateway</html>')).toMatchObject({ code: 'unavailable', message: '<html>Bad gateway</html>' });
    expect(parseErrorBody(500, '')).toMatchObject({ code: 'unknown', message: 'HTTP 500' });
    expect(codeFromHttpStatus(403)).toBe('permission_denied');
  });
});

describe('describeError', () => {
  it('reports the original error string, description and code', () => {
    const err = new RpcError({ code: 'resource_exhausted', error: 'quota_exceeded', errorCode: 1001, message: 'too many' });
    expect(describeError(err)).toEqual({ error: 'quota_exceeded', error_description: 'too many', error_code: 1001 });
  });

  it('works for every Connect code', () => {
    expect(describeError(new RpcError({ code: 'unauthenticated', message: 'missing authorization header' }))).toEqual({
      error: 'unauthenticated', error_description: 'missing authorization header', error_code: 16,
    });
    expect(describeError(new RpcError({ code: 'deadline_exceeded', message: '' }))).toEqual({
      error: 'deadline_exceeded', error_description: 'deadline exceeded', error_code: 4,
    });
  });

  it('unwraps an IdP error embedded by the backend', () => {
    const err = parseErrorBody(401, JSON.stringify({
      code: 'unauthenticated',
      message: 'token endpoint: {"error":"invalid_grant", "error_code":4026, "error_description":"authorization code is malformed"}',
    }));
    expect(describeError(err)).toMatchObject({
      error: 'unauthenticated', cause: 'invalid_grant', error_description: 'authorization code is malformed',
    });
  });

  it('describes non-RPC failures', () => {
    expect(describeError(new TypeError('Failed to fetch'))).toEqual({ error: 'TypeError', error_description: 'Failed to fetch' });
    expect(describeError('boom')).toEqual({ error: 'unknown', error_description: 'boom' });
  });
});

// ── google.rpc.ErrorInfo ─────────────────────────────────────────────────────

/** Minimal protobuf writer: enough to serialize an ErrorInfo the way a backend does. */
const utf8 = new TextEncoder();
function varint(value: number): number[] {
  const out: number[] = [];
  let rest = value;
  while (rest > 0x7f) {
    out.push((rest & 0x7f) | 0x80);
    rest = Math.floor(rest / 128);
  }
  out.push(rest);
  return out;
}
const lengthDelimited = (fieldNumber: number, bytes: ArrayLike<number>): number[] => [
  ...varint(fieldNumber * 8 + 2),
  ...varint(bytes.length),
  ...Array.from(bytes),
];
const text = (fieldNumber: number, value: string): number[] => lengthDelimited(fieldNumber, utf8.encode(value));

function errorInfoBytes(reason: string, scope: string, metadata: Record<string, string> = {}): Uint8Array {
  const bytes = [...text(1, reason), ...text(2, scope)];
  for (const [key, value] of Object.entries(metadata)) {
    bytes.push(...lengthDelimited(3, [...text(1, key), ...text(2, value)]));
  }
  return Uint8Array.from(bytes);
}

const base64 = (bytes: Uint8Array, padded = true): string => {
  const encoded = btoa(String.fromCharCode(...bytes));
  return padded ? encoded : encoded.replace(/=+$/, '');
};

describe('decodeErrorInfo', () => {
  it('reads reason, domain and metadata off the wire', () => {
    const bytes = errorInfoBytes('ETAG_MISMATCH', 'note.v1', { id: 'n-1', expected: 'W/"3"' });
    expect(decodeErrorInfo(bytes)).toEqual({
      reason: 'ETAG_MISMATCH',
      domain: 'note.v1',
      metadata: { id: 'n-1', expected: 'W/"3"' },
    });
  });

  it('reads multi-byte text and values longer than one length byte', () => {
    const long = 'é'.repeat(200);
    expect(decodeErrorInfo(errorInfoBytes('R', 'd', { k: long }))?.metadata.k).toBe(long);
  });

  it('skips fields it does not know', () => {
    // field 9 as a varint, field 10 as fixed32, field 11 as fixed64, then the reason.
    const bytes = Uint8Array.from([
      ...varint(9 * 8), ...varint(300),
      ...varint(10 * 8 + 5), 1, 2, 3, 4,
      ...varint(11 * 8 + 1), 1, 2, 3, 4, 5, 6, 7, 8,
      ...text(1, 'NOTE_NOT_FOUND'),
    ]);
    expect(decodeErrorInfo(bytes)).toMatchObject({ reason: 'NOTE_NOT_FOUND', domain: '' });
  });

  it('returns null for bytes that are not a message', () => {
    expect(decodeErrorInfo(Uint8Array.from([0x0a, 0x7f, 0x41]))).toBeNull(); // length runs past the end
    expect(decodeErrorInfo(Uint8Array.from([0x0b]))).toBeNull(); // wire type 3 (group)
  });
});

describe('error details', () => {
  const connectBody = (detail: object, code = 'aborted'): string =>
    JSON.stringify({ code, message: 'etag does not match', details: [detail] });

  it('surfaces the ErrorInfo of a Connect error from its protobuf value', () => {
    const value = base64(errorInfoBytes('ETAG_MISMATCH', 'note.v1'), false);
    const err = parseErrorBody(409, connectBody({ type: 'google.rpc.ErrorInfo', value }));
    expect(err).toMatchObject({ code: 'aborted', message: 'etag does not match', reason: 'ETAG_MISMATCH' });
    expect(err.info).toEqual({ reason: 'ETAG_MISMATCH', domain: 'note.v1', metadata: {} });
    expect(err.details).toHaveLength(1);
  });

  it('accepts padded base64 and a type that kept its URL prefix', () => {
    const value = base64(errorInfoBytes('NOTE_NOT_FOUND', 'note.v1'));
    const err = parseErrorBody(404, connectBody({ type: 'type.googleapis.com/google.rpc.ErrorInfo', value }, 'not_found'));
    expect(err.reason).toBe('NOTE_NOT_FOUND');
  });

  it('prefers the protobuf value over the debug rendering, and falls back to debug', () => {
    const value = base64(errorInfoBytes('FROM_VALUE', 'note.v1'));
    const debug = { reason: 'FROM_DEBUG', domain: 'note.v1', metadata: { a: 'b' } };
    expect(parseErrorBody(409, connectBody({ type: 'google.rpc.ErrorInfo', value, debug })).reason).toBe('FROM_VALUE');
    expect(parseErrorBody(409, connectBody({ type: 'google.rpc.ErrorInfo', debug })).info).toEqual(debug);
    expect(parseErrorBody(409, connectBody({ type: 'google.rpc.ErrorInfo', value: '!!not base64!!', debug })).reason).toBe(
      'FROM_DEBUG',
    );
  });

  it('ignores other detail types and malformed entries', () => {
    const body = JSON.stringify({
      code: 'invalid_argument',
      message: 'bad',
      details: [null, 'x', { value: 'AAAA' }, { type: 'google.rpc.BadRequest', value: 'CgA' }],
    });
    const err = parseErrorBody(400, body);
    expect(err.code).toBe('invalid_argument');
    expect(err.info).toBeUndefined();
    expect(err.reason).toBe('');
    expect(err.details.map((d) => d.type)).toEqual(['google.rpc.BadRequest']);
  });

  it('has no reason on the error shapes that carry no details', () => {
    expect(parseErrorBody(403, JSON.stringify({ error: 'permission_denied', error_description: 'no' })).reason).toBe('');
    expect(new RpcError({ code: 'unknown', message: 'x' }).details).toEqual([]);
  });

  it('errorReason matches on the domain when one is given', () => {
    const value = base64(errorInfoBytes('ETAG_MISMATCH', 'note.v1'));
    const err = parseErrorBody(409, connectBody({ type: 'google.rpc.ErrorInfo', value }));
    expect(errorReason(err)).toBe('ETAG_MISMATCH');
    expect(errorReason(err, 'note.v1')).toBe('ETAG_MISMATCH');
    expect(errorReason(err, 'billing.v1')).toBe('');
    expect(errorReason(new Error('plain'))).toBe('');
    expect(errorReason(undefined, 'note.v1')).toBe('');
  });

  it('describeError carries the reason for display and logging', () => {
    const value = base64(errorInfoBytes('INVALID_PAGE_TOKEN', 'note.v1'));
    const err = parseErrorBody(400, connectBody({ type: 'google.rpc.ErrorInfo', value }, 'invalid_argument'));
    expect(describeError(err)).toEqual({
      error: 'invalid_argument',
      error_description: 'etag does not match',
      error_code: 3,
      reason: 'INVALID_PAGE_TOKEN',
    });
  });

  it('connectError builds the same error from an end-of-stream error object', () => {
    const value = base64(errorInfoBytes('NOTE_NOT_FOUND', 'note.v1'));
    const err = connectError({ code: 'not_found', message: 'gone', details: [{ type: 'google.rpc.ErrorInfo', value }] });
    expect(err).toMatchObject({ code: 'not_found', errorCode: 5, message: 'gone', reason: 'NOTE_NOT_FOUND', status: 0 });
    expect(connectError({ code: 'made_up' })).toMatchObject({ code: 'unknown', error: 'made_up' });
    expect(connectError(null, 'internal')).toMatchObject({ code: 'internal', message: '' });
  });
});

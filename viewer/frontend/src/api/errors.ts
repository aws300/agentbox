/**
 * The error model every backend failure is reduced to, and the parser that gets it there.
 *
 * Three backends (Go, Python, Rust) answer the same RPCs, and they do not fail in one shape:
 *
 *   · Connect handlers (all three) — `{"code":"unauthenticated","message":"…"}`.
 *   · common-go grpcmux's HTTP bridge (Go) answers auth-layer rejections — the 401/403 the
 *     claim rules produce on EVERY request — as `{"error","error_code","error_description"}`,
 *     or the camelCase `{"error","errorCode","errorDescription"}` when configured so. This is
 *     the shape a generated Connect client could not parse, which is why the description used
 *     to vanish and only "HTTP 403" was left.
 *   · A backend that wraps the IdP's answer — `token endpoint: {"error":"invalid_grant",…}` —
 *     inside a Connect `message`.
 *
 * `parseErrorBody` accepts all of them; `describeError` turns anything thrown (an `RpcError`,
 * a network `TypeError`, a plain `Error`) into the `{error, error_description}` pair the UI shows.
 *
 * ── Machine-readable reasons (AIP-193) ───────────────────────────────────────
 *
 * A business service says WHY a call failed in a `google.rpc.ErrorInfo` detail: its domain
 * names the service (`note.v1`) and `reason` is an UPPER_SNAKE constant (`ETAG_MISMATCH`).
 * The Connect code alone cannot carry that — `aborted` is the code for every concurrency
 * failure — and the `message` is English prose for a log. So the UI branches on
 * `errorReason(err, domain)` and looks its own sentence up in the locale dictionary.
 *
 * On the wire a Connect error detail is `{type, value, debug?}`: `value` is the detail
 * message as base64 PROTOBUF, even on a JSON call, and `debug` is an optional JSON rendering
 * that only some servers add. With no protobuf runtime here, `decodeErrorInfo` reads the
 * three fields of `ErrorInfo` straight off the wire format (about forty lines), and falls
 * back to `debug` only when `value` is absent or unreadable.
 */

/** Connect error codes, in their wire spelling. https://connectrpc.com/docs/protocol#error-codes */
export const CONNECT_CODES = {
  canceled: 1,
  unknown: 2,
  invalid_argument: 3,
  deadline_exceeded: 4,
  not_found: 5,
  already_exists: 6,
  permission_denied: 7,
  resource_exhausted: 8,
  failed_precondition: 9,
  aborted: 10,
  out_of_range: 11,
  unimplemented: 12,
  internal: 13,
  unavailable: 14,
  data_loss: 15,
  unauthenticated: 16,
} as const;

export type ConnectCode = keyof typeof CONNECT_CODES;

const isConnectCode = (value: string): value is ConnectCode => Object.hasOwn(CONNECT_CODES, value);

/**
 * The Connect protocol's mapping for an error response whose body says nothing usable.
 * The same mapping connect-web applies, so a bare 403 still reads as `permission_denied`.
 */
export function codeFromHttpStatus(status: number): ConnectCode {
  switch (status) {
    case 400: return 'internal';
    case 401: return 'unauthenticated';
    case 403: return 'permission_denied';
    case 404: return 'unimplemented';
    case 429:
    case 502:
    case 503:
    case 504: return 'unavailable';
    default: return 'unknown';
  }
}

/** `google.rpc.ErrorInfo`: the stable, machine-readable cause of an error. */
export interface ErrorInfo {
  /** UPPER_SNAKE constant, unique within its domain — what the UI branches on. */
  reason: string;
  /** The service that defined the reason, e.g. `note.v1`. */
  domain: string;
  metadata: Record<string, string>;
}

/** One entry of a Connect error's details list, as it arrived. */
export interface ErrorDetail {
  /** Fully-qualified message name without the `type.googleapis.com/` prefix. */
  type: string;
  /** The message as base64 protobuf (padding optional). */
  value: string;
  /** The server's JSON rendering of the message, when it sent one. */
  debug?: unknown;
}

/** Thrown by `rpc()` for every non-2xx answer, and by a stream that ends with an error. */
export class RpcError extends Error {
  /** The Connect code that decides BEHAVIOUR (redirect on unauthenticated, retry on unavailable…). */
  readonly code: ConnectCode;
  /** What the backend called the error — usually `code`, but grpcmux may send a custom string. */
  readonly error: string;
  /** Numeric code when the backend sent one, else the Connect code's number. */
  readonly errorCode: number;
  readonly status: number;
  /** Every detail the backend attached, undecoded. */
  readonly details: readonly ErrorDetail[];
  /** The first `google.rpc.ErrorInfo` among the details, decoded. */
  readonly info: ErrorInfo | undefined;

  constructor(init: {
    code: ConnectCode;
    message: string;
    error?: string;
    errorCode?: number;
    status?: number;
    details?: readonly ErrorDetail[];
  }) {
    super(init.message);
    this.name = 'RpcError';
    this.code = init.code;
    this.error = init.error ?? init.code;
    this.errorCode = init.errorCode ?? CONNECT_CODES[init.code];
    this.status = init.status ?? 0;
    this.details = init.details ?? [];
    this.info = findErrorInfo(this.details);
  }

  /** `ErrorInfo.reason`, or `''` when the backend attached none. */
  get reason(): string {
    return this.info?.reason ?? '';
  }
}

// ── google.rpc.ErrorInfo off the wire ────────────────────────────────────────

const ERROR_INFO_TYPE = 'google.rpc.ErrorInfo';

function base64Bytes(value: string): Uint8Array | null {
  try {
    // Connect sends standard base64 and may drop the padding; URL-safe is tolerated too.
    const binary = atob(value.replace(/-/g, '+').replace(/_/g, '/').replace(/=+$/, ''));
    const bytes = new Uint8Array(binary.length);
    for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
    return bytes;
  } catch {
    return null;
  }
}

/**
 * The length-delimited fields of one protobuf message, in order. Other wire types are
 * skipped, and `null` means the bytes are not a well-formed message.
 */
function lengthDelimitedFields(bytes: Uint8Array): { field: number; data: Uint8Array }[] | null {
  const out: { field: number; data: Uint8Array }[] = [];
  let pos = 0;
  const varint = (): number | null => {
    let result = 0;
    for (let shift = 0; shift < 35; shift += 7) {
      if (pos >= bytes.length) return null;
      const byte = bytes[pos++]!;
      result += (byte & 0x7f) * 2 ** shift;
      if ((byte & 0x80) === 0) return result;
    }
    return null;
  };
  while (pos < bytes.length) {
    const tag = varint();
    if (tag === null) return null;
    const wire = tag & 7;
    if (wire === 0) {
      // A varint this decoder has no use for; may be up to ten bytes long.
      while (pos < bytes.length && (bytes[pos]! & 0x80) !== 0) pos++;
      pos++;
    } else if (wire === 1) pos += 8;
    else if (wire === 5) pos += 4;
    else if (wire === 2) {
      const length = varint();
      if (length === null || pos + length > bytes.length) return null;
      out.push({ field: Math.floor(tag / 8), data: bytes.subarray(pos, pos + length) });
      pos += length;
    } else return null;
    if (pos > bytes.length) return null;
  }
  return out;
}

/** Decodes a serialized `google.rpc.ErrorInfo` (reason = 1, domain = 2, metadata = 3). */
export function decodeErrorInfo(bytes: Uint8Array): ErrorInfo | null {
  const fields = lengthDelimitedFields(bytes);
  if (!fields) return null;
  const utf8 = new TextDecoder();
  const info: ErrorInfo = { reason: '', domain: '', metadata: {} };
  for (const { field: number, data } of fields) {
    if (number === 1) info.reason = utf8.decode(data);
    else if (number === 2) info.domain = utf8.decode(data);
    else if (number === 3) {
      // A map entry is itself a message: key = 1, value = 2.
      const entry = lengthDelimitedFields(data);
      if (!entry) return null;
      let key = '';
      let value = '';
      for (const part of entry) {
        if (part.field === 1) key = utf8.decode(part.data);
        else if (part.field === 2) value = utf8.decode(part.data);
      }
      info.metadata[key] = value;
    }
  }
  return info;
}

function errorInfoFromDebug(debug: unknown): ErrorInfo | null {
  if (typeof debug !== 'object' || debug === null) return null;
  const record = debug as Record<string, unknown>;
  if (typeof record.reason !== 'string') return null;
  const metadata: Record<string, string> = {};
  if (typeof record.metadata === 'object' && record.metadata !== null) {
    for (const [key, value] of Object.entries(record.metadata)) {
      if (typeof value === 'string') metadata[key] = value;
    }
  }
  return { reason: record.reason, domain: typeof record.domain === 'string' ? record.domain : '', metadata };
}

function findErrorInfo(details: readonly ErrorDetail[]): ErrorInfo | undefined {
  for (const detail of details) {
    if (detail.type !== ERROR_INFO_TYPE) continue;
    const bytes = detail.value ? base64Bytes(detail.value) : null;
    const info = (bytes && decodeErrorInfo(bytes)) ?? errorInfoFromDebug(detail.debug);
    if (info) return info;
  }
  return undefined;
}

/** Keeps the well-formed entries of a Connect error's details array. */
function parseDetails(raw: unknown): ErrorDetail[] {
  if (!Array.isArray(raw)) return [];
  const out: ErrorDetail[] = [];
  for (const item of raw) {
    if (typeof item !== 'object' || item === null) continue;
    const record = item as Record<string, unknown>;
    if (typeof record.type !== 'string') continue;
    out.push({
      // Connect omits the prefix; a gateway that re-encoded an `Any` may have kept it.
      type: record.type.replace(/^type\.googleapis\.com\//, ''),
      value: typeof record.value === 'string' ? record.value : '',
      debug: record.debug,
    });
  }
  return out;
}

/**
 * The `RpcError` for a Connect error OBJECT — `{code, message?, details?}` — which is both
 * a failed unary call's body and the `error` member of a stream's end-of-stream envelope.
 * `fallback` is the code to use when `code` is missing or not a Connect code.
 */
export function connectError(value: unknown, fallback: ConnectCode = 'unknown', status = 0): RpcError {
  const record = typeof value === 'object' && value !== null ? (value as Record<string, unknown>) : {};
  const code = field(record, 'code');
  return new RpcError({
    code: code !== undefined && isConnectCode(code) ? code : fallback,
    error: code,
    message: field(record, 'message') ?? '',
    status,
    details: parseDetails(record.details),
  });
}

const field = (body: Record<string, unknown>, ...names: string[]): string | undefined => {
  for (const name of names) {
    const value = body[name];
    if (typeof value === 'string') return value;
  }
  return undefined;
};

/** Builds the `RpcError` for a failed response from its status and raw body text. */
export function parseErrorBody(status: number, text: string): RpcError {
  let body: unknown;
  try {
    body = JSON.parse(text);
  } catch {
    body = undefined;
  }
  const fallback = codeFromHttpStatus(status);
  if (typeof body !== 'object' || body === null || Array.isArray(body)) {
    return new RpcError({ code: fallback, message: text.trim().slice(0, 500) || `HTTP ${status}`, status });
  }
  const record = body as Record<string, unknown>;

  if (field(record, 'code') !== undefined) return connectError(record, fallback, status);

  const error = field(record, 'error');
  if (error !== undefined) {
    const numeric = record.error_code ?? record.errorCode;
    return new RpcError({
      code: isConnectCode(error) ? error : fallback,
      error,
      message: field(record, 'error_description', 'errorDescription') ?? '',
      errorCode: typeof numeric === 'number' ? numeric : undefined,
      status,
    });
  }

  return new RpcError({ code: fallback, message: `HTTP ${status}`, status });
}

/**
 * A backend (or OAuth) error in the shape users see: `error` is the machine code
 * ("permission_denied", "unauthenticated", "invalid_grant", ...), `error_description`
 * the human-readable reason.
 */
export interface ApiError {
  error: string;
  error_description: string;
  /** Numeric gRPC/Connect code when known (16 = unauthenticated, 7 = permission_denied). */
  error_code?: number;
  /** Error reported by the upstream IdP and wrapped by the backend (e.g. "invalid_grant"). */
  cause?: string;
  /** `google.rpc.ErrorInfo.reason`, when the backend attached one (e.g. "ETAG_MISMATCH"). */
  reason?: string;
}

/** Extracts an IdP error the backend wrapped into its message. */
function upstreamError(message: string): { error?: string; description?: string } | null {
  const start = message.indexOf('{');
  const end = message.lastIndexOf('}');
  if (start < 0 || end <= start) return null;
  try {
    const parsed: unknown = JSON.parse(message.slice(start, end + 1));
    if (typeof parsed !== 'object' || parsed === null) return null;
    const record = parsed as Record<string, unknown>;
    const error = field(record, 'error');
    const description = field(record, 'error_description', 'errorDescription', 'message');
    return error || description ? { error, description } : null;
  } catch {
    return null;
  }
}

/** Turns anything thrown by an RPC (or the auth flow) into an {@link ApiError}. */
export function describeError(err: unknown): ApiError {
  if (err instanceof RpcError) {
    const result: ApiError = {
      error: err.error,
      error_description: err.message || err.code.replace(/_/g, ' '),
      error_code: err.errorCode,
    };
    if (err.reason) result.reason = err.reason;
    const upstream = upstreamError(err.message);
    if (upstream) {
      if (upstream.error) result.cause = upstream.error;
      if (upstream.description) result.error_description = upstream.description;
    }
    return result;
  }
  if (err instanceof Error) {
    return { error: err.name === 'Error' ? 'unknown' : err.name, error_description: err.message };
  }
  return { error: 'unknown', error_description: String(err) };
}

export const isRpcError = (err: unknown, code?: ConnectCode): err is RpcError =>
  err instanceof RpcError && (code === undefined || err.code === code);

/**
 * The `ErrorInfo.reason` of anything thrown, or `''`. Pass the service's domain so a reason
 * another layer happened to attach with the same spelling is not mistaken for this service's.
 *
 *     catch (err) {
 *       if (errorReason(err, 'note.v1') === 'ETAG_MISMATCH') reloadAndTellTheUser();
 *     }
 */
export function errorReason(err: unknown, domain?: string): string {
  if (!(err instanceof RpcError) || !err.info) return '';
  return domain === undefined || err.info.domain === domain ? err.info.reason : '';
}

/** The Connect error codes agentbox answers with. */
export type Code =
  | "canceled"
  | "unknown"
  | "invalid_argument"
  | "deadline_exceeded"
  | "not_found"
  | "already_exists"
  | "permission_denied"
  | "resource_exhausted"
  | "failed_precondition"
  | "aborted"
  | "out_of_range"
  | "unimplemented"
  | "internal"
  | "unavailable"
  | "data_loss"
  | "unauthenticated";

/**
 * Any error answered by agentbox. `message` is the server's explanation; agentbox never puts a
 * token, a ticket or an address in it.
 */
export class AgentboxError extends Error {
  readonly code: Code;
  /** The HTTP status, or 200 for an error at the end of a stream. */
  readonly httpStatus: number;
  /** The server's retry hint for resource_exhausted and unavailable, in seconds. */
  readonly retryAfterSeconds: number | undefined;

  constructor(code: Code, message: string, httpStatus = 0, retryAfterSeconds?: number) {
    super(message ? `${code}: ${message}` : code);
    this.name = new.target.name;
    this.code = code;
    this.httpStatus = httpStatus;
    this.retryAfterSeconds = retryAfterSeconds;
  }
}

/** 400: the request is malformed. */
export class InvalidArgumentError extends AgentboxError {}
/** 401: the token is missing, invalid or expired. Obtain a new token. */
export class UnauthenticatedError extends AgentboxError {}
/** 403: the token lacks the scope of the action, or a policy denies it. */
export class PermissionDeniedError extends AgentboxError {}
/** 404: the resource does not exist, or is not yours. The two are never told apart. */
export class NotFoundError extends AgentboxError {}
/** 409: the name is used with other parameters, or still retained after a stop. */
export class AlreadyExistsError extends AgentboxError {}
/** 429: over quota or rate limit. See retryAfterSeconds. */
export class ResourceExhaustedError extends AgentboxError {}
/** The environment of the resource does not support the operation. */
export class FailedPreconditionError extends AgentboxError {}
/**
 * 503: a dependency is unavailable, or the result of a creation is not known yet. A named
 * creation may be retried as is; an execution that got this error must not be replayed blindly.
 */
export class UnavailableError extends AgentboxError {}
/** 501: not implemented by this deployment. */
export class UnimplementedError extends AgentboxError {}
/** A stream ended before the server finished it: the result is unknown and was not retried. */
export class StreamIncompleteError extends AgentboxError {
  constructor(message = "the stream ended before the server finished; the result is unknown and the call was not retried") {
    super("unknown", message, 200);
  }
}

const byCode: Partial<Record<Code, typeof AgentboxError>> = {
  invalid_argument: InvalidArgumentError,
  unauthenticated: UnauthenticatedError,
  permission_denied: PermissionDeniedError,
  not_found: NotFoundError,
  already_exists: AlreadyExistsError,
  resource_exhausted: ResourceExhaustedError,
  failed_precondition: FailedPreconditionError,
  unavailable: UnavailableError,
  unimplemented: UnimplementedError,
};

const grpcCodes: Code[] = [
  "unknown", "canceled", "unknown", "invalid_argument", "deadline_exceeded", "not_found",
  "already_exists", "permission_denied", "resource_exhausted", "failed_precondition", "aborted",
  "out_of_range", "unimplemented", "internal", "unavailable", "data_loss", "unauthenticated",
];

const byStatus: Record<number, Code> = {
  400: "invalid_argument",
  401: "unauthenticated",
  403: "permission_denied",
  404: "not_found",
  409: "already_exists",
  422: "failed_precondition",
  429: "resource_exhausted",
  499: "canceled",
  501: "unimplemented",
  502: "unavailable",
  503: "unavailable",
  504: "deadline_exceeded",
};

export function makeError(code: Code, message: string, httpStatus: number, retryAfterSeconds?: number): AgentboxError {
  const Cls = byCode[code] ?? AgentboxError;
  return new Cls(code, message, httpStatus, retryAfterSeconds);
}

/** Reads delay-seconds or an HTTP date. */
export function parseRetryAfter(value: string | null | undefined): number | undefined {
  if (!value) return undefined;
  const v = value.trim();
  if (/^\d+$/.test(v)) return Number(v);
  const when = Date.parse(v);
  return Number.isNaN(when) ? undefined : Math.max((when - Date.now()) / 1000, 0);
}

function codeOf(raw: unknown): Code | undefined {
  if (typeof raw === "string" && raw) return raw as Code;
  if (typeof raw === "number" && raw > 0 && raw < grpcCodes.length) return grpcCodes[raw];
  return undefined;
}

/** The error of a non-200 response: a Connect error JSON, or anything else (a proxy's page). */
export function errorFromResponse(status: number, headers: Headers, body: string): AgentboxError {
  let code: Code = byStatus[status] ?? "unknown";
  let message = "";
  try {
    const data: unknown = JSON.parse(body);
    if (data && typeof data === "object") {
      const d = data as { code?: unknown; message?: unknown };
      code = codeOf(d.code) ?? code;
      if (typeof d.message === "string") message = d.message;
    }
  } catch {
    // Not JSON: keep the status.
  }
  return makeError(code, message || `HTTP ${status}`, status, parseRetryAfter(headers.get("retry-after")));
}

/** The error carried by a Connect end-of-stream message. */
export function errorFromEndStream(err: { code?: unknown; message?: unknown }, metadata: unknown): AgentboxError {
  let retryAfter: number | undefined;
  if (metadata && typeof metadata === "object") {
    for (const [k, v] of Object.entries(metadata as Record<string, unknown>)) {
      if (k.toLowerCase() === "retry-after") {
        retryAfter = parseRetryAfter(Array.isArray(v) ? String(v[0]) : String(v));
      }
    }
  }
  const message = typeof err.message === "string" ? err.message : "";
  return makeError(codeOf(err.code) ?? "unknown", message, 200, retryAfter);
}

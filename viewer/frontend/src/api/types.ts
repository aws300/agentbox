/**
 * Message types for `protos/auth/v1/auth.proto` and `protos/viewer/v1/viewer.proto`, in their
 * proto3 JSON form (lowerCamelCase field names).
 *
 * Hand-written rather than generated: the frontend speaks Connect's JSON unary protocol over
 * `fetch` (see `rpc.ts`), so a generated client and its protobuf runtime would be two
 * dependencies for a dozen small messages. The price is that a proto change must be mirrored
 * here by hand: the field numbers are irrelevant to JSON, the NAMES are what must match.
 *
 * proto3 JSON OMITS fields that hold their default value (`""`, `0`, `[]`, unset message),
 * so a response can arrive with any field missing. Every response therefore passes through
 * its `decode*` function, which restores the defaults a generated client would supply, and
 * callers can keep reading `info.groups.length` without guarding for `undefined`.
 */

// ── auth.v1.AuthService ──────────────────────────────────────────────────────

export type GetUserInfoRequest = Record<string, never>;

export interface UserInfo {
  sub: string;
  name: string;
  email: string;
  picture: string;
  projectId: string;
  groups: string[];
}

export interface AuthorizeRequest {
  redirectUri: string;
  codeChallenge: string;
  state: string;
}

export interface AuthorizeResponse {
  authorizeUrl: string;
}

export interface TokenRequest {
  /** `authorization_code` or `refresh_token`. */
  grantType: 'authorization_code' | 'refresh_token';
  code?: string;
  redirectUri?: string;
  codeVerifier?: string;
  refreshToken?: string;
}

export interface TokenResponse {
  tokenType: string;
  accessToken: string;
  refreshToken: string;
  expiresIn: number;
  idToken: string;
  sub: string;
}

export interface LogoutRequest {
  redirectUri: string;
  idTokenHint?: string;
}

export interface LogoutResponse {
  logoutUrl: string;
}

// ── viewer.v1.ViewerService ──────────────────────────────────────────────────

export interface GetViewRequest {
  /** The random reference of a view link (`/view/{ref}`). Not a capability. */
  ref: string;
}

export interface GetViewResponse {
  browserName: string;
  environment: string;
  /** RFC 3339, or `''` when the server sent none: when the link stops being redeemable. */
  expireTime: string;
}

export interface ConfirmViewRequest {
  ref: string;
}

export interface ConfirmViewResponse {
  /**
   * The presigned Live View address: a bearer capability. It goes to the DCV client
   * (`view/liveView.ts`) and nowhere else: never into the page, a store, a log or an error.
   */
  liveViewUrl: string;
  expireTime: string;
  viewportWidth: number;
  viewportHeight: number;
  /** Opaque handle for `SetControl` and `Heartbeat`. Never drawn, logged or stored. */
  controlHandle: string;
}

/** Who drives the browser: the enum's value names, as proto3 JSON writes them. */
export type Control = 'CONTROL_UNSPECIFIED' | 'CONTROL_AGENT' | 'CONTROL_HUMAN';

export interface SetControlRequest {
  controlHandle: string;
  control: Exclude<Control, 'CONTROL_UNSPECIFIED'>;
}

export interface SetControlResponse {
  /** The control agentbox confirmed, which is what the page shows. */
  control: Control;
}

export interface HeartbeatRequest {
  controlHandle: string;
}

export interface HeartbeatResponse {
  /** Who drives the browser now. `CONTROL_UNSPECIFIED` when the browser has ended. */
  control: Control;
  /** The browser no longer runs. */
  ended: boolean;
  /** RFC 3339, or `''`: the latest moment the browser ends. */
  expireTime: string;
}

// ── decoders ─────────────────────────────────────────────────────────────────

type Json = Record<string, unknown>;

const obj = (v: unknown): Json => (typeof v === 'object' && v !== null && !Array.isArray(v) ? (v as Json) : {});
const str = (v: unknown): string => (typeof v === 'string' ? v : '');
const num = (v: unknown): number => (typeof v === 'number' ? v : typeof v === 'string' && v !== '' ? Number(v) : 0);
const strs = (v: unknown): string[] => (Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : []);

export const decodeUserInfo = (v: unknown): UserInfo => {
  const o = obj(v);
  return {
    sub: str(o.sub),
    name: str(o.name),
    email: str(o.email),
    picture: str(o.picture),
    projectId: str(o.projectId),
    groups: strs(o.groups),
  };
};

export const decodeAuthorizeResponse = (v: unknown): AuthorizeResponse => ({
  authorizeUrl: str(obj(v).authorizeUrl),
});

export const decodeTokenResponse = (v: unknown): TokenResponse => {
  const o = obj(v);
  return {
    tokenType: str(o.tokenType),
    accessToken: str(o.accessToken),
    refreshToken: str(o.refreshToken),
    expiresIn: num(o.expiresIn),
    idToken: str(o.idToken),
    sub: str(o.sub),
  };
};

export const decodeLogoutResponse = (v: unknown): LogoutResponse => ({
  logoutUrl: str(obj(v).logoutUrl),
});

export const decodeGetViewResponse = (v: unknown): GetViewResponse => {
  const o = obj(v);
  return { browserName: str(o.browserName), environment: str(o.environment), expireTime: str(o.expireTime) };
};

export const decodeConfirmViewResponse = (v: unknown): ConfirmViewResponse => {
  const o = obj(v);
  return {
    liveViewUrl: str(o.liveViewUrl),
    expireTime: str(o.expireTime),
    viewportWidth: num(o.viewportWidth),
    viewportHeight: num(o.viewportHeight),
    controlHandle: str(o.controlHandle),
  };
};

const CONTROLS: readonly Control[] = ['CONTROL_UNSPECIFIED', 'CONTROL_AGENT', 'CONTROL_HUMAN'];

/* An enum's default is omitted, and a value this build does not know is not a control. */
const control = (v: unknown): Control => {
  const name = str(v);
  return (CONTROLS as readonly string[]).includes(name) ? (name as Control) : 'CONTROL_UNSPECIFIED';
};

export const decodeSetControlResponse = (v: unknown): SetControlResponse => ({ control: control(obj(v).control) });

export const decodeHeartbeatResponse = (v: unknown): HeartbeatResponse => {
  const o = obj(v);
  return { control: control(o.control), ended: o.ended === true, expireTime: str(o.expireTime) };
};

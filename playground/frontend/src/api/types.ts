/**
 * Message types for `protos/auth/v1/auth.proto` and `protos/playground/v1/playground.proto`, in their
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

// ── playground.v1.PlaygroundService ──────────────────────────────────────────

/** One kind of work the agent can be asked to do: a "Box", named after what it shows. */
export interface Scenario {
  scenarioId: string;
  title: string;
  description: string;
  starterPrompts: string[];
  /** What does the work behind it, for example "AgentCore Code Interpreter". */
  component: string;
}

export type ListScenariosRequest = Record<string, never>;

export interface ListScenariosResponse {
  scenarios: Scenario[];
}

export interface ChatRequest {
  /** Needed for the first turn only: a conversation keeps its scenario. */
  scenarioId: string;
  /** Empty for the first turn; afterwards the id the `started` event named. */
  conversationId: string;
  message: string;
}

/** A file the agent showed. `sizeBytes` is an int64, which proto3 JSON writes as a string. */
export interface Artifact {
  artifactId: string;
  name: string;
  mediaType: string;
  sizeBytes: number;
}

/** Which capability of agentbox an open box is; `unknown` for a kind a newer backend added. */
export type BoxKind = 'codeInterpreter' | 'browser' | 'customImage' | 'subAgent' | 'unknown';

/** Where an open box is in its life. A box that has ended is not listed at all. */
export type BoxState = 'starting' | 'open' | 'closing';

/** Something the conversation opened in agentbox and has not closed: a box, a browser, a sub-agent. */
export interface OpenBox {
  /** The id in agentbox (for a sub-agent, the handle of the conversation with it). */
  boxId: string;
  kind: BoxKind;
  /** The environment of a box or a browser, or the managed agent's name. */
  name: string;
  state: BoxState;
  /** When it was opened, in ms since the epoch; 0 when the backend did not say. */
  openTime: number;
}

export interface ListOpenBoxesRequest {
  conversationId: string;
}

export interface ListOpenBoxesResponse {
  boxes: OpenBox[];
}

export interface CloseBoxesRequest {
  conversationId: string;
  /** Empty: everything the conversation opened. */
  boxIds: string[];
}

export interface OpenDesktopRequest {
  conversationId: string;
}

export interface OpenDesktopResponse {
  /** The page of the desktop's stream, with a one-time ticket: opened at once, never kept. */
  url: string;
}

/** Also the answer of `CloseAllBoxes`. */
export interface CloseBoxesResponse {
  /** Closed by the call, or already gone. */
  closedBoxIds: string[];
  /** Could not be closed now: still open, until agentbox's idle timeout ends them. */
  failedBoxIds: string[];
}

/**
 * One event of a running turn: the proto's `oneof event`, as a union on `type`. An event this
 * client does not know (a newer backend) decodes to `unknown` and is ignored by the page.
 */
export type ChatEvent =
  | { type: 'started'; conversationId: string; scenarioId: string }
  | { type: 'textDelta'; text: string }
  | { type: 'toolStarted'; callId: string; tool: string; summary: string }
  | { type: 'toolFinished'; callId: string; tool: string; summary: string; failed: boolean }
  | { type: 'artifactAdded'; artifact: Artifact }
  | { type: 'watchLink'; url: string }
  | { type: 'boxOpened'; box: OpenBox }
  | { type: 'boxClosed'; boxId: string }
  | { type: 'error'; reason: string; message: string }
  | { type: 'done' }
  | { type: 'unknown' };

export interface GetArtifactRequest {
  artifactId: string;
}

export interface GetArtifactResponse {
  artifact: Artifact;
  /** The file's bytes (`bytes` is base64 in proto3 JSON; decoded here). */
  data: Uint8Array<ArrayBuffer>;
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

const bool = (v: unknown): boolean => v === true;

/** `bytes`: standard or URL-safe base64, with or without padding. Anything else is no bytes. */
export function decodeBase64(v: unknown): Uint8Array<ArrayBuffer> {
  if (typeof v !== 'string' || v === '') return new Uint8Array(0);
  try {
    const binary = atob(v.replace(/-/g, '+').replace(/_/g, '/'));
    const out = new Uint8Array(binary.length);
    for (let i = 0; i < binary.length; i++) out[i] = binary.charCodeAt(i);
    return out;
  } catch {
    return new Uint8Array(0);
  }
}

export const decodeArtifact = (v: unknown): Artifact => {
  const o = obj(v);
  return { artifactId: str(o.artifactId), name: str(o.name), mediaType: str(o.mediaType), sizeBytes: num(o.sizeBytes) };
};

const BOX_KINDS: Record<string, BoxKind> = {
  BOX_KIND_CODE_INTERPRETER: 'codeInterpreter',
  BOX_KIND_BROWSER: 'browser',
  BOX_KIND_CUSTOM_IMAGE: 'customImage',
  BOX_KIND_SUB_AGENT: 'subAgent',
};
const BOX_STATES: Record<string, BoxState> = {
  BOX_STATE_STARTING: 'starting',
  BOX_STATE_OPEN: 'open',
  BOX_STATE_CLOSING: 'closing',
};

/** An enum is its name in proto3 JSON; a `Timestamp` is an RFC 3339 string. */
export const decodeOpenBox = (v: unknown): OpenBox => {
  const o = obj(v);
  const opened = Date.parse(str(o.openTime));
  return {
    boxId: str(o.boxId),
    kind: BOX_KINDS[str(o.kind)] ?? 'unknown',
    name: str(o.name),
    state: BOX_STATES[str(o.state)] ?? 'open',
    openTime: Number.isFinite(opened) ? opened : 0,
  };
};

export const decodeListOpenBoxesResponse = (v: unknown): ListOpenBoxesResponse => ({
  boxes: (Array.isArray(obj(v).boxes) ? (obj(v).boxes as unknown[]) : []).map(decodeOpenBox).filter((box) => box.boxId !== ''),
});

export const decodeOpenDesktopResponse = (v: unknown): OpenDesktopResponse => ({ url: str(obj(v).url) });

export const decodeCloseBoxesResponse = (v: unknown): CloseBoxesResponse => ({
  closedBoxIds: strs(obj(v).closedBoxIds),
  failedBoxIds: strs(obj(v).failedBoxIds),
});

export const decodeListScenariosResponse = (v: unknown): ListScenariosResponse => ({
  scenarios: (Array.isArray(obj(v).scenarios) ? (obj(v).scenarios as unknown[]) : []).map((s) => {
    const o = obj(s);
    return {
      scenarioId: str(o.scenarioId),
      title: str(o.title),
      description: str(o.description),
      starterPrompts: strs(o.starterPrompts),
      component: str(o.component),
    };
  }),
});

/** A `ChatResponse`: whichever member of the oneof is set. An empty message is set, and `{}`. */
export const decodeChatEvent = (v: unknown): ChatEvent => {
  const o = obj(v);
  if (o.started !== undefined) {
    const e = obj(o.started);
    return { type: 'started', conversationId: str(e.conversationId), scenarioId: str(e.scenarioId) };
  }
  if (o.textDelta !== undefined) return { type: 'textDelta', text: str(obj(o.textDelta).text) };
  if (o.toolStarted !== undefined) {
    const e = obj(o.toolStarted);
    return { type: 'toolStarted', callId: str(e.callId), tool: str(e.tool), summary: str(e.summary) };
  }
  if (o.toolFinished !== undefined) {
    const e = obj(o.toolFinished);
    return { type: 'toolFinished', callId: str(e.callId), tool: str(e.tool), summary: str(e.summary), failed: bool(e.failed) };
  }
  if (o.artifactAdded !== undefined) return { type: 'artifactAdded', artifact: decodeArtifact(o.artifactAdded) };
  if (o.watchLink !== undefined) return { type: 'watchLink', url: str(obj(o.watchLink).url) };
  if (o.boxOpened !== undefined) return { type: 'boxOpened', box: decodeOpenBox(o.boxOpened) };
  if (o.boxClosed !== undefined) return { type: 'boxClosed', boxId: str(obj(o.boxClosed).boxId) };
  if (o.error !== undefined) {
    const e = obj(o.error);
    return { type: 'error', reason: str(e.reason), message: str(e.message) };
  }
  if (o.done !== undefined) return { type: 'done' };
  return { type: 'unknown' };
};

export const decodeGetArtifactResponse = (v: unknown): GetArtifactResponse => {
  const o = obj(v);
  return { artifact: decodeArtifact(o.artifact), data: decodeBase64(o.data) };
};

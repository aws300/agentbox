import { rpc, type RpcOptions } from './rpc';
import { serverStream, type StreamOptions } from './stream';
import {
  decodeAuthorizeResponse,
  decodeChatEvent,
  decodeCloseBoxesResponse,
  decodeGetArtifactResponse,
  decodeListOpenBoxesResponse,
  decodeListScenariosResponse,
  decodeLogoutResponse,
  decodeOpenDesktopResponse,
  decodeTokenResponse,
  decodeUserInfo,
  type AuthorizeRequest,
  type AuthorizeResponse,
  type ChatEvent,
  type ChatRequest,
  type CloseBoxesRequest,
  type CloseBoxesResponse,
  type GetArtifactRequest,
  type GetArtifactResponse,
  type ListOpenBoxesRequest,
  type ListOpenBoxesResponse,
  type ListScenariosResponse,
  type LogoutRequest,
  type LogoutResponse,
  type OpenDesktopRequest,
  type OpenDesktopResponse,
  type TokenRequest,
  type TokenResponse,
  type UserInfo,
} from './types';

/**
 * The two services this app calls. One object per service, one line per RPC, mirrored by hand
 * from the protos (`README.md`, "Backend calls and errors").
 */

/** `auth.v1.AuthService`: the OIDC sign-in proxy of the backend. */
export const authClient = {
  /** "Who is this?" A 401 is the answer "nobody", so it never starts the sign-in (`RpcOptions.probe`). */
  getUserInfo: (): Promise<UserInfo> => rpc('auth.v1.AuthService/GetUserInfo', {}, decodeUserInfo, { probe: true }),
  authorize: (req: AuthorizeRequest): Promise<AuthorizeResponse> =>
    rpc('auth.v1.AuthService/Authorize', req, decodeAuthorizeResponse),
  token: (req: TokenRequest): Promise<TokenResponse> => rpc('auth.v1.AuthService/Token', req, decodeTokenResponse),
  logout: (req: LogoutRequest): Promise<LogoutResponse> => rpc('auth.v1.AuthService/Logout', req, decodeLogoutResponse),
};

/**
 * A turn's deadline, sent as `Connect-Timeout-Ms`. A turn browses, computes and works on a desktop for
 * minutes, so it is far above the stream client's default; the backend ends a turn sooner
 * with its own `TIMEOUT` error event.
 */
export const CHAT_TIMEOUT_MS = 30 * 60 * 1000;

/**
 * `playground.v1.PlaygroundService`: the scenarios, a turn of a conversation, a shown file, and
 * what a conversation has open in agentbox (its boxes), listed and closed.
 */
export const playgroundClient = {
  listScenarios: (options?: RpcOptions): Promise<ListScenariosResponse> =>
    rpc('playground.v1.PlaygroundService/ListScenarios', {}, decodeListScenariosResponse, options),
  /** One turn, as its events arrive. Aborting `options.signal` cancels the turn on the server. */
  chat: (req: ChatRequest, options?: StreamOptions): AsyncGenerator<ChatEvent, void, void> =>
    serverStream('playground.v1.PlaygroundService/Chat', req, decodeChatEvent, { timeoutMs: CHAT_TIMEOUT_MS, ...options }),
  getArtifact: (req: GetArtifactRequest, options?: RpcOptions): Promise<GetArtifactResponse> =>
    rpc('playground.v1.PlaygroundService/GetArtifact', req, decodeGetArtifactResponse, options),
  /** What the conversation opened and agentbox still has: a box that ended there is not in it. */
  listOpenBoxes: (req: ListOpenBoxesRequest, options?: RpcOptions): Promise<ListOpenBoxesResponse> =>
    rpc('playground.v1.PlaygroundService/ListOpenBoxes', req, decodeListOpenBoxesResponse, options),
  /** Close the named boxes of the conversation, or all of them. The conversation itself stays. */
  closeBoxes: (req: CloseBoxesRequest, options?: RpcOptions): Promise<CloseBoxesResponse> =>
    rpc('playground.v1.PlaygroundService/CloseBoxes', req, decodeCloseBoxesResponse, options),
  /** The address at which the reader watches the desktop of the conversation's box. Used once. */
  openDesktop: (req: OpenDesktopRequest, options?: RpcOptions): Promise<OpenDesktopResponse> =>
    rpc('playground.v1.PlaygroundService/OpenDesktop', req, decodeOpenDesktopResponse, options),
  /** Close what every conversation of the caller opened: sent before the sign-out. */
  closeAllBoxes: (options?: RpcOptions): Promise<CloseBoxesResponse> =>
    rpc('playground.v1.PlaygroundService/CloseAllBoxes', {}, decodeCloseBoxesResponse, options),
};

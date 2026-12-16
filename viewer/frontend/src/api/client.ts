import { rpc, type RpcOptions } from './rpc';
import {
  decodeAuthorizeResponse,
  decodeConfirmViewResponse,
  decodeGetViewResponse,
  decodeHeartbeatResponse,
  decodeLogoutResponse,
  decodeSetControlResponse,
  decodeTokenResponse,
  decodeUserInfo,
  type AuthorizeRequest,
  type AuthorizeResponse,
  type ConfirmViewRequest,
  type ConfirmViewResponse,
  type GetViewRequest,
  type GetViewResponse,
  type HeartbeatRequest,
  type HeartbeatResponse,
  type LogoutRequest,
  type LogoutResponse,
  type SetControlRequest,
  type SetControlResponse,
  type TokenRequest,
  type TokenResponse,
  type UserInfo,
} from './types';

/**
 * The two services this app calls. One object per service, one line per RPC; a product's own
 * service is added the same way (`README.md`, "Calling a service of your own").
 */

/** `auth.v1.AuthService`: the OIDC proxy every backend implements. */
export const authClient = {
  /** "Who is this?" A 401 is the answer "nobody", so it never starts the sign-in (`RpcOptions.probe`). */
  getUserInfo: (): Promise<UserInfo> => rpc('auth.v1.AuthService/GetUserInfo', {}, decodeUserInfo, { probe: true }),
  authorize: (req: AuthorizeRequest): Promise<AuthorizeResponse> =>
    rpc('auth.v1.AuthService/Authorize', req, decodeAuthorizeResponse),
  token: (req: TokenRequest): Promise<TokenResponse> => rpc('auth.v1.AuthService/Token', req, decodeTokenResponse),
  logout: (req: LogoutRequest): Promise<LogoutResponse> => rpc('auth.v1.AuthService/Logout', req, decodeLogoutResponse),
};

/**
 * `viewer.v1.ViewerService`: the view page's API. Each call is forwarded by the backend to
 * agentbox with the signed-in reader's own access token, which the browser never holds: the
 * session is an HttpOnly cookie.
 */
export const viewerClient = {
  /** What a view link is for. Consumes nothing, so the page may ask as often as it is opened. */
  getView: (req: GetViewRequest, options?: RpcOptions): Promise<GetViewResponse> =>
    rpc('viewer.v1.ViewerService/GetView', req, decodeGetViewResponse, options),
  /** Redeems the link, ONCE. Called by the confirmation button and by nothing else. */
  confirmView: (req: ConfirmViewRequest, options?: RpcOptions): Promise<ConfirmViewResponse> =>
    rpc('viewer.v1.ViewerService/ConfirmView', req, decodeConfirmViewResponse, options),
  setControl: (req: SetControlRequest, options?: RpcOptions): Promise<SetControlResponse> =>
    rpc('viewer.v1.ViewerService/SetControl', req, decodeSetControlResponse, options),
  /** "This page is still open." Sent by the page's timer (`view/heartbeat.ts`), never by a press. */
  heartbeat: (req: HeartbeatRequest, options?: RpcOptions): Promise<HeartbeatResponse> =>
    rpc('viewer.v1.ViewerService/Heartbeat', req, decodeHeartbeatResponse, options),
};

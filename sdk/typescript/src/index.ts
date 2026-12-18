/**
 * Thin client for agentbox: get a token, call the API.
 *
 * The client never obtains, stores or logs tokens, and no method takes a user, organisation or
 * tenant: the caller is whoever the access token names.
 */
export { AgentboxClient, AgentStream, ExecStream, VERSION } from "./client.ts";
export type { CallOptions, ClientOptions } from "./client.ts";
export {
  AgentboxError,
  AlreadyExistsError,
  FailedPreconditionError,
  InvalidArgumentError,
  NotFoundError,
  PermissionDeniedError,
  ResourceExhaustedError,
  StreamIncompleteError,
  UnauthenticatedError,
  UnavailableError,
  UnimplementedError,
} from "./errors.ts";
export type { Code } from "./errors.ts";
export { CommandStream, Shell, isStdinNotSupported } from "./streams.ts";
export type { WebSocketConstructor } from "./streams.ts";
export { cachedToken, staticToken } from "./tokens.ts";
export type { FetchedToken, TokenProvider } from "./tokens.ts";
export { CDPConnection, Ticket } from "./types.ts";
export type {
  Agent,
  AgentEvent,
  AgentReply,
  Box,
  BoxCapabilities,
  BoxFile,
  Browser,
  Control,
  ExecEvent,
  ExecResult,
  FileInfo,
  Language,
  LiveViewLink,
  SearchRequest,
  SearchResult,
  State,
  Toolset,
} from "./types.ts";

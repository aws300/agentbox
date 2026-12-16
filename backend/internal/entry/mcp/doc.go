// Package mcp is the MCP entrance of agentbox: a stateless MCP server over
// streamable HTTP that exposes the tools of every capability
// (docs/architecture.zh.md §7.1, §7.2).
//
// # Shape
//
// One endpoint, POST only, one JSON-RPC request per POST, one JSON object in
// reply. There is no MCP session, no server-initiated request, no SSE stream
// and no state between two requests: GET and DELETE are answered 405, an
// Mcp-Session-Id is neither issued nor read. Any replica can serve any request.
//
// The handler is hand-written rather than built on the server of
// github.com/modelcontextprotocol/go-sdk. The SDK's server (v1.9.0) does have a
// stateless streamable-HTTP mode and does know protocol version 2026-07-28, but
// it holds one tool set per server, decides the HTTP status itself and serves
// methods agentbox does not want (subscriptions, logging, completion). Here the
// tool list is computed for every request from the verified principal and the
// binding of the endpoint, a denial must be an HTTP 403, and the set of
// accepted protocol versions is the operator's. The JSON-RPC surface needed for
// that is four methods. The SDK's client is used in the tests to prove the two
// agree on the wire.
//
// # Protocol versions
//
// The accepted versions are server.mcp.protocol_versions, by default only
// 2026-07-28. Two dialects exist, chosen per request and never remembered:
//
//   - 2026-07-28 and later: no handshake. Every request carries its version in
//     _meta."io.modelcontextprotocol/protocolVersion", mirrored by the
//     MCP-Protocol-Version header, with Mcp-Method (and Mcp-Name on tools/call)
//     repeating the body. Methods: server/discover, tools/list, tools/call.
//   - before 2026-07-28, only when the operator lists such a version:
//     initialize, notifications/initialized, ping, tools/list, tools/call. The
//     version of a request is its MCP-Protocol-Version header (2025-03-26 when
//     absent, as those revisions define). initialize answers with the requested
//     version when it is listed and with the newest listed older version
//     otherwise.
//
// A version that is not accepted gets HTTP 400 with JSON-RPC error -32022 whose
// data names the accepted versions, which is what lets a client retry with one
// of them. JSON-RPC batches were removed from MCP in 2025-06-18 and are refused
// for every version. A notification is acknowledged with 202 and ignored.
//
// # No Origin check
//
// The handler does not look at the Origin header, on purpose. An Origin
// allow-list protects a server that a browser can reach with credentials the
// page did not supply itself (a cookie, HTTP authentication, a client
// certificate, or the mere fact of being on localhost or a private network,
// which is what DNS rebinding abuses); here there is none: the only identity
// is the Authorization: Bearer header (identity.Verifier.Middleware), which a
// page must hold and attach itself, no cookie is set or read on the main
// domain (the port cookie is __Host- and lives on the sandbox hosts), a token
// in the query string is refused, and a request without a token is a 401
// whatever network or name it arrives by. A page that holds a token can use
// it from anywhere without a browser, so refusing its Origin would stop no
// attack and would only break browser-based MCP clients.
//
// The MCP SDK this package is tested against takes the same line: its
// DNS-rebinding protection applies only to requests that arrive on a loopback
// address and its cross-origin protection is off unless configured (go-sdk v1.9.0,
// mcp/streamable.go, StreamableHTTPOptions). UNVERIFIED: the wording of the
// transport security note of the MCP specification itself; no copy of it is
// saved under reference/. Revisit this if a cookie or any other credential a
// browser attaches by itself is ever accepted on the main domain.
//
// # Tools
//
// tools/list is the union of every provider's tools for this principal and
// this binding, sorted by name. tools/call looks the name up in that same,
// freshly computed list: a tool the principal may not see is an unknown tool,
// exactly like one that does not exist. Being listed is not being allowed; the
// tool authorizes the call again (§5.6). Tool names, descriptions and schemas
// come from the providers and are static (§8.2).
//
// # Errors: what is an HTTP status and what is a tool result
//
// §7.4 gives one status per failure for the HTTP entrances. On MCP the reader
// of a failure is either the client's transport and authorization code or the
// model, and the two read different things:
//
//   - 401 (no or expired token) and 403 (missing scope, policy denial) are
//     about the token. Only the client can act on them, by getting another
//     token, and MCP authorization is defined on these statuses. They are HTTP
//     statuses with a JSON-RPC error in the body. The 403 body carries the
//     request id for the audit log and nothing about the policy.
//   - not found, conflict, quota, unavailable, unsupported, not implemented and
//     invalid arguments are about what the model asked for. They are returned
//     as a tool result with isError, a stable code, the safe message of the
//     error and retry_after_seconds where there is one. As HTTP 404, 409, 429
//     or 503 they would never reach the model, and a transport that retries
//     429 or 503 by itself would replay a command execution, which §7.4
//     forbids.
//   - an unexpected failure, a panic or a tool result that fails the output
//     filter is JSON-RPC error -32603 with a fixed message and the request id.
//     The detail is logged, never returned.
//
// Protocol errors follow the revision in use: 2026-07-28 maps method not found
// to 404 and malformed requests to 400; the older revisions use 404 for an
// ended session, so there the same errors travel in a 200.
//
// # What leaves in a tool result
//
// Content marked untrusted by a tool (a web page, a search result, command
// output) is wrapped in a fixed notice and a pair of boundary lines carrying a
// random value generated for that response, so the content cannot close the
// wrapper itself. Before any result leaves, its text and every string of its
// structured content are checked for a presigned AWS address, a ticket and
// anything shaped like a JWT. Tools must never return those; this is the
// backstop, and a hit replaces the whole result with the internal error.
package mcp

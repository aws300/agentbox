# agentbox over MCP with curl

agentbox's MCP entrance is stateless streamable HTTP at `https://agentbox.example.com/mcp`. Every
request is an independent `POST` with the access token as `Authorization: Bearer`. There is no
session.

## Protocol version

The versions the server accepts are set by the operator in `agentbox.yaml`
(`server.mcp.protocol_versions`); the default is only `2026-07-28`. In that version there is **no
`initialize` handshake**: a client may call `server/discover`, and every request carries the
protocol version and the client capabilities in `params._meta`, mirrored in the
`MCP-Protocol-Version` and `Mcp-Method` headers (and `Mcp-Name` for `tools/call`). An
`initialize` request is answered with error `-32022` unless the operator also enabled an older
version such as `2025-11-25`, in which case the classic `initialize` -> `tools/list` ->
`tools/call` sequence applies.

Which third-party MCP clients support `2026-07-28` is not settled (architecture §12 item 12).
Check your client before relying on it.

## Requests

```sh
export AGENTBOX_TOKEN=...          # a JWT access token issued for agentbox; never commit it
MCP=https://agentbox.example.com/mcp
META='"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"curl","version":"1"}}'

mcp() {  # mcp <method> <params-json-without-braces> [tool-name]
  local name=()
  if [ -n "${3:-}" ]; then name=(-H "Mcp-Name: $3"); fi
  curl -sS "$MCP" \
    -H "Authorization: Bearer $AGENTBOX_TOKEN" \
    -H 'Content-Type: application/json' \
    -H 'Accept: application/json, text/event-stream' \
    -H 'MCP-Protocol-Version: 2026-07-28' \
    -H "Mcp-Method: $1" \
    "${name[@]}" \
    -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"$1\",\"params\":{$2}}"
  echo
}

# 1. What the server supports.
mcp server/discover "$META"

# 2. The tools this token may use (filtered by scope and policy).
mcp tools/list "$META"

# 3. Run Python in a box. Take the box id from box_create, and the argument names from the
#    inputSchema that tools/list returned: the names below are illustrative.
mcp tools/call "\"name\":\"box_execute_code\",\"arguments\":{\"box_id\":\"BOX_ID\",\"language\":\"python\",\"code\":\"print(6*7)\"},$META" box_execute_code
```

The answer is either a JSON-RPC object or a short `text/event-stream` with the same object on a
`data:` line. A missing or expired token is HTTP 401 with a `WWW-Authenticate` header that names
the protected resource metadata (`/.well-known/oauth-protected-resource`), which tells a client
which authorization server issues tokens for agentbox.

Tool results that carry output from a box, a web page or a search are untrusted content. A tool
result never contains a Live View address or a ticket; `browser_connect` returns the CDP proxy
address without a credential, and `browser_live_view` returns a view page link that asks the
person to sign in.

## What was tested

On 2026-12-16 the script above (pointed at `http://127.0.0.1` with a dummy token) was run against a
stub server built on the same MCP Go SDK as agentbox (v1.9.0, stateless, only `2026-07-28`); all three
succeeded, and `initialize` got `-32022`. They have not been sent to a real agentbox deployment,
and the `box_execute_code` argument names were not checked against agentbox's tool schema.

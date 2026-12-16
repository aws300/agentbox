# agentbox in Claude Code

`.mcp.json` registers agentbox as a remote (streamable HTTP) MCP server for one project. Copy it to
the project root, or let the CLI write the same file:

```sh
claude mcp add --transport http --scope project agentbox https://agentbox.example.com/mcp \
  --header 'Authorization: Bearer ${AGENTBOX_TOKEN}'
```

Claude Code replaces `${AGENTBOX_TOKEN}` from its environment when it connects, so the token is
never written to the file. Export a fresh access token before you start `claude` (see "Getting a
token" in `sdk/python/README.md`); access tokens are short-lived, so restart or re-export when it
expires. Use `/mcp/boxes/{box_id}` instead of `/mcp` to bind the session to one box.

What was checked (2026-12-16): the snippet above is what `claude mcp add` 2.1.348 wrote, and that
version connected to a stub server built on the same MCP Go SDK as agentbox (v1.9.0, stateless,
only protocol `2026-07-28`): it sent `server/discover` and `tools/list` with the expanded bearer
header. It has **not** been run against a real agentbox deployment, and the token flow in which
Claude Code obtains a token itself through the protected resource metadata (RFC 9728) has not been
tested (architecture §12 item 12).

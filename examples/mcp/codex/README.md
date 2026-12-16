# agentbox in Codex

`config.toml` registers agentbox as a streamable HTTP MCP server. Append it to
`~/.codex/config.toml`, or let the CLI write it:

```sh
codex mcp add agentbox --url https://agentbox.example.com/mcp --bearer-token-env-var AGENTBOX_TOKEN
```

Export a fresh access token as `AGENTBOX_TOKEN` before starting Codex (see "Getting a token" in
`sdk/python/README.md`).

What was checked (2026-12-16): the snippet is what `codex mcp add` 0.177.4 wrote. Whether Codex
supports the MCP protocol version agentbox accepts (`2026-07-28` by default, see `../generic.md`)
was **not** tested: neither against agentbox nor against a stub (architecture §12 item 12). If it
does not, the operator can add an older version to `server.mcp.protocol_versions` in
`agentbox.yaml`, which is a decision for the deployment, not a client setting.

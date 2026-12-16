# Examples

Runnable examples for agentbox. Every one reads the access token from `AGENTBOX_TOKEN` (never from a
file in this repository) and uses `https://agentbox.example.com`; most accept `AGENTBOX_URL` to
point elsewhere. How to obtain a token is described in each SDK's README (`sdk/*/README.md`).

| Path | What it shows |
| --- | --- |
| `mcp/claude-code/`, `mcp/codex/` | Registering agentbox as a remote MCP server with a bearer header |
| `mcp/generic.md` | The MCP requests with curl: `server/discover`, `tools/list`, `tools/call box_execute_code` |
| `python/` | SDK quickstart, Playwright over the CDP proxy with a Live View link, a Strands agent over MCP |
| `typescript/quickstart.ts`, `go/quickstart/` | SDK quickstarts |
| `curl/boxes.sh` | The HTTP API without an SDK, including the Connect streaming framing |
| `policies/` | Cedar policies: a department-gated environment, workload-only search, no direct CDP |

Each README says what was actually run. None of the examples has been run against a real agentbox
deployment yet.

# Python examples

| File | What it does | Needs |
| --- | --- | --- |
| `quickstart.py` | Create a named `code` box, run Python, read a file it wrote, stop it | `pip install ../../sdk/python` |
| `playwright_cdp.py` | Start a browser, drive it with Playwright over agentbox's CDP proxy, request a Live View link for a person | the SDK and `playwright` |
| `strands_agent.py` | A Strands agent using agentbox's MCP tools | `strands-agents`, and AWS credentials for its Bedrock model |

All read the access token from `AGENTBOX_TOKEN` and the deployment from `AGENTBOX_URL`
(default `https://agentbox.example.com`). None of them prints the token, a ticket or a Live View
address. How to get a token: `sdk/python/README.md`.

What was run (2026-12-16): none of the three against a real deployment. `strands_agent.py
--list-tools` was run with strands-agents 1.70.0 against a local stub MCP server (MCP Go SDK
v1.9.0, protocol `2026-07-28`) and listed its tools; the agent call itself, which needs a model,
was not run. `quickstart.py` and `playwright_cdp.py` were only checked to import and compile; the
Playwright calls (`connect_over_cdp(url, headers=...)`) match the installed playwright 1.66.0.

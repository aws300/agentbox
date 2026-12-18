# agentbox playground

A demo application for agentbox: a signed-in user chats with a Claude-based agent, and the
agent does real work **through agentbox, as that user**. Every capability of agentbox is shown
as a **Box**, from the simplest to all of them together: it verifies Python code in a sandbox,
searches the web, drives a cloud browser the user watches live, calls enterprise tools behind a
gateway with policy, delegates to a managed agent, and works on a Linux desktop in a box built
from a custom container image, which the user can watch live.

It is also the reference for one question: **how does an agent built with the
[Claude Agent SDK](https://docs.claude.com/en/api/agent-sdk/overview) use agentbox on behalf of
a user?** The answer is two small files:

| File | What it shows |
|---|---|
| [`backend/src/app/playground/delegation.py`](backend/src/app/playground/delegation.py) | How the application gets a short-lived token that says "this user, through this agent" |
| [`backend/src/app/playground/agent.py`](backend/src/app/playground/agent.py) | How the agent is given agentbox (a remote MCP server with that token) and **nothing on its own machine** |

The playground is a separate deployable, like [`../viewer`](../viewer): agentbox itself is a pure
resource server with no sign-in, and an application that people sign in to cannot live in it.

## What happens in a turn

```mermaid
sequenceDiagram
    autonumber
    actor U as User (browser)
    participant P as Playground backend
    participant AS as Authorization server
    participant C as Claude on Bedrock
    participant AB as agentbox

    U->>P: sign in (OIDC code + PKCE)
    P->>AS: code → tokens
    Note over U,P: session cookie = the user's access token (audience: the playground)
    U->>P: Chat("open the text editor and type a greeting")
    P->>AS: POST delegations (Bearer: user token) · first use only
    P->>AS: POST token · RFC 8693 exchange (Basic: agent id + secret, subject_token: user token, resource: agentbox)
    AS-->>P: delegated token · sub = user, act = agent, aud = agentbox, a few minutes
    P->>C: run the agent (IAM role of the pod)
    C-->>P: tool call
    P->>AB: MCP tools/call · Authorization: Bearer delegated token
    AB-->>P: result (agentbox checked token, scope, policy, owner)
    P-->>U: stream: text, tool calls, artifacts
```

- The **user's token** goes to the authorization server and nowhere else.
- The **agent secret** goes to the authorization server and nowhere else.
- The **delegated token** is the only thing sent to agentbox. Its audience is agentbox, so it is
  useless elsewhere; it has no refresh token and lives for minutes. It is cached per user until
  it would no longer outlast a turn.
- The **model** sees none of them. The token is an HTTP header of the MCP connection.
- agentbox sees who the user is (`sub`) and which agent acts (`act`), and applies its own scope
  table, Cedar policy, quota and audit. The playground adds no authority.

No API of the playground has a user field. The owner of a conversation or an artifact is the
subject of the verified session; another user's id answers `NOT_FOUND`.

## What the agent can and cannot do

The agent runs in the playground's pod, so it must not be able to touch that pod. `agent.py`
starts the Claude Agent SDK with:

| Option | Effect |
|---|---|
| `tools=[]` | No built-in tool at all: no shell, file access, web fetch, sub-agents |
| no `box_create`, `box_stop`, `browser_start`, `browser_stop`, `agent_end` | The model opens and closes nothing in agentbox by name: the playground creates the conversation's box and tells the agent its id, and closes what the conversation opened (see [Lifecycle](#lifecycle)) |
| `allowed_tools` = the scenario's list, `permission_mode="dontAsk"` | Only the listed MCP tools run; anything else is denied without a prompt |
| `disallowed_tools` | The built-ins by name as well (defence in depth), and the agentbox tools a scenario does not use |
| `setting_sources=[]`, `strict_mcp_config=True` | No settings file, hook, skill or MCP file is read |
| `verbatim_prompts=True` | A message is sent as written: `@/some/path` reads no file. One exception: when the conversation's box was replaced, the backend prefixes the message with a short note naming the new box id, because a resumed SDK session does not pick it up from the system prompt alone |
| `mcp_servers` | `agentbox` (remote, HTTP, `Authorization: Bearer <delegated token>`); in the Tool Box also `toolset`, agentbox's `/mcp/toolsets/<name>` with the same token; and `playground` (in process) when the scenario has tools of its own |

At the start of every turn the SDK reports the tools the agent really has; a turn whose list
holds anything but tools of those servers is stopped. A test starts the real bundled CLI
and checks the same list (`backend/tests/test_agent_tools.py`).

The agent's own tools (`tools.py`) call agentbox's HTTP API with the same delegated token:

| Tool | What it does |
|---|---|
| (before every turn) | In a scenario that works in a box: `POST /v1/boxes`, or the box of the last turn when `GET /v1/boxes` still lists it. The id goes into the agent's system prompt |
| `show_file(box_id, path)` | Reads a file from a box (`BoxService/ReadFiles`) and shows it beside the conversation: images inline, other files as downloads |
| `browser_open(url)`, `browser_text()`, `browser_screenshot()` | The agent's own Playwright on a cloud browser, **through agentbox's CDP proxy**: `StartBrowser` → `ConnectBrowser` → `connect_over_cdp(cdp_url, headers={"Authorization": "Bearer …"})`. No browser runs in the pod |
| `watch_link()` | `BrowserService/RequestLiveView`: a link to agentbox's view page, shown as "Watch the browser live". The link grants nothing without the user's own sign-in there |

The desktop of scenario 6 is watched without the model as well. "Open the desktop", on the
box's row in the open boxes, calls `OpenDesktop`: the backend runs `sanddesk stream start` in
the box (`BoxService/ExecuteCommand`), asks agentbox for a one-time ticket for port 8081 of the
box (`BoxService/CreateBoxTicket`) and answers with the address of the stream's page,
`https://8081-<box>…/vnc.html?ticket=…&autoconnect=true&resize=scale&view_only=true` (E2B
Desktop's address shape; view-only, because the agent is the one working). The page opens it in
a new tab at once. That address is a bearer capability for up to a minute: it is the answer of
that one call to the signed-in user, it is not logged, it is not an event of the chat, and the
agent never sees it. agentbox's policy must allow `box:port` on the `desktop` environment to
delegated callers for this; where it allows it to people only, the call is `PERMISSION_DENIED`
(`DESKTOP_NOT_ALLOWED`) and the rest of the scenario works as before.

In the Browser Box the live view does not depend on the model: before the agent runs, the
backend starts the conversation's browser and sends the watch link itself
(`Scenario.starts_browser`, `OwnTools.start_browser`), so the link is at the top of the Results
panel before the first page is opened and before any screenshot.

## The scenarios

Data in [`backend/src/app/playground/scenarios.py`](backend/src/app/playground/scenarios.py): a
name, the AgentCore component behind it, a system prompt, a tool list and two or three starter
prompts each. The page lists them in this order, from the simplest Box to all of them together;
each has exactly the tools it needs.

| # | Scenario | AgentCore component | The agent | Tools |
|---|---|---|---|---|
| 1 | **Code Interpreter Box** | Code Interpreter | Verifies Python code by running it: takes a pasted function or a claim, writes checks (plain checks, or `unittest`/`pytest` after finding out by running that they are there), runs them in the conversation's `code` box, and reports a verdict with PASS or FAIL per check; for a failure the failing input and the fix, verified again. One starter prompt has a bug to find | `box_execute_code`, `box_execute_command`, `box_write_files` |
| 2 | **Search Box** | Web Search | Answers in a few sentences from search results, with the sources as links | `web_search` |
| 3 | **Browser Box** | Browser | Opens pages in the conversation's cloud browser, reads their text and takes screenshots. The browser is started and the watch link sent by the backend before the agent runs | `browser_open`, `browser_text`, `browser_screenshot` |
| 4 | **Tool Box** | Gateway + Policy | Calls the tools `echo` and `add` of a toolset (`/mcp/toolsets/<name>`, a second remote MCP server with the same delegated token). The gateway's policy decides each call: a denied call is reported, never worked out by the model | the toolset's `echo`, `add` |
| 5 | **Sub Agent Box** | Harness | Delegates the task to a managed agent and relays its answer as the sub-agent's; a follow-up continues the same sub-agent conversation (the `conversation` handle of the first result) | `agent_invoke` |
| 6 | **Custom Docker Image Box (Runtime V2)** | Runtime v2 | Works in the conversation's box of the `desktop` environment (a custom Runtime v2 image, [`../images/desktop`](../images/desktop): an Xfce desktop built like E2B Desktop, driven by the `sanddesk` command): starts the desktop, opens a program, types and presses keys, takes a screenshot and shows the PNG. The user watches it live with "Open the desktop" (below) | `box_write_files`, `box_execute_command`, `box_read_files`, `box_list_files`; `show_file` |
| 7 | **Research desk** | all together: Search Box + Browser Box + Code Interpreter Box | Searches, reads the best pages in the cloud browser with a screenshot as evidence, analyses the numbers with Python in a `code` box, shows a chart and writes a short cited report | `web_search`, the box tools with `box_execute_code`; `show_file`, `browser_*`, `watch_link` |

The box of scenarios 1, 6 and 7 is created by the backend, not by the model (`Scenario.box`):
one per conversation, before the first turn, under a name the backend generates. The agent is
told its id in the system prompt of every turn and has no `box_create`. That is what lets the
playground close exactly what a conversation opened, and it removes a class of failures seen
with a model that copies an id from an earlier tool result.

A gateway lists a tool under its target's name, `<target>___<tool>` (verified against the demo
gateway on 2026-12-16: `agentbox-demo-tools___add`); `playground.scenarios.toolsetTarget` is
that target, and the page shows the plain name.

Search results, page text, command output and a sub-agent's answer are untrusted. Every prompt
says so, and page text is handed to the model marked as data.

## Lifecycle

A conversation opens things in agentbox that cost money and count against the user's quota
while they are open: a **box** (scenarios 1, 6, 7), a **cloud browser** (3, 7) and a
**conversation with a managed agent** (5). They stay open between the turns of a conversation,
so that a follow-up continues in the same box with the same files. The playground closes what
it opened; agentbox's idle timeout (15 minutes by default) is the fallback, not the plan.

**How the playground knows what is open** (`backend/src/app/playground/boxes.py`):

| Kind | How it is opened | How its id is known |
|---|---|---|
| Box (Code Interpreter, custom image) | By the backend, before the turn: `POST /v1/boxes` with a generated name | The answer of that call. The model cannot create a box |
| Cloud browser | By the backend's own browser tools: `StartBrowser` with a generated name | The answer of that call |
| Conversation with a managed agent | By the model: `agent_invoke`. There is no call that opens one without sending a message | Read from the tool's result (a JSON member, or the line `conversation: <handle>`); checked for shape |

Only these ids are ever listed or closed. agentbox's own lists (`GET /v1/boxes`,
`GET /v1/browsers`) hold everything of the pair (user, acting agent), which includes the user's
other conversations and other clients; the playground uses them to look up its own ids and for
nothing else. A box or a browser whose creation was interrupted (the turn was stopped while
agentbox was creating it) is found again by its generated name.

**What is closed when:**

| When | What is closed | With which token |
|---|---|---|
| "Close" on a row of "Open boxes" | That box, browser or sub-agent conversation | The caller's delegated token |
| "Close boxes" in the conversation's heading | Everything the conversation opened. The conversation stays readable, and its next turn opens again what it needs | The caller's delegated token |
| "New conversation" | Everything of the conversation being left (it can still be restored: its words, not its boxes) | The caller's delegated token |
| Another scenario is chosen | Everything of the conversation being left; when its turn is still running, as soon as that turn has ended | The caller's delegated token |
| Sign-out | Everything of every conversation of the user, **before** the session ends; a running turn is stopped. The page waits up to 10 seconds for it, then signs out regardless | The caller's delegated token; the cached one and the remembered session token are dropped afterwards |
| A conversation expires (`limits.conversationTtl`) or makes room for a newer one (`limits.conversationsPerUser`) | Everything it opened, within a minute | See below |
| A cloud browser has not been used for `limits.browserIdleTimeout` | That browser; the conversation and its box stay | See below |
| The server stops (SIGTERM) | Everything of every conversation, in parallel, from the moment the server starts to drain (after `PRE_STOP`) and for at most 8 seconds | See below |
| The end of a turn | **Nothing.** Only the CDP connection to the browser is dropped; the next turn reconnects | |

The calls are the ones [`../docs/usage.md`](../docs/usage.md) names under "Closing what you
opened": `POST /v1/boxes/{id}:stop`, `POST /v1/browsers/{id}:stop`,
`POST /v1/agents/{name}/conversations/{handle}:end`. A 404 is success: the thing was gone. A
close that fails keeps the box listed, marked "not closed", and "Close" tries again.

**Closing without the user.** Expiry, the idle browser and the shutdown happen with no request
of the user to take a token from. The backend then uses the user's cached delegated token while
it is valid (it lives for `delegation.tokenTtl`, 15 minutes), else it exchanges the session
token the user's last request carried, which it keeps in memory for this one purpose and drops
at sign-out and when the user has no conversation left. **When neither works, nothing is
called and agentbox's idle timeout ends what is open.** That is the usual case for a
conversation that expires after `conversationTtl` (2 hours): by then both tokens have normally
expired, and so, long before, have the boxes. It is also the case for a process that is killed
rather than stopped, and for a close that agentbox does not answer in time.

**What agentbox ended first.** A box or a browser that agentbox stopped by itself is not shown
as open: the list is read from agentbox (`ListOpenBoxes`) when a conversation is shown again,
when the tab comes back into view and every minute while boxes are listed. The next turn
notices too: the backend checks the box against `GET /v1/boxes` before the agent runs and the
browser against `GET /v1/browsers` at its first use, creates a new one under a new name
(agentbox retains the record of a stopped box, and with it the name, for ten minutes: [`../docs/usage.md`](../docs/usage.md)) and tells the agent the new id.
Files in the old box are gone; the agent is told to write them again. A conversation with a
managed agent cannot be listed: it is shown until it is closed or until `agent_invoke` is
refused for its handle, and the agent then starts a new one.

## Configuration

`backend/configs/config.yaml` is the example with every key. The file is named by `-c`, else
`CONFIG_PATH`, else `configs/config.yaml`.

| Key | Meaning |
|---|---|
| `apis.httpAddr`, `apis.grpcAddr`, `apis.metricsAddr` | Listeners; defaults `[::]:8080`, `[::]:8081`, `[::]:9090` |
| `apis.rateLimit`, `apis.timeouts`, `apis.cors` | Rate limits, deadline of unary calls, CORS. A chat turn is bounded by `playground.agent.turnTimeout`, not by `apis.timeouts` |
| `dependencies.auth` | The playground's OIDC client: `oidc://<client id>:<secret, may be empty>@<issuer host>[/<path>]?scope=openid%20profile%20email%20user`. Empty: nobody signs in (guest mode) |
| `dependencies.redis` | Optional: shared rate-limit buckets |
| `playground.agentbox.url` | Base URL of agentbox's public API. MCP is `<url>/mcp` |
| `playground.agentbox.audience` | agentbox's API identifier at the authorization server (the `aud` agentbox expects). Empty: the URL |
| `playground.agentbox.scopes` | Scopes asked for. Default `box:use browser:use browser:cdp browser:view search:use toolset:use agent:use` |
| `playground.delegation.agentId` | The playground's agent registration |
| `playground.delegation.issuer`, `.delegationEndpoint`, `.tokenEndpoint` | Empty: the issuer of `dependencies.auth`, `<issuer>/auth/v1/user/delegations`, `<issuer>/auth/v1/token` |
| `playground.delegation.tokenTtl` | Lifetime of a delegated token, default `15m`. At least one minute more than `agent.turnTimeout` |
| `playground.agent.model` | Bedrock model or inference-profile id. Default `us.anthropic.claude-sonnet-5` |
| `playground.agent.awsRegion` | Empty: `AWS_REGION` of the process |
| `playground.agent.turnTimeout`, `.maxTurns` | A turn is stopped after `10m` or `60` model round trips |
| `playground.agent.stateDir` | Where the SDK keeps conversation transcripts. Empty: a private directory under the temporary directory |
| `playground.scenarios.desktopEnvironment`, `.codeEnvironment`, `.browserEnvironment` | Environment names in agentbox. Defaults `desktop`, `code`, `browser` |
| `playground.scenarios.toolset`, `.toolsetTarget` | The Tool Box: a toolset of agentbox with the tools `echo` and `add`, and the gateway target they belong to. Defaults `demo`, `agentbox-demo-tools`; an empty target is a toolset that lists plain names |
| `playground.scenarios.managedAgent` | The Sub Agent Box: the managed agent it delegates to. Default `assistant` |
| `playground.limits.*` | Conversations per user (8) and their lifetime (2h); artifact size (8 MiB), per-user total (64 MiB) and lifetime (2h); browser idle timeout (5m) |

| Environment variable | Meaning |
|---|---|
| `PLAYGROUND_AGENT_SECRET` | **Secret.** The agent's secret at the authorization server. Must be set together with `playground.delegation.agentId` |
| `APP_DEPENDENCIES_AUTH` | **Secret** when the OIDC client has a secret: overrides `dependencies.auth` |
| `CREDENTIALS_COOKIE` | Must be `true` (on the backend **and** the frontend image): the session is an encrypted HttpOnly cookie that holds the access token. Without it the page sends an ID token, which cannot be exchanged |
| `COOKIE_KEY` | **Secret.** base64 of 32 random bytes, the cookie encryption key. Without it sessions end when the process restarts |
| `COOKIE_KEY_PREVIOUS` | The previous key, for rotation |
| `AWS_REGION` | Region of Amazon Bedrock |
| `APP_PLAYGROUND_AGENTBOX_URL`, `APP_PLAYGROUND_AGENT_MODEL` | Override the two keys |
| `PLAYGROUND_AGENTBOX_TOKEN` | Local work only: a ready token for agentbox, used for every caller instead of the exchange. Never set it where more than one person can reach the playground |
| `DEV_INSECURE_COOKIES` | `1` drops the cookie's `Secure` attribute, for plain-HTTP local work |
| `CONFIG_PATH`, `PRE_STOP`, `SHUTDOWN_TIMEOUT`, `GRACEFUL_TIMEOUT`, `OTEL_*` | The configuration file's path, the shutdown timings, the OpenTelemetry exporter's standard variables |

A delegation that is half configured (an agent id without a secret, or the reverse) stops the
process at startup. With no delegation and no static token, `Chat` answers
`FAILED_PRECONDITION` (`SIGN_IN_REQUIRED`).

## What to register at the authorization server

The steps assume an authorization server that has agents as registered identities and a
per-user delegation to an agent, redeemed by token exchange (RFC 8693). With a server that models
delegation differently, adapt `ensure_delegation` and `exchange_token`.

1. **agentbox as an API.** Identifier = `playground.agentbox.audience`, the value agentbox's
   issuer entry expects as `audience` (by default agentbox's public URL). Scopes: `box:use`,
   `browser:use`, `browser:cdp`, `browser:view`, `search:use`, `toolset:use`, `agent:use`.
2. **The playground as an OIDC client** (authorization code with PKCE).
   Redirect URI `https://<playground host>/auth/oidc/callback`, post-logout redirect URI
   `https://<playground host>/auth/oidc/logout`. Scopes `openid profile email user`
   (`user` lets the session's access token create the user's delegation), plus what your server
   needs to issue a refresh token. The access token must be a JWT (RS256) whose `aud` contains
   the client id.
3. **The playground as an agent.** Allowed scopes = the agentbox scopes above. Its client id is
   `playground.delegation.agentId`, its secret `PLAYGROUND_AGENT_SECRET`. Some servers do
   not allow delegations in their own administrative project: use an ordinary one.
4. **In agentbox**: the issuer registered (`issuers[]`), a Cedar policy that lets delegated
   callers use the `desktop` (with `box:port`, for "Open the desktop"), `code` and `browser` environments, web search, the toolset and
   the managed agent; a toolset (`toolsets[]`, an AgentCore Gateway with the tools `echo` and
   `add`) and a managed agent (`agents[]`, an AgentCore Harness); and for the watch link the
   view page (`server.view_page_url`, [`../viewer`](../viewer)).

The playground creates the user's delegation itself, without a consent page, because it is a
first-party application the user is signed in to. The user sees it under "Agents acting for you"
in their account settings and can revoke it; the next turn then fails once and the one after
creates it again. An application that should ask first sends the user to the consent page
instead (same guide, section 2).

## Amazon Bedrock and IAM

The agent's model runs on Amazon Bedrock with the AWS credentials of the process (IRSA in a pod).
No Anthropic API key is used. The pod's role needs, for the configured model:

`bedrock:InvokeModel` and `bedrock:InvokeModelWithResponseStream` on the inference profile and
on the foundation model behind it, and the account needs access to that model in `AWS_REGION`. The playground needs **no** AgentCore
permission: boxes and browsers are agentbox's, reached with the user's delegated token.
Model access was verified on 2026-12-16 from a workstation in `us-west-2` with
`us.anthropic.claude-sonnet-5` and an administrator role; a role restricted to the two actions
was not tested. The SDK is told to use the same model for its own small tasks, so one model is
all a deployment needs access to.

## Run locally

```bash
# backend: stubs, then the server on :8080
make -C protos gen-python PYTHON=backend/.venv/bin/python     # after `uv sync` in backend/
cd backend
CREDENTIALS_COOKIE=true DEV_INSECURE_COOKIES=1 \
PLAYGROUND_AGENT_SECRET=... AWS_REGION=us-west-2 \
  .venv/bin/app-server -c configs/config.yaml

# frontend: vite on :3000, RPC paths proxied to :8080
cd frontend && npm ci && npm run dev
```

Without an authorization server: leave `dependencies.auth` empty and set
`PLAYGROUND_AGENTBOX_TOKEN` to a token agentbox accepts; everybody is then the guest user acting
as that token's identity. Without a page at all:

```bash
cd backend
AGENTBOX_URL=https://agentbox.example.com AGENTBOX_TOKEN=... AWS_REGION=us-west-2 \
  .venv/bin/python scripts/live_smoke.py          # one turn per scenario, artifacts under /tmp
  .venv/bin/python scripts/live_smoke.py tool-box sub-agent-box    # or only the named ones
```

## API

[`protos/playground/v1/playground.proto`](protos/playground/v1/playground.proto), served as
Connect (`/playground.v1.PlaygroundService/<Method>`) and REST:

| Method | REST | |
|---|---|---|
| `ListScenarios` | `GET /v1/scenarios` | The scenarios in the order the page shows them: name, AgentCore component, description, starter prompts |
| `Chat` (server stream) | `POST /v1/chat` | One turn. Events: `started` (the conversation id, generated by the server on the first turn), `text_delta`, `tool_started`, `tool_finished` (tool name and a short summary with tokens and signed addresses removed), `artifact_added`, `watch_link`, `box_opened` and `box_closed` (what the conversation has open in agentbox), `error`, `done`. One running turn per user; closing the stream cancels the turn |
| `GetArtifact` | `GET /v1/artifacts/{artifact_id}` | The bytes of an artifact, for its owner only |
| `ListOpenBoxes` | `GET /v1/conversations/{conversation_id}/boxes` | What the conversation opened and agentbox still has: kind, name, id, state, when it was opened |
| `CloseBoxes` | `POST /v1/conversations/{conversation_id}/boxes:close` | Close the boxes named in `box_ids`, or all of the conversation's. Answers which are closed and which could not be. Refused while a turn of the conversation runs (`TURN_IN_PROGRESS`) |
| `CloseAllBoxes` | `POST /v1/boxes:closeAll` | Close what every conversation of the caller opened, and stop a running turn. Sent by the page before a sign-out |
| `OpenDesktop` | `POST /v1/conversations/{conversation_id}/desktop:open` | Start the stream of the conversation's desktop box and answer with the address to watch it at (`url`, with a one-time ticket, and `expire_time`). `NO_DESKTOP` when the conversation has no open desktop box, `DESKTOP_NOT_ALLOWED` when agentbox's policy refuses the port, `DESKTOP_UNAVAILABLE` when the stream did not start |

The sign-in is `auth.v1.AuthService` (`Authorize`, `Token`, `Logout`, `GetUserInfo`).

## Deploy

Two images (linux/arm64), one hostname:

| Image | Build context | Listens | Serves |
|---|---|---|---|
| frontend | `playground/frontend` | `80` | the page: `/`, `/auth/oidc/*`, `/assets/*`, `/healthz` |
| backend | `playground/backend` (after `make -C playground/protos gen-python`) | `8080` (HTTP), `8081` (gRPC, not routed), `9090` (metrics) | `/auth.v1.AuthService/*`, `/playground.v1.PlaygroundService/*`, `/v1/*`, `/healthz`, `/readyz` |

Route the three backend path prefixes to the backend's port 8080 and everything else to the
frontend. The chat stream stays open for as long as a turn runs (up to `turnTimeout`): the
gateway must not buffer responses and needs an idle timeout above that. The backend needs a
writable `/tmp` and outbound HTTPS to the authorization server, to agentbox (also WebSocket, for
CDP) and to Amazon Bedrock.

## Limits

- **One replica.** Conversations, the SDK's transcripts, artifacts and the one-turn-per-user rule
  are in the memory and on the local disk of one process. A restart ends every conversation.
  A product would keep artifacts in object storage and conversations in a store, both under the
  owner key.
- A delegated token is not refreshed inside a turn; `tokenTtl` is therefore longer than
  `turnTimeout`.
- What a conversation opened is closed as [Lifecycle](#lifecycle) says. What the playground
  cannot close is left to agentbox's idle timeout: after a crash or a kill (the list of what is
  open is in memory), when no token can be had without the user, when a browser tab is simply
  closed (the conversation then expires after `conversationTtl`, with tokens that have long
  expired), and when the shutdown's 8 seconds do not suffice. The shutdown's close starts with
  the drain, after the pre-stop wait: keep `GRACEFUL_TIMEOUT` and the pod's termination grace
  period above `PRE_STOP` + 10 seconds.
- A box is created before every first turn of scenarios 1, 6 and 7, also for a message that
  turns out not to need it.
- The page reads the assistant's text with its own small Markdown reader (headings, emphasis,
  code, lists, tables, `http(s)` links); HTML in an answer is shown as text and images are not
  loaded ([`frontend/README.md`](frontend/README.md#the-agents-markdown)).

## Verification status

| What | Status |
|---|---|
| Unit tests (no network): the two authorization-server requests, the tool restriction including the tool list of the real bundled CLI, the chat stream, ownership, the lifecycle of what a conversation opens (against a stand-in agentbox) | pass |
| The lifecycle against a real agentbox: the backend-created box, the three close calls, close on "New conversation", scenario switch, sign-out and pod shutdown, the Sub Agent Box row | **Verified on a deployment (2026-12-17)**. Not verified: a conversation expiring by TTL, and a box ended by agentbox's idle timeout while its conversation is open |
| The model on Amazon Bedrock through the SDK | run for real (`us.anthropic.claude-sonnet-5`, us-west-2) |
| The agent end to end (`scripts/live_smoke.py`; a follow-up turn resuming the session) | run for real against Bedrock and a **stand-in** for agentbox that speaks MCP `2026-07-28` and `ReadFiles`, with the scenario 6 of that time (it rendered an image in a custom image; replaced by the desktop on 2026-12-17). The bundled CLI (2.1.348) opens with `server/discover` at `2026-07-28`, agentbox's default version |
| Against a real agentbox: boxes, a custom-image environment, web search, the CDP proxy with Playwright, the watch link, the toolset with its gateway policy, the managed agent | run for real on 2026-12-16, in a browser: every scenario as it was then, see below. Scenario 6 was a different custom image at that time |
| Scenario 6 on the `desktop` environment (`sanddesk` through `box_execute_command`), and `OpenDesktop` with "Open the desktop" | **Not verified against a real agentbox or in a browser.** Unit tests only: the prompt's facts, the call sequence against the stand-in agentbox (`ExecuteCommand`, `CreateBoxTicket`), the address shape, the refusals; the page's decoder and address check |
| Against a real authorization server: sign-in, creating the delegation, the exchange | run for real on 2026-12-16 (browser sign-in with consent, sign-out) |

## Layout

```
playground/
├── protos/      auth/v1 (sign-in), playground/v1 (the API), buf.yaml, Makefile
├── backend/     Python 3.13: the server, the agent, the tests (backend/README.md)
├── frontend/    SolidJS 2 single-page app (frontend/README.md)
└── contracts/   platform behaviour cases the backend's tests run (contracts/README.md)
```

## Verify

```bash
cd protos   && buf lint && make gen-python PYTHON=../backend/.venv/bin/python
cd backend  && ruff check src/ tests/ scripts/ && ruff format --check src/ tests/ scripts/ && mypy --strict src/ && pytest
cd frontend && npm ci && npx tsc --noEmit && npx vitest run && npx vite build && \
  node scripts/check-classes.mjs && node scripts/check-css.mjs
```

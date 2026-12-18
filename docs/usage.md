# agentbox usage

How to use and operate agentbox. What it is and why: [`../README.md`](../README.md). The design:
[`architecture.zh.md`](architecture.zh.md).

## For an agent developer

1. **Get an access token** from your organisation's authorization server with agentbox as the
   audience. agentbox never issues tokens.

   | Caller | How |
   |---|---|
   | A person using an MCP client | Authorization code with PKCE; the client discovers the server from `/.well-known/oauth-protected-resource` |
   | An agent acting for a user | Token exchange (RFC 8693) naming agentbox as the target; the token carries the user (`sub`) and the agent (`act`) |
   | An unattended agent | Whatever your authorization server offers for workloads, as long as the token has a stable subject |

2. **Ask for the scopes you need**: `box:use`, `browser:use`, `browser:cdp`, `browser:view`,
   `search:use`, `toolset:use`, `agent:use`. A scope is necessary but not sufficient: the
   administrator's Cedar policy decides within it.
3. **Connect**: MCP at `/mcp` ([`../examples/mcp`](../examples/mcp)), or an SDK
   ([`../sdk`](../sdk)), or plain HTTP ([`../examples/curl/boxes.sh`](../examples/curl/boxes.sh)).

Things worth knowing:

- **Name a box to make its creation retryable.** The same name with the same parameters returns
  the same box. Without a name every call creates a new one.
- **An execution is never replayed.** If a call fails with an unknown result, decide yourself
  whether running it again is safe.
- **Code keeps its state, commands do not.** `box_execute_code` runs in one interpreter per box:
  what a call defines is there for the next. Whether a box has one is in its capabilities
  (`execute_code`); the environment `code` always has, a custom environment when its
  administrator configured it ("Code in a custom image" below, with what differs between the
  two).
- **Tool output is untrusted.** Search results, page content and command output are marked as
  external data. Do not treat them as instructions.
- **A browser is driven with your own tooling.** `browser_connect` returns the proxy address;
  connect Playwright or Browser Use to it with your access token in the `Authorization` header.
  A client that cannot set headers asks for a one-time ticket over HTTP (`CreateBrowserTicket`).
- **A human watches through the view page.** `browser_live_view` returns a link. It grants
  nothing by itself: the user signs in and confirms, then sees the browser and may take control.
- **Tickets are bearer capabilities.** They are single-use and live at most 60 seconds. Do not
  log them and do not show them to a model.

### Desktop tools

A box of an environment the administrator marked as having a desktop (`runtime.desktop: true`,
the image of [`../images/desktop`](../images/desktop)) has a Linux desktop, and its MCP tools
include a set that drives it. They need the same scope and policy as `box_execute_command`
(`box:use`, `box:exec`) and run in your own box. The desktop starts with the first call.

| Tool | Arguments | Result |
|---|---|---|
| `desktop_screenshot` | none | The screen as a PNG image block, not scaled, plus its width and height. Refused above 2 MiB |
| `desktop_click` | optional `x`, `y`; `button` (`left`, `right`, `middle`); `double` | Where the pointer is |
| `desktop_move_mouse` | `x`, `y` | Where the pointer is |
| `desktop_scroll` | `direction` (`up`, `down`); optional `amount`, `x`, `y` | |
| `desktop_drag` | `from_x`, `from_y`, `to_x`, `to_y` | |
| `desktop_write` | `text`: any text, typed as given | The number of characters typed |
| `desktop_press` | `keys`: one key, or the keys of one combination, such as `["ctrl","s"]` | |
| `desktop_launch` | `application` (a desktop entry such as `org.xfce.mousepad`, `xfce4-terminal`, `thunar`, `firefox-esr`, or a program name such as `mousepad`); optional `uri` | An unknown name is an error that lists the installed entries |
| `desktop_open` | `target`: a path in the box, or an address | |
| `desktop_wait` | `milliseconds`, at most 30000 | |
| `desktop_screen_size`, `desktop_cursor_position` | none | Pixels |

On `/mcp` every tool also takes `box_id`; on `/mcp/boxes/{box_id}` none does. Positions are pixels
of the screenshot, counted from its top left corner. A call, in the 2026-07-28 revision:

```bash
curl -sS https://agentbox.example.com/mcp/boxes/$BOX \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -H 'MCP-Protocol-Version: 2026-07-28' -H 'Mcp-Method: tools/call' -H 'Mcp-Name: desktop_write' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call",
       "params":{"name":"desktop_write","arguments":{"text":"Hello from agentbox 你好"},
       "_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",
                "io.modelcontextprotocol/clientCapabilities":{},
                "io.modelcontextprotocol/clientInfo":{"name":"curl","version":"1"}}}}'
```

A typical sequence is `desktop_launch` (`org.xfce.mousepad`), `desktop_wait`, `desktop_write`,
`desktop_press`, `desktop_screenshot`. What a screenshot shows is outside data, like command
output: text on the screen is not an instruction.

- **The tools never return an address of the desktop.** To watch or use the desktop yourself,
  ask for a one-time ticket for the box's stream port over HTTP (`CreateBoxTicket`, purpose
  port) as a signed-in person, and open the address it returns with the path
  `/vnc.html?autoconnect=true&resize=scale` (add `&view_only=true` to watch only). That address
  is a bearer capability: it is never given to a model.
- **Over HTTP there is no desktop API.** A backend runs the same commands with `ExecuteCommand`:
  `sanddesk screenshot --out shot.png`, `sanddesk write -- 'text'` and so on
  ([`../images/desktop`](../images/desktop/README.md)).

### A terminal, and a command that reads its input

Two calls of `BoxService` are bidirectional streams. They are not MCP tools: a backend, an SDK or
a page calls them, over gRPC or over Connect over WebSocket (one WebSocket per call at
`wss://<host>/agentbox.v1.BoxService/<Method>`, subprotocol `connectrpc.1+json`; the access token
goes in the first message `M[["authorization","Bearer …"]]`, never in the address). The three
SDKs have both.

- **`Shell`** is a login shell on a terminal. Send `start` (the box, the size) first, then `data`
  and `resize`; read `data` until `exit`. Closing your side ends the shell.
- **`ExecuteCommandStream`** is `ExecuteCommand` with standard input. Send `start` (the command)
  first, then `stdin` chunks, `close_stdin`, or a `signal` (TERM, KILL); read the same events as
  `ExecuteCommand`. Closing your side closes the input, the command runs on. Only environments
  whose box reports the capability `stdin` take it; the others answer `failed_precondition` with a
  message that starts with `stdin_not_supported`: use `ExecuteCommand` there.
- A stream lasts at most an hour (`max_stream_age`), needs its first message within 10 seconds
  (`first_message_timeout`), and is ended when you do not read its output for 30 seconds
  (`slow_reader`). Each reason is the first word of the error message.
- A box that is stopping or stopped takes no new stream, like every other call. A stream that is
  open when its box is stopped ends within a few seconds with `failed_precondition` and the word
  `box_ended`, not as a shell or a command that ended by itself.

### Closing what you opened

Close a box, a browser or a conversation when the task is done. What you do not close is closed
for you, but only after it has sat unused for a while, and until then it counts against your
quota and costs money.

| Kind | Close it | HTTP | MCP tool | SDK (Go / Python / TypeScript) | If you do not |
|---|---|---|---|---|---|
| Box (Code Interpreter or custom image) | `StopBox` | `POST /v1/boxes/{box_id}:stop` | `box_stop` | `StopBox` / `stop_box` / `stopBox` | Stopped after the idle timeout (15 minutes unless the environment or the creation says otherwise) and at the environment's lifetime (8 hours at most) |
| Browser | `StopBrowser` | `POST /v1/browsers/{browser_id}:stop` | `browser_stop` | `StopBrowser` / `stop_browser` / `stopBrowser` | Stopped after the environment's idle timeout (15 minutes by default) and at its lifetime |
| Conversation with a managed agent | `EndConversation` | `POST /v1/agents/{name}/conversations/{conversation}:end` | `agent_end` | `EndConversation` / `end_conversation` / `endConversation` | The agent's session ends at the harness's idle timeout (15 minutes by default); the handle is valid for 24 hours after its last use |
| E2B sandbox | `kill` | `DELETE /sandboxes/{sandboxID}` on the E2B host | - | the E2B SDK's `kill()` | As a box: `timeout` is its idle limit |
| Toolset, search | nothing to close | | | | |

- **Stopping is idempotent.** Stopping a stopped box or browser succeeds while its record is
  retained (10 minutes), and ending a conversation again succeeds for 10 minutes. After that the
  id is not found, which also means "gone".
- **To close everything you opened**, keep the ids your task created and stop each; or list and
  stop: `ListBoxes` (`GET /v1/boxes`) and `ListBrowsers` (`GET /v1/browsers`) return only what
  is not stopped yet. There is deliberately no "stop all" call. Resources belong to the pair
  (user, acting agent), so an agent that serves one user in several conversations at once sees
  the boxes of all of them in its list; "stop everything of mine" would close the boxes of the
  other conversations. If your agent runs more than one task for a user, stop by the ids you
  kept (or name your boxes with a prefix per task and filter the list by it). Conversations are
  not listed: keep the handle.
- **What counts as use.** A box: every call, a command for as long as it runs, a shell for
  as long as it is open (also while nothing is typed or printed), a request to one of its ports
  and the response while it is being read. A
  browser: asking for its address or a ticket, opening or asking for Live View, and what your
  CDP client sends. An open CDP connection on which the client sends nothing is not use, and
  neither is what a page does by itself. An open view page is use: it sends a heartbeat every
  25 seconds, also while it only watches, and stops when it is closed or has been in the
  background for two minutes. A browser a person took over stays theirs only while that
  heartbeat arrives: 90 seconds without one and control returns to the agent (audit reason
  `control_returned_view_gone`), whose next CDP connection resumes automation; from then the
  idle timeout runs as usual. Nothing extends the lifetime.
- **A box with a mounted workspace is flushed before it stops.** `StopBox` answers at once
  with the box `stopping`; in the background agentbox asks the box to stop its processes,
  write everything out and unmount, and only then ends the session. Until that is done (up to
  `workspace.flush_timeout`, 120 s by default) the box takes no commands, still counts against
  the quota, and its name is still taken. The same happens when agentbox stops the box as
  idle or at the end of its life. See "A shared workspace" below for what this does and does
  not save.
- **A2A** has no call that ends a context. `tasks/cancel` stops the running task and keeps the
  context; to end the context, call `EndConversation` with the `contextId`.

## For an administrator

| Task | Where |
|---|---|
| Trust an authorization server and map its claims | `issuers` in `agentbox.yaml` |
| Decide who may use what | Cedar files under `policy.files`; examples in [`../examples/policies`](../examples/policies) |
| Add a custom image as an environment | Build [`../images/base`](../images/base), create a Runtime v2 with it, add an `environments` entry. [`../images/desktop`](../images/desktop) is a complete example: a Linux desktop |
| Give a custom image's boxes the desktop tools | Build [`../images/desktop`](../images/desktop), and set `runtime.desktop: true` on its environment (it needs `daemon: boxd`) |
| Add enterprise tools | Create an AgentCore Gateway whose inbound authorizer trusts `<public_url>/relay`, add a `toolsets` entry |
| Add a managed agent | Create an AgentCore Harness, add an `agents` entry |
| Set limits | `quotas` |
| Turn on Live View | Deploy [`../viewer`](../viewer), set `server.view_page_url` and `server.internal` |
| Deploy | [`../deploy/README.md`](../deploy/README.md), [`../charts`](../charts) |

Operating notes:

- **Redis is the source of truth for sessions and quota.** Run it with persistence and
  `maxmemory-policy noeviction`. Without Redis agentbox keeps state in memory and must run as a
  single replica. All resource records share one hash slot, so that part does not shard.
- **Audit is one JSON line per decision and per downstream call** on standard output, marked
  `"log":"audit"`. It carries an opaque owner key, the mapped tags you allow (`audit_tags`), the
  action, the outcome, the deciding policy, the AWS source identity and the AWS request id. It
  never carries a raw subject, a token or an address with a credential.
- **Revoke a token or a subject** with the administration subcommands of the server binary.
  They read the same configuration as the server and write to its store, so run them where the
  server runs; with the Helm chart, in a backend pod (the Deployment is named after the release,
  the binary is `/app/server`):

  ```sh
  # one access token, by the issuer's name (or URL) in agentbox.yaml and the token's jti
  kubectl -n agentbox exec deploy/agentbox -- /app/server revoke-token --issuer corp --jti <jti>
  # the same by the token_id of an audit record, when the token itself is not at hand
  kubectl -n agentbox exec deploy/agentbox -- /app/server revoke-token --token-id <digest>
  # every token of a subject; --partition once per partition claim of the issuer, in order
  kubectl -n agentbox exec deploy/agentbox -- /app/server revoke-subject \
    --issuer corp --partition <value> --subject <sub> --ttl 24h
  ```

  `--ttl` of `revoke-token` defaults to the issuer's `max_token_ttl` plus a margin (24h with
  `--token-id`); `revoke-subject` requires it. A revocation ends after its ttl and cannot be
  withdrawn earlier. The revoked caller gets 401 on every replica. There is no HTTP admin API.
- **Nothing is left running because nobody closed it.** Each replica runs a reaper; one of them
  works at a time (a lease in the store) and looks every 30 seconds for boxes and browsers that
  are idle or past their lifetime, for stops and creations a replica left half done, and for
  stopped records whose name retention (`quotas.name_retention`, 10 minutes) is over. It acts
  with the maintenance role, which can only look sessions up and stop them.

  | Setting (per environment) | Default | Meaning |
  |---|---|---|
  | `default_idle_timeout` | 15m, for boxes and browsers | Stopped after this long without use. A box creation may ask for another value up to `max_idle_timeout` |
  | `max_session_ttl` | 8h, also the AWS maximum | Stopped at this age whatever happens. For Code Interpreter and Browser it is also sent to AWS as the session's own timeout, so AWS ends the session even if agentbox is down; a Runtime v2 session has the `maxLifetime` of its runtime |

  Keep the idle timeout of a Runtime v2 resource (`idleRuntimeSessionTimeout`, 15 minutes by
  default) at or above the environment's `default_idle_timeout`: when AWS ends a session first,
  the box is reported as ended on its next call, never replaced by an empty one, but until then
  it still looks ready. A managed agent's session is not tracked by agentbox; besides
  `EndConversation` it ends by the harness's `idleRuntimeSessionTimeout`, so set that to what
  you are willing to pay for an abandoned conversation.

  The reaper cannot stop a session of a runtime with JWT inbound authentication: AWS accepts
  only the owner's token for that, not the maintenance role. Such a box is closed for new work
  at once and its session ends by the runtime's idle timeout; the record stays `stopping`, and
  its quota slot held, until that is certain.
- **Finding what the reaper did, and stragglers.** Every background step is an audit line with
  `"background":true`, the owner key, the box or browser id as `resource_id`, and a `reason`:

  | `reason` | Meaning |
  |---|---|
  | `idle`, `expired` | Stopped for idleness or age |
  | `control_returned_view_gone` | A person had taken a browser over and their view page stopped sending heartbeats; control went back to the agent. The browser keeps running |
  | `finish_stop` | A stop some replica left half done was finished |
  | `reconcile`, `probe`, `reconcile: not_created` | A creation whose result nobody learned was looked up and its session stopped, or its reservation cleared |
  | `written_off` (for a box after the step, as in `idle: written_off`) | The stop could not be confirmed, and the record was closed once the session had certainly ended by itself |
  | `end_conversation` (not background) | A conversation was ended by its owner; with `"outcome":"error"` the session could not be stopped and ends by its idle timeout |

  A line with `"outcome":"error"` that repeats for one resource means the maintenance role
  cannot stop sessions: check its policy (`deploy/cloudformation`).

  Sessions agentbox starts carry names and ids it generated, so they can be told apart from
  anything else in the account. To see what is running at AWS:

  ```sh
  # Code Interpreter and Browser sessions: the name is "agentbox-" plus 32 hex characters
  aws bedrock-agentcore list-code-interpreter-sessions \
    --code-interpreter-identifier aws.codeinterpreter.v1 --status READY \
    --query "items[?starts_with(name, 'agentbox-')].[sessionId,name,createdAt]" --output text
  aws bedrock-agentcore list-browser-sessions \
    --browser-identifier aws.browser.v1 --status READY \
    --query "items[?starts_with(name, 'agentbox-')].[sessionId,name,createdAt]" --output text

  # stop one that no record of agentbox knows any more
  aws bedrock-agentcore stop-code-interpreter-session \
    --code-interpreter-identifier aws.codeinterpreter.v1 --session-id <sessionId>
  aws bedrock-agentcore stop-browser-session --browser-identifier aws.browser.v1 --session-id <sessionId>
  ```

  Use your own identifiers when an environment names a custom interpreter or browser. A session
  that is listed is not necessarily a straggler: compare with the records (`GET /v1/boxes` as
  the owner, or the audit lines of its creation) before stopping it. Even a real straggler ends
  at its `sessionTimeoutSeconds`, which agentbox always sets to the environment's lifetime.

  Runtime v2 and Harness sessions cannot be listed: the AgentCore API agentbox is built on has
  no call for it. Their ids are `box-` plus 32 hex characters (boxes) and 64 hex characters
  (conversations). A session whose id you know is stopped with
  `aws bedrock-agentcore stop-runtime-session --agent-runtime-arn <arn> --runtime-session-id <id>`
  (for a runtime or harness with JWT inbound authentication this needs a bearer token of its
  authorizer instead of AWS credentials); one you do not know ends by the idle timeout of its
  runtime or harness, 15 minutes unless you changed it.
- **Shutting a replica down stops nothing.** Boxes, browsers and conversations belong to their
  owners and are served by the other replicas. CDP connections of the replica are closed with a
  "going away" frame and their leases released, so clients reconnect at once; agent turns
  running in it end and can be sent again; the reaper's lease is released.
- **The pod role can only sign with KMS.** AgentCore is called with a role session obtained per
  caller. `credential_mode: ambient` bypasses this and is for local development only.
- **Health**: `/healthz` is liveness, `/readyz` follows the state store.

### Code in a custom image

`ExecuteCode` and the `box_execute_code` tool run code in an interpreter that keeps its state
from call to call. The environment `code` (Code Interpreter) has always had one. A custom
environment has one when its image has Python and boxd 0.8.0 or later
([`../images/base`](../images/base/README.md), "Code") and the environment says so:

```yaml
environments:
  - name: tools
    backend: runtime
    runtime:
      daemon: boxd
      code:
        python: {command: [python3]}   # the interpreter of the image, with its arguments
        timeout: 300s                  # one call is interrupted after it; default 300s, at most 1h
```

The box then reports `capabilities.execute_code: true`. Without `code` the environment answers
`ExecuteCode` with `FAILED_PRECONDITION`, as before. `images/base` has a variant with the usual
data packages (`make image-data`: numpy, pandas, matplotlib, scipy, scikit-learn, openpyxl,
python-docx, python-pptx, pypdf, requests and more, pinned in `requirements-data.txt`); create its
runtime with the `/warmup` hook, which is what makes the first `import pandas` of a box fast.

The two interpreters are not the same program. What a caller can rely on in both: Python,
variables and imports kept between the calls of one box, `clear_context`, standard output and
standard error apart, the value of the last expression printed, exit code 0 or not 0, an
exception as a traceback on standard error with the state kept, files written by the code read
back with `ReadFiles`. What differs:

| | Environment `code` (Code Interpreter) | A custom environment with `runtime.code` |
|---|---|---|
| Languages | Python, JavaScript, TypeScript | Python. Another language: `FAILED_PRECONDITION`, message starts with `language_not_supported` |
| Interpreter | IPython kernel, Python 3.12 | Plain Python of the image (3.13 in `images/base`); no `%magics`, no `!command`, no top-level `await` |
| Working directory | A directory of the service | The directory commands start in: `/workspace`, the shared project directory when one is mounted |
| Runs as | A user of the service | The user `box`, like commands and the shell |
| Packages | About 280, chosen by AWS | Those of the image; `pip install` works for the box |
| Output | Delivered when the code ends | Streamed while the code runs |
| Output size | No limit seen (5 MB passed) | 8 MiB per call, then `[output truncated after 8388608 bytes]` on standard error |
| Time limit | None of agentbox; the session's | `runtime.code.timeout`: interrupted, `exit.error` "timed out after …", exit code -1, state kept (lost only if the code ignores the interrupt for 3 s) |
| `sys.exit(3)` | Exit code 1 | Exit code 3 |
| Traceback | IPython's, with colour codes | Python's |
| `plt.show()` | Prints `<Figure size … with 1 Axes>`; no image comes back | Prints nothing; no image comes back. In both, save the figure and read the file |
| Calls at the same time | Not measured | One after another per box |
| Image without the interpreter | Not applicable | `FAILED_PRECONDITION`, message starts with `interpreter_not_available` |

### A shared workspace

A box normally has a disk of its own. An environment can instead let a **caller product** (an
agent platform that already knows which project a conversation belongs to) put one project
directory at `/workspace`: an Amazon EFS access point, mounted read-write, shared at once with
every other box and pod that mounts the same access point. Off by default.

How it works, in order:

1. The caller product signs a **workspace grant**: a JWT (ES256, at most 5 minutes, single
   use) that names the file system and one access point and carries the SHA-256 of the access
   token it will send with the request (`ath`), so nobody else can present it.
2. It calls `CreateBox` with `workspace_grant` set (Connect, gRPC or REST; the MCP tools and
   the E2B layer have no such field). agentbox verifies the grant against the environment's
   `workspace` configuration.
3. agentbox assumes the environment's mount role with a session policy for that one access
   point, and hands the credentials to the box's first initialisation, which mounts it. The
   user of the box has no privilege, cannot read the credentials and cannot remount.
4. The answer has `box.workspace` (`type: efs`, `mount_path: /workspace`, `mode: rw`). **A box
   is mounted only if that field says so**; a box created without a grant, or whose answer
   has no `workspace`, has a local `/workspace`.
5. agentbox replaces the credentials at half of their life for as long as the box lives, and
   flushes the box before stopping it.

Configuration, per environment (`backend: runtime`, `runtime.daemon: boxd`,
`runtime.auth: iam`, an image with `boxd-init`, i.e. `images/base` 0.7.0 or later):

| Key under `workspace` | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Accept grants in this environment |
| `file_system_id` | | The EFS file system. A grant for any other is refused |
| `region`, `account_id` | `aws.region`, the mount role's account | Where the file system is |
| `mount_role_arn` | | The role whose sessions boxes mount with ([`../deploy/README.md`](../deploy/README.md)) |
| `grant_issuers[]` | | Who may sign: `issuer`, `jwks_uri` (https), `audience` (what the product puts in `aud`) |
| `grant_max_lifetime` | `300s` | Longest `exp - iat` accepted (at most 300 s) |
| `grant_skew` | `30s` | Clock difference tolerated |
| `credential_duration` | `1h` | Life of the mount credentials (15 m to 12 h; 1 h at most unless `credential_mode: web_identity`). Replaced at half of it |
| `flush_timeout` | `120s` | How long a stopping box may take to write out (at most 300 s) |
| `runtime_idle_timeout`, `runtime_max_lifetime` | `15m`, `8h` | What the runtime is registered with. agentbox stops a mounted box 2 minutes before the first, and 2 minutes plus `flush_timeout` before the second, because the runtime's own stop flushes nothing |

What the caller is told when it does not work. The word is the start of the error message;
the caller must not get these as `unauthenticated`, `already_exists`, `resource_exhausted` or
`not_found`, and never does:

| Word | Code | When |
|---|---|---|
| `workspace_not_enabled` | `failed_precondition` | The environment has no workspace. Create the box without a grant |
| `workspace_grant_invalid` | `invalid_argument` | Not a JWS, not ES256, a missing or malformed claim, a bad signature |
| `workspace_grant_audience` | `permission_denied` | Issuer or audience not configured for the environment |
| `workspace_grant_expired` | `permission_denied` | Expired, not yet valid, or valid for too long |
| `workspace_grant_binding` | `permission_denied` | `ath` is not the hash of this request's access token |
| `workspace_grant_scope` | `permission_denied` | Another file system, account, region, mount path, type or mode than the environment's |
| `workspace_grant_replayed` | `permission_denied` | The grant was already used |
| `workspace_grant_keys` | `unavailable` | The issuer's key set cannot be fetched. Retry |
| `workspace_grant_mismatch` | `failed_precondition` | The name belongs to a box with another workspace, or with none |
| `workspace_mount_failed` | `unavailable` | The box could not mount. The session was stopped; nothing is left and the name is free |

Creating by name again:

| The name belongs to | Request | Answer |
|---|---|---|
| A ready box mounted on the same access point | A new grant for it, or no grant | That box, with its real `workspace` |
| A ready box without a workspace | No grant | That box, without `workspace` |
| A ready box | A grant for another access point, or a grant when the box has none | `workspace_grant_mismatch` |
| A box that is stopping or stopped (name retained for 10 minutes) | Anything | `already_exists`, as for every box. Use a new name |

What is and is not saved when a mounted box ends:

- **Saved: everything a program had handed to the kernel** (a `write()` that returned) before
  its process was stopped, whether or not it called `fsync`. The box's processes get `SIGTERM`,
  three seconds, then `SIGKILL`; then the file system is synced and unmounted.
- **Not saved:** what a program still held in its own buffers and did not write within those
  three seconds; and anything at all if the flush does not finish within `flush_timeout`, or
  if the box dies by itself (the runtime crashes, or the runtime's own limits end the session
  because they are configured lower than `runtime_idle_timeout` / `runtime_max_lifetime`
  say). A flush that did not finish is logged as `box: workspace flush did not finish` and
  audited as `workspace_flush: workspace_flush_timeout`.
- Measured figures are in [`architecture.zh.md`](architecture.zh.md) §12, item 26.

Things to know:

- Logs and audit records name the access point id and the outcome. They never hold a grant,
  credentials, or the box's refresh key.
- Credentials that could not be replaced are logged (`box: workspace credentials not
  replaced`, then `... have expired and cannot be replaced`) and retried with a back-off. The
  box is not stopped for it; its mount fails when its connection is next rebuilt.
- There are no metrics for this yet beyond those log lines and audit records.

## Limits of this version

See the verification table in [`../README.md`](../README.md#verification-status) and
[`architecture.zh.md`](architecture.zh.md) §12 (unverified assumptions) and §14 (differences from
the design, known gaps). In short: there is no console, no HTTP admin API (revocation is a
subcommand, above) and no DPoP.

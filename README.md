# agentbox: Serverless Agent Box by AWS

[中文说明](README.zh.md)

**agentbox gives any AI agent a safe place to run code, drive a browser, search the web, call
enterprise tools and delegate to managed agents, on AWS, without running any sandbox
infrastructure yourself.**

It is one service that wraps six [Amazon Bedrock AgentCore](https://aws.amazon.com/bedrock/agentcore/)
capabilities behind one set of tools, one identity model and one audit trail:

| What the agent gets | Tool family | AgentCore component behind it |
|---|---|---|
| A box that runs Python, JavaScript/TypeScript and shell | `box_*` | Code Interpreter |
| A box built from your own container image (git, ffmpeg, a CLI agent, any binary) | `box_*` | Runtime v2 |
| A cloud browser, driven over CDP with the agent's own Playwright or Browser Use, that a human can watch and take over | `browser_*` | Browser |
| Web search | `web_search` | Web Search |
| Your enterprise APIs as tools, with per-call policy | `/mcp/toolsets/{name}` | Gateway + Policy |
| A configured, managed agent to delegate to | `agent_invoke`, A2A | Harness |

Any agent can use it: Claude Code, Codex, Strands Agents, Microsoft Agent Framework, or your own
code. It speaks **MCP** (the main entrance), **HTTP** (Connect, gRPC and REST from one protobuf
API), **A2A** (for managed agents) and **WebSocket** (CDP and an interactive shell).

> **Status: first implementation, verified end to end against real AWS, not yet production-proven.**
> All six capabilities, the view page and the demo app have run on a real deployment (Amazon EKS,
> us-west-2, December 2026). What was measured and what is still open is listed in
> [Verification status](#verification-status).

## Why it exists

AgentCore gives you the building blocks. Putting them in front of agents used by many people
still leaves you with the hard part:

- **Who is calling?** An agent acts for a user, or for itself. Each AgentCore component
  authenticates differently (three only accept IAM, three can verify a JWT).
- **Whose box is this?** Sessions must be isolated per user and per agent, counted against a
  quota, and cleaned up when a replica crashes halfway through creating one.
- **What leaves the building?** A CDP address is full control of a browser. A Live View address
  is a bearer capability. A port inside a box serves untrusted web content.
- **Who did what?** Every action must be traceable to a person, in your logs and in CloudTrail.

agentbox answers these once, the same way for every capability and every entrance.

## How it works

```mermaid
flowchart LR
    AS["Your authorization server (OIDC / OAuth 2.0)"] -->|access token| Agent["Any agent or SDK"]
    Agent --> Entry["MCP · HTTP · A2A · WebSocket"]
    subgraph agentbox
        Entry --> Check["verify token → owner key → scope → Cedar policy"]
        Check --> Tools["box · browser · search · toolset · agent"]
        Check --- State[("Redis: records, quota, tickets, leases")]
        Tools --> Relay["re-sign with KMS"]
        Check --> Audit["audit log"]
    end
    Relay -->|token for sts.amazonaws.com| STS["AWS STS"]
    STS -->|tagged session + source identity| Tools
    Tools -->|SigV4| IAM["Code Interpreter · Browser · Web Search · Runtime v2"]
    Relay -->|token for that hop only| JWT["Gateway · Harness · Runtime v2 (JWT)"]
```

1. **Identity is a JWT and nothing else.** Every request carries one access token from your
   authorization server. No API, tool schema or message has a `user_id`, `org_id` or `tenant`
   field, so a prompt-injected agent has nothing to change. agentbox is a pure resource server:
   it has no login, no user store and no token endpoint.
2. **Claims are mapped by configuration.** One block per issuer says which claims are the tenant
   boundary, the owner, the policy tags, the AWS session tags and the quota key. Supporting a
   new attribute ("cost centre") is a line of configuration, not a code change.
3. **Scopes cap, Cedar decides.** A token's `scope` is the upper bound of a call;
   [Cedar](https://www.cedarpolicy.com/) policies decide within it. Default deny, `forbid` wins.
4. **Every resource has an owner key.** It is a digest of issuer, tenant, principal kind, subject
   and acting agent. A box or browser of someone else is `404`, indistinguishable from one that
   does not exist.
5. **The inbound token is never forwarded.** Each downstream hop gets a short-lived token
   re-signed in KMS for that hop only. AWS sees who is calling: a role session with session tags
   and a source identity (CloudTrail), or a JWT the Gateway or Harness verifies itself.
6. **Dangerous addresses stay inside.** CDP goes through agentbox's WebSocket proxy; the AWS
   address is never handed out. A Live View address is only ever given to a signed-in human on
   the view page, never to a model. Ports inside a box are served from a separate sandbox domain.

The full design, with the reasoning behind each decision, is in
[`docs/architecture.zh.md`](docs/architecture.zh.md) (Chinese).

## Repository layout

| Path | What it is |
|---|---|
| [`protos/`](protos/agentbox/v1) | `agentbox.v1`: the public API. The source of truth |
| [`backend/`](backend) | The agentbox service (Go) |
| `backend/internal/core` | The contracts everything is written against: principal, authorizer, store, relay, errors |
| `backend/internal/identity` | Token verification and claim mapping |
| `backend/internal/authz`, `audit` | Scope table, Cedar engine, audit log |
| `backend/internal/relay`, `awscreds` | KMS re-signing, public keys, per-principal AWS sessions |
| `backend/internal/state` | Shared state: Redis (Lua, atomic) or process memory |
| `backend/internal/tools/box` | Boxes: lifecycle, quota, reaper; `codeinterpreter/` and `runtime/` backends |
| `backend/internal/tools/browser` | Browsers: CDP proxy, tickets, Live View, human takeover |
| `backend/internal/tools/search` | Web search |
| `backend/internal/tools/toolset` | Proxy to AgentCore Gateway |
| `backend/internal/tools/agent` | Managed agents on AgentCore Harness |
| `backend/internal/entry` | Entrances: `mcp/`, `a2a/`, `ports/`, `e2b/` |
| [`viewer/`](viewer) | The view page: a separate small app where a signed-in user confirms and watches a browser |
| [`playground/`](playground) | A demo app: chat with a Claude Agent SDK agent that works through agentbox on your behalf. Every capability is a Box: Code Interpreter, Search, Browser, Tool, Sub Agent, Custom Docker Image (a Linux desktop), and all together |
| [`images/base/`](images/base) | Base image and `boxd` daemon for custom Runtime v2 environments |
| [`images/desktop/`](images/desktop) | Example custom environment: a Linux desktop built the way E2B Desktop is built (Xvfb, Xfce, x11vnc, noVNC), driven with the `sanddesk` command and watched through a box port |
| [`sdk/`](sdk) | Thin clients: Go, Python, TypeScript |
| [`examples/`](examples) | MCP client configuration, quickstarts, Cedar policies |
| [`charts/`](charts) | Helm chart |
| [`deploy/`](deploy) | CloudFormation for the KMS key, the OIDC provider and the IAM roles |
| [`docs/`](docs) | Design documents; [`reference/`](reference) holds the research behind them |

## Quick start (local)

You need Go 1.27, AWS credentials that can use AgentCore Code Interpreter, and an OIDC
authorization server that issues JWT access tokens.

```bash
cd backend
# 1. Point the example at your authorization server: issuers[0].issuer, .discovery, .audience,
#    and the claim mapping. The example policy lets every caller use the "code" environment.
$EDITOR configs/agentbox.yaml
# 2. Run. The example uses a development signing key and the process's own AWS credentials
#    (credential_mode: ambient). Never use those two settings in a deployment.
go run ./cmd/server
```

Then, with an access token whose audience is `http://localhost:8080` and whose scope contains
`box:use`:

```bash
export AGENTBOX_TOKEN=...
curl -s -H "Authorization: Bearer $AGENTBOX_TOKEN" -H 'Content-Type: application/json' \
  -d '{"environment":"code","name":"demo"}' http://localhost:8080/v1/boxes
```

To connect an agent, add agentbox as a remote MCP server:
[`examples/mcp/`](examples/mcp) has the configuration for Claude Code and Codex and a raw `curl`
walk-through. [`examples/python/quickstart.py`](examples/python/quickstart.py),
[`examples/typescript/quickstart.ts`](examples/typescript/quickstart.ts) and
[`examples/go/quickstart`](examples/go/quickstart) do the same through the SDKs.

## Using it

### MCP tools

`POST /mcp` lists and calls the tools the token's scopes and your policies allow.
`POST /mcp/boxes/{box_id}` is the same server bound to one box, so a model cannot pick the wrong
one. `POST /mcp/toolsets/{name}` forwards to an AgentCore Gateway.

| Tool | Scope |
|---|---|
| `box_create`, `box_stop`, `box_execute_code`, `box_execute_command`, `box_write_files`, `box_read_files`, `box_list_files`, `box_remove_files` | `box:use` |
| `desktop_screenshot`, `desktop_click`, `desktop_move_mouse`, `desktop_scroll`, `desktop_drag`, `desktop_write`, `desktop_press`, `desktop_launch`, `desktop_open`, `desktop_wait`, `desktop_screen_size`, `desktop_cursor_position` (only for boxes of an environment with `runtime.desktop: true`, such as [`images/desktop`](images/desktop)) | `box:use` |
| `browser_start`, `browser_stop` | `browser:use` |
| `browser_connect` (the CDP proxy address, without a credential) | `browser:cdp` |
| `browser_live_view` (a link to the view page, for a human) | `browser:view` |
| `web_search` | `search:use` |
| `agent_list`, `agent_invoke`, `agent_end` (ends a conversation with a managed agent) | `agent:use` |

The server is stateless. It accepts MCP protocol version `2026-07-28` by default; add older
versions under `server.mcp.protocol_versions` for clients that need them.

### HTTP API

`agentbox.v1` ([`protos/agentbox/v1`](protos/agentbox/v1)) is served as Connect and gRPC-Web on
`:8080`, native gRPC on `:8081`, and REST under `/v1/` (for example `POST /v1/boxes`,
`POST /v1/boxes/{box_id}:executeCode`, `POST /v1/search`).

### Other entrances

| Entrance | Address |
|---|---|
| A2A | `/a2a/agents/{name}` (agent card, `message/send`, `message/stream`, `tasks/get`) |
| CDP proxy | `wss://<host>/v1/browsers/{browser_id}/cdp` |
| Interactive shell, command with stdin | `agentbox.v1.BoxService/Shell` and `/ExecuteCommandStream`: bidirectional calls over gRPC or Connect over WebSocket (`wss://<host>/agentbox.v1.BoxService/Shell`, subprotocol `connectrpc.1+json` or `+proto`, the token in the first message). Runtime v2 with `boxd` |
| Port inside a box | `https://<port>-<box id>.<sandbox domain>` |
| View page | `https://<viewer host>/view/{ref}` |
| Protected resource metadata (RFC 9728) | `/.well-known/oauth-protected-resource` |

### Errors

| Situation | Result |
|---|---|
| No token, or a token that does not verify | `401`, with the address of the protected resource metadata |
| Missing scope, or denied by policy | `403` |
| Not found, or owned by another principal | `404` |
| Same name with other parameters | `409` |
| Over quota | `429` with a retry hint |
| State store unavailable, or a creation whose result is not known yet | `503` |
| E2B call outside the declared subset | `501` |

## Configuration

Two files, both in [`backend/configs`](backend/configs):

- `config.yaml`: listeners, timeouts and the Redis DSN.
- `agentbox.yaml`: everything an administrator decides. Unknown keys are an error, so a typo
  cannot silently switch a restriction off. Every key is documented in
  [`backend/internal/config`](backend/internal/config).

| Section | What it holds |
|---|---|
| `server` | Public URL, sandbox domain, view page URL, internal (mutual TLS) listener, MCP versions |
| `issuers` | Trusted authorization servers and how their claims map to tenant, owner, tags and quota |
| `policy` | Cedar policy files ([`configs/policies`](backend/configs/policies), [`examples/policies`](examples/policies)) |
| `relay`, `aws` | KMS signing key, region, the data plane and maintenance roles |
| `environments` | Named boxes and browsers: backend, AgentCore resource, lifetimes. A request picks one by name and can set nothing else (one exception, off by default: a signed workspace grant, [`docs/usage.md`](docs/usage.md#a-shared-workspace)) |
| `search`, `toolsets`, `agents` | Domain lists, AgentCore Gateways, AgentCore Harnesses |
| `quotas` | Concurrent boxes and browsers, search and agent rates, per quota key |
| `e2b` | The E2B compatibility layer. Off by default |

## Deploying on AWS

agentbox runs on Amazon EKS with a Redis-compatible store (for example ElastiCache, with
persistence on and `maxmemory-policy noeviction`).

1. Create the AWS resources with [`deploy/cloudformation/agentbox.yaml`](deploy/cloudformation/agentbox.yaml):
   the KMS signing key, the IAM OIDC provider for the relay issuer, the data plane role, the
   maintenance role and the pod role. The pod role can only sign with KMS; it cannot call
   AgentCore, so a code path that forgets to carry the caller's identity fails.
2. Install the chart in [`charts/`](charts) with the stack's outputs.

The order matters, because IAM must be able to read agentbox's public keys before it trusts
them. [`deploy/README.md`](deploy/README.md) has the steps, the parameters and the values.

## Verification status

Design facts about AgentCore were checked against the AWS documentation saved in
[`reference/sources`](reference/sources) and against the AWS SDK for Go. What was run, as of
2026-12-17 (us-west-2):

| Area | Unit tests | Against real AWS |
|---|---|---|
| Token verification, claim mapping, owner keys | Yes | Yes, with user and delegated tokens of a real authorization server |
| Cedar policy, scopes, audit | Yes | n/a |
| State store | Yes, including a real Redis 7 | Yes (two replicas: ten concurrent creates of one name gave one session) |
| `code` box: named create, retry, quota, stop, isolation, MCP, REST | Yes | Yes |
| KMS re-signing, STS web identity with session tags and source identity | Yes | Yes, confirmed in CloudTrail |
| Runtime v2 boxes, `boxd`, shell and port proxies | Yes | Yes |
| `BoxService.Shell` and `ExecuteCommandStream` over Connect WebSocket (2026-12-17) | Yes, and end to end through the real server into a local `boxd`, with the Go client and the three SDKs | No: not deployed, the Gateway route for the handshakes and a real Runtime v2 are untested |
| `ExecuteCode` in a custom environment: one Python session per box kept by `boxd` 0.8.0 (`runtime.code`), the data variant of `images/base` (2026-12-18) | Yes, and end to end through the real server into a local `boxd` with a real Python: state across calls, the last expression, stderr, exceptions, `sys.exit`, the time limit, the 8 MiB output cap, `clear_context`, no file left behind, the refusals, the MCP tool | Partly: on a test runtime with the server run locally against it (state, exception, time limit, pandas and a matplotlib chart read back as a file; first import 1.8 to 3.7 s with the warmup hook). Not deployed: the live `tools` runtime and the Helm release are unchanged, and a box with a mounted workspace was not run |
| Desktop image (`images/desktop`): `sanddesk`, the stream through a box port, the `desktop_*` MCP tools | Yes | Yes; the stream page in a headless browser against a local container only |
| A box with an Amazon EFS access point mounted at `/workspace` (`boxd-init`, boxd 0.6.0; the flush before a stop, 0.7.0): the image side | Yes, and the privilege drop as root in a container | Yes on test runtimes (2026-12-18): the mount on the tools and the desktop image, files both ways with a pod in the cluster, the box user's attempts to leave its access point, credentials over time; the initialisation was sent by a test program, not by agentbox ([`images/base/README.md`](images/base/README.md#a-mounted-workspace)) |
| A shared workspace through agentbox: the signed grant of `CreateBox`, credentials for one access point and their replacement, flush before stop | Yes: every refusal, the binding to the access token, replay, the name retry, the refresh schedule, the stopping state machine across a restart, logs without secrets | Yes on two test runtimes (2026-12-18), an in-process server with `ambient` credentials: mount, two projects kept apart, the refusals, credentials replaced twice in 20 minutes, a box stopped mid-write lost nothing it had handed to the kernel (flush 35 s for 1.3 GiB outstanding). Deployed to one cluster with the caller product's grants still off: there, only boxes without a grant and the refusals were checked; not run in `web_identity` mode or with two replicas ([`docs/architecture.zh.md` §12 item 26](docs/architecture.zh.md)) |
| Browser, CDP proxy, Live View over DCV, human takeover, profiles | Yes | Yes |
| Lifecycle: the reaper stopping idle boxes and browsers | Yes | Yes: an idle Code Interpreter session and an idle browser session were stopped, the quota released, both `TERMINATED` in AWS |
| View page heartbeat, control returned when the page is gone | Yes | Yes; a hidden tab was simulated by a script, not a real background tab |
| Web search | Yes | Yes |
| Toolsets (Gateway + Policy), managed agents (Harness), A2A | Yes | Yes, A2A with the official `a2a-sdk` client |
| Ending a Harness conversation stops the downstream session | Yes | Yes: the stop succeeded and the handle answered 404 afterwards; the session was not listed on the AWS side |
| View page | Yes | Yes, in a real browser |
| E2B subset, control and data plane | Yes | Yes, with the unmodified E2B SDK 2.68.0 (Python and JS) |
| E2B Desktop SDK against the desktop image | n/a | Yes with image 0.1.8 (boxd 0.5.0), Python `e2b-desktop` 2.7.3 and JavaScript `@e2b/desktop` 2.5.1, through a local server and a real runtime; not through the deployment, where the E2B entrance is off. Not working: the address of the default stream port 6080, `dpi`. Every method is in [`docs/e2b-compat-evaluation.zh.md` §8.2](docs/e2b-compat-evaluation.zh.md) |
| Demo app (Claude Agent SDK on Bedrock) | Yes | Yes, six of the seven scenarios in a real browser. Scenario 6 was rewritten for the desktop image (2026-12-17) and has not been run since, nor has "Open the desktop" |
| Helm chart, CloudFormation | Lint, render | Installed; stack created |

Not exercised: a replica killed between an AWS success and the write to Redis, Redis failover,
the longest CDP connection, a Live View address expiring while connected, relay key rotation,
`revoke-subject`, access with a real workload (WAG-obtained) token, VPC network mode, x86-64
images, and `golangci-lint`.

The open assumptions, each with what was measured and what is still untested, are in
[`docs/architecture.zh.md` §12](docs/architecture.zh.md); where the implementation differs from
the design, and the known gaps, are in §14 of the same document.

## Development

```bash
make -C protos                      # regenerate Go stubs after editing protos/ (needs buf)
cd backend && go build ./... && go vet ./... && go test -race ./...
AGENTBOX_LIVE=1 AWS_REGION=us-west-2 go test ./internal/app/   # end to end, creates a real box
```

[`CONTRIBUTING.md`](CONTRIBUTING.md) has the commands for every component.
[`AGENTS.md`](AGENTS.md) has the design invariants that a change must not break.

## Security

agentbox is security-sensitive by nature: it runs untrusted code and hands out control of
browsers. Read [`docs/architecture.zh.md` §8](docs/architecture.zh.md) before exposing it, and
please report vulnerabilities privately as described in [`CONTRIBUTING.md`](CONTRIBUTING.md).

## License

Apache License 2.0; see [`LICENSE`](LICENSE) and [`NOTICE`](NOTICE).

`images/base/spec/envd` contains interface definitions from the
[E2B](https://github.com/e2b-dev/infra) project (Apache License 2.0). `reference/sources/`
holds third-party pages saved as research material; they remain under their own terms.

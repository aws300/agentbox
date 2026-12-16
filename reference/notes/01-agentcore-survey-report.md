# AgentCore survey report (first round, 2026-12-15)

This is the report returned by the first background research run, kept as written. It was the
starting point for everything else in this directory.

**Corrections found later (read these first):**

- "No public port exposure or preview URLs on Runtime sessions" is wrong. Runtime has **session
  endpoints** (`allowedPorts`, an authenticated HTTPS URL per session). Found on 2026-12-16; see
  `../sources/aws-agentcore-devguide/runtime-session-endpoints.md`.
- Runtime v2 hardware: the default is 2 vCPU / 8 GB per session; 8 vCPU / 32 GB needs a resource
  configuration (`bedrock-agentcore-limits.md`).
- Harness does not speak A2A; A2A is a Runtime protocol (`harness-vs-runtime.md`, `runtime-a2a.md`).
- Strands Box: the Gateway integration is not in Strands' AgentCore deployment guide, but its
  network-and-credentials guide documents an egress backend that forwards to an AgentCore Gateway
  with SigV4 (see `02-agentcore-components.zh.md` §8).
- Web Search is a first-class AgentCore API (`InvokeWebSearch`), not only an MCP tool.

---

**Bottom line:** AWS has no product called "AgentCore Sandbox". The closest thing to e2b is
**AgentCore Runtime**: one microVM per session, your own container image, a shell API, a persistent
filesystem and stop/resume. Code Interpreter is still a fixed AWS-managed image with no custom images.

## 1. AgentCore Code Interpreter (confirmed)

**API.**

- **Control plane:** `CreateCodeInterpreter` / `Get` / `List` / `DeleteCodeInterpreter`.
  - Create takes `name`, `executionRoleArn`, `networkConfiguration.networkMode` =
    `PUBLIC | SANDBOX | VPC` (VPC needs `vpcConfig` with subnets, security groups and
    `requireServiceS3Endpoint`), `certificates` (up to 200 custom root CAs),
    `filesystemConfigurations` (up to 10) and `tags`.
  - **There is no container image or package parameter.**
    https://docs.aws.amazon.com/bedrock-agentcore-control/latest/APIReference/API_CreateCodeInterpreter.html
- **Identifiers:** the ID pattern is `aws.codeinterpreter.v1 | <name>-<10 chars>`. The ARN is
  `...:code-interpreter(-custom)/...`, and the AWS-managed default lives in the `aws` account.
- **Data plane:** `StartCodeInterpreterSession` takes `name`, `sessionTimeoutSeconds` (default 900,
  max 28,800 = 8 h), `certificates`, `filesystemConfigurations` and `clientToken`. The others are
  `GetCodeInterpreterSession`, `ListCodeInterpreterSessions` and `StopCodeInterpreterSession`.
- **`InvokeCodeInterpreter`:** `POST /code-interpreters/{id}/tools/invoke`, with the session ID in
  the `x-amzn-code-interpreter-session-id` header.
  - Valid `name` values are exactly `executeCode | executeCommand | readFiles | listFiles |
    removeFiles | writeFiles | startCommandExecution | getTask | stopTask`.
  - Arguments: `code`, `language`, `runtime`, `clearContext`, `command`, `content[]` (text/blob +
    path), `path`, `paths`, `directoryPath`, `taskId`.
  - The result is a **stream** with MCP-style `content[]` and `isError`. `structuredContent` holds
    `stdout`, `stderr`, `exitCode`, `executionTime`, `taskId` and `taskStatus`.
  - The async pair is `startCommandExecution` → `getTask` / `stopTask`.

**Languages.** Python (`python`), JavaScript and TypeScript (`nodejs` or `deno`). nodejs runs CJS
for JavaScript and ESM for TypeScript. Shell and AWS CLI commands also work.

**Isolation and lifecycle.**

- Each session is a dedicated microVM that is wiped when it ends; files persist only for the
  session's life.
- Session data has a 30-day TTL.
- Several sessions can run per interpreter.

**Limits.**

| Limit | Value |
| --- | --- |
| Hardware per session | 2 vCPU / 8 GB, fixed |
| Disk | 10 GB |
| Synchronous request timeout | 15 min |
| Payload | 100 MB |
| Async command duration | up to 8 h |
| Concurrent sessions per account | 1000 (adjustable) |
| InvokeCodeInterpreter / StartCodeInterpreterSession rate | 30 TPS each |
| Create / Delete rate | 5 TPS |
| Inline upload | up to 100 MB |
| Upload to S3 via terminal commands | up to 5 GB |

**Storage and S3.**

- **New in 2026:** `filesystemConfigurations` mounts your own S3 Files or EFS access points (NFS
  over TLS on port 2049). This requires VPC mode. Code Interpreter has **no managed session
  storage**, unlike Runtime.
- S3 access otherwise works through the execution role from inside the sandbox.

**Preinstalled libraries.** A large Python set (pandas, polars, numpy, scipy, matplotlib, plotly,
scikit-learn, torch, xgboost, spacy, openai and more) plus Node.js libraries.

**Pricing.** $0.0895 per vCPU-hour and $0.00945 per GB-hour, billed on active use (same as Browser).
https://aws.amazon.com/bedrock/agentcore/pricing/

**Regions.** "Built-in Tools" shows Yes for all 24 regions in the table, including China
(Beijing/Ningxia) and GovCloud US-West.

## 2. General-purpose sandbox options

**AgentCore Runtime v2 ("next generation"), launched before re:Invent (confirmed).**
https://aws.amazon.com/blogs/machine-learning/run-agents-securely-and-efficiently-with-the-next-generation-agentcore-runtime/

- Each session runs in a Firecracker microVM.
- Starts in under 2 s, regardless of image size or concurrency.
- Up to 8 vCPU / 32 GB per session and **container images up to 10 GB** (you bring the image).
- Sessions are restored from a **service-taken snapshot** of the initialized agent, and idle
  sessions scale to zero.
- x86_64 is now supported alongside ARM64, and a build warmup hook is available.
  https://aws.amazon.com/about-aws/whats-new/2026/11/agentcore-runtime-x86-support/
- Pricing (ARM): $0.1276 per vCPU-hour and $0.0169 per GB-hour, with lower committed-baseline
  rates. x86 costs more.

**Shell API on Runtime sessions (confirmed).**

- `InvokeAgentRuntimeCommand` runs a one-shot command over HTTP/2.
  - It streams `contentStart`, `contentDelta` (stdout/stderr) and `contentStop` (exitCode, plus
    status `COMPLETED` or `TIMED_OUT`).
  - Timeout is 1–3600 s. It shares the container and filesystem with `InvokeAgentRuntime`. Agents
    created before 2026-03-17 must be redeployed to use it.
- `InvokeAgentRuntimeCommandShell` opens an **interactive PTY over WebSocket**. Shell state
  persists, you can reconnect with `shellId`, and a connection lasts at most 1 h.
- The base microVM has no git, npm or language runtimes; your image must supply them.
- The CLI equivalent is `agentcore runtime exec`.

**Session lifecycle and persistence (confirmed).**

- States are Active, Idle and Stopped. Stops happen after 15 min idle by default, at the 8 h max
  lifetime, or via `StopRuntimeSession`.
- The next invoke with the same `runtimeSessionId` resumes on new compute.
- **Managed session storage (Preview):**
  - It is a per-session directory, for example `/mnt/workspace`, that survives stop/resume.
  - It holds up to 1 GB and expires after 14 days without an invoke.
  - It resets when the agent version is updated.
- Runtime can also mount S3 Files, EFS, or an S3 bucket via Mountpoint (including a
  `{runtimeSessionId}` prefix), up to 5 configurations.
- On V2, sessions are pinned to a user through the `X-Amzn-Bedrock-AgentCore-Runtime-User-Id` header.
- In practice this gives you **filesystem-level pause/resume**. Memory and process snapshots are
  not exposed to users.

**Runtime "Instances" compute type (confirmed).**

- Managed EC2 instances in your own account, provisioned through a capacity provider
  (`CreateCapacityProvider`).
- Sessions last up to 14 days, GPU types are available, and EBS volumes persist across stop/resume.
- The docs also list privilege mode and nested virtualization.

**Strands Box on AgentCore Runtime (re:Invent 2026, confirmed).**
https://aws.amazon.com/about-aws/whats-new/2026/12/agentcore-runtime-strands-box/ and
https://strandsagents.com/box/

- Strands Box is an open-source sandbox.
- Inside the microVM, it checks every file path, command, HTTP request and MCP tool call against
  policies written in "Dogwood", a policy language.
- Egress goes through AgentCore Gateway, which injects credentials, and decisions are logged to
  CloudWatch.
- It runs Claude Code, Codex and Kiro CLI.

**AgentCore harness (confirmed; there is an `InvokeHarness` API and a Go SDK op).**

- A config-driven managed agent loop backed by Runtime: a microVM per session with its own
  filesystem and shell.
- It uses the built-in Code Interpreter and Browser, plus Gateway and MCP tools, and lets you bring
  your own container.
- Model providers: Bedrock, OpenAI, Gemini and LiteLLM. The 2026-11 connections preview adds a
  connector catalog.

**Other re:Invent items.**
https://aws.amazon.com/blogs/machine-learning/reinvent-2026-recap-control-ai-costs-and-govern-agent-fleets-with-amazon-bedrock-agentcore-and-strands/

- Claude Managed Agents for Amazon Bedrock (preview).
- Bedrock Managed Agents for OpenAI (preview).
- Cost visibility per agent and per session.
- S3 Files mounts from outside a VPC.

**Not found or uncertain (as of this report).**

- No custom images for Code Interpreter.
- No product named "AgentCore Sandbox".
- No public port exposure or preview URLs on Runtime sessions. *(Wrong: see the corrections above.)*
- No user-driven memory snapshots or forks.
- "Lambda MicroVMs" appears in customer quotes and the S3 Files note, but was not verified as a
  standalone product.
- The blog says per-session storage scoping through session-labeled credentials was planned "by
  re:Invent"; not confirmed as shipped.

## 3. Integrations

- **bedrock-agentcore Python SDK (PyPI 1.30.0).**
  `bedrock_agentcore.tools.code_interpreter_client.CodeInterpreter` and `code_session()`.
  - Default identifier `aws.codeinterpreter.v1`, timeout 900.
  - Methods: `create/get/list/delete_code_interpreter`, `start`, `stop`, `invoke(method, params)`,
    `execute_code`, `execute_command`, `upload_file(s)`, `download_file(s)`, `install_packages`,
    `clear_context`.
- **Strands (`strands-agents-tools` 0.9.0).**
  `strands_tools.code_interpreter.AgentCoreCodeInterpreter(region, identifier, session_name,
  auto_create, persist_sessions)`.
  - Actions: `initSession`, `listLocalSessions`, `executeCode`, `executeCommand`, `readFiles`,
    `listFiles`, `removeFiles`, `writeFiles`.
  - **It does not wrap `startCommandExecution` / `getTask` / `stopTask`.**
  - The session map is cached per process only.
- **TypeScript SDK (npm `bedrock-agentcore` 0.6.0).** Has a code-interpreter client plus Strands-TS
  and Vercel AI SDK tools.
- **Go.** `aws-sdk-go-v2/service/bedrockagentcore` has `StartCodeInterpreterSession`,
  `InvokeCodeInterpreter`, `Stop`, `Get`, `List`, `InvokeAgentRuntimeCommand` and `InvokeHarness`.
  **No `InvokeAgentRuntimeCommandShell` op** was seen; it is WebSocket-based. There is no
  higher-level Go helper.
- **LangChain.** `langchain-aws[tools]` provides a BaseTool. The new
  `langchain-agentcore-codeinterpreter` provides `AgentCoreSandbox` for the Deep Agents
  `SandboxBackendProtocol`.
- **Microsoft Agent Framework.** The repo has only `agent_framework_bedrock` (chat and embedding
  clients). **No AgentCore Code Interpreter integration.**
- **MCP.** `awslabs/mcp` `amazon-bedrock-agentcore-mcp-server` has 123 tools. Ten are Code
  Interpreter tools. It can be filtered with `AGENTCORE_ENABLE_TOOLS`. It also includes a
  `web_search` tool (`aws:tool/web-search.v1`).
- **Gateway.** Target categories are MCP, HTTP (Lambda, OpenAPI, Smithy) and Inference. **There is
  no native Code Interpreter target type.**

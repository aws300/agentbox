# E2B protocol adoption: evidence report (2026-12-16)

This is the report returned by the second background research run, kept as written. The pages it
quotes are in `../sources/e2b-ecosystem/` under abbreviated names (`tc_` Tencent Cloud, `cube_`
CubeSandbox, `ali_` Alibaba Cloud, `kruise_` OpenKruise Agents, `os_` OpenSandbox, `volc_`
Volcengine, `hw_` Huawei Cloud, `oai_` OpenAI Agents SDK, `lc_` LangChain, `smol_` smolagents,
`rl_` awslabs/agentcore-rl-toolkit). The conclusions drawn from it are in
`../../docs/e2b-compat-evaluation.zh.md`.

## A. Third-party sandboxes claiming E2B compatibility

- **Tencent Cloud AGS**: official `e2b-code-interpreter` with `E2B_DOMAIN` + `E2B_API_KEY`.
  Exclusions are not listed on the pages read. "E2B_DOMAIN 填写 AGS 提供的 E2B 兼容 endpoint
  域名即可" — https://cloud.tencent.com/document/product/1814/132253
- **Tencent CubeSandbox** (Apache-2.0, 13.6k stars): official SDK via `E2B_API_URL`, with a
  method-by-method matrix tested on SDK 1.0.0–2.62.0. Gaps: template build ("Not wire-compatible"),
  `get_metrics`, `/volumecontent`, filesystem-only pause, MCP token. "changing one environment
  variable — zero client code changes" — https://github.com/TencentCloud/CubeSandbox (matrix:
  `docs/.vitepress/theme/E2BCompatibilityPage.vue`)
- **Alibaba Function Compute cloud sandbox / Agent Sandbox Flash Edition**: the E2B SDK is the only
  data-plane SDK (`E2B_API_KEY`, `E2B_API_URL`, `E2B_DOMAIN`; e2b 2.51.0). Pause, pty, code
  interpreter, `getHost` and `updateNetwork` are covered. Not covered: Volume API,
  `POST /v3/templates`, template tags, BYOC, managed MCP gateway. "未提供独立的数据面 SDK" —
  https://www.alibabacloud.com/help/zh/functioncompute/e2b-sdk-integration-parameter-description ;
  limits: https://www.alibabacloud.com/help/en/agent-sandbox/e2b-sdk-compatible-api-list
- **Alibaba ACS Agent Sandbox / OpenKruise Agents**: ACS is built on OpenKruise. Three modes:
  `E2B_DOMAIN` (wildcard DNS + TLS), a `patch_e2b()` path-routing shim, or
  `E2B_API_URL`/`E2B_SANDBOX_URL`. In the last mode `run_code` and code contexts do not work.
  "Agent Sandbox 基于 OpenKruise Agents 实现 E2B 协议兼容" —
  https://help.aliyun.com/zh/cs/user-guide/connect-to-agent-sandbox-using-the-e2b-sdk ;
  https://openkruise.io/kruiseagents/user-manuals/e2b-client
- **alibaba/OpenSandbox** (now opensandbox-group): own API; E2B is only a proposed shim. "This
  scaffold makes no SDK compatibility commitment." —
  https://github.com/alibaba/OpenSandbox/blob/main/components/e2b-shim/README.md
- **Volcengine** (Ark, veFaaS; also VKE and AgentKit per search snippets): Ark uses
  `E2B_DOMAIN=e2b.ark.cn-beijing.volces.com`. Everything outside its list returns 501:
  code-interpreter package, PTY, template build, volumes, fork, MCP. Pause keeps disk only;
  `get_host` works only for port 49983. "仅支持以下能力，其他 E2B 能力调用会返回 501" —
  https://docs.volcengine.com/docs/ark/e2b-compatibility . veFaaS: "动态注入 Envd 运行时" —
  https://docs.volcengine.com/docs/vefaas/e2b-compatibility-instructions
- **Huawei Cloud AgentSphere**: official SDK (e2b 2.42.0 in its sample) via `E2B_API_URL` +
  `E2B_SANDBOX_URL`. Exclusions not found. "仅需修改环境变量即可无缝切换" —
  https://support.huaweicloud.com/sdkreference-agentsphere/agentsphere_05_0001.html
- **PPIO**: `E2B_DOMAIN=sandbox.ppio.cn` with `E2B_VALIDATE_API_KEY=false`, specific SDK versions
  only; it recommends its own SDK. "目前兼容的模块包括 Sandbox 和 Template" —
  https://ppio.com/docs/sandbox/e2b-compatible
- **Novita AI**: current cloud docs use its own `novita-sandbox` SDK; no `E2B_DOMAIN` instruction
  found. Its blog says drop-in is "Not by assumption." Local NovitaBox: "point `E2B_API_URL` to your
  NovitaBox instance" — https://github.com/novitalabs/NovitaBox
- **kubernetes-sigs/agent-sandbox**: not found. It is a CRD API; no "e2b" in the README or any repo
  path.
- **Daytona, Modal, Cloudflare Sandbox, Vercel Sandbox, Runloop, Northflank**: not found. The
  Daytona, Modal, Cloudflare and Runloop doc dumps and Vercel's sandbox page have zero E2B
  references.
- **Blaxel**: code rewriting only. "migrate sandbox code from Daytona, E2B and Modal" —
  https://docs.blaxel.ai/llms-full.txt
- **Long tail**: GitHub search "e2b compatible" returns 44 repos, including self-hosted clones
  (Dormice at 1.9k stars, vibemon, kuasar-sandbox/orchestrator) —
  https://api.github.com/search/repositories?q=e2b+compatible

## B. Agent frameworks

- **OpenAI Agents SDK**: own client interface with hosted clients Blaxel, Cloudflare, Databricks,
  Daytona, E2B, Modal, Vercel. `E2BSandboxClient` wraps the official `e2b` package and has no domain
  option, so redirecting goes through SDK env vars. "`E2BSandboxClient` | `openai-agents[e2b]`" —
  https://github.com/openai/openai-agents-python/blob/main/docs/sandbox/clients.md . CubeSandbox
  documents the redirect: "Connect `E2BSandboxClient` to CubeSandbox" —
  https://github.com/TencentCloud/CubeSandbox/blob/master/docs/guide/tutorials/examples.md
- **LangChain Deep Agents**: own backend protocol; packages for LangSmith, AgentCore, Databricks,
  Daytona, E2B, Modal, OpenShell, Runloop, Vercel. The E2B backend takes a Sandbox you create, so
  any domain works. "backend = E2BSandbox(sandbox=e2b_sandbox)" —
  https://docs.langchain.com/oss/python/deepagents/sandboxes
- **smolagents**: built in (also blaxel, modal, docker); kwargs pass through to `Sandbox.create`.
  "simply add `executor_type="e2b"`" —
  https://github.com/huggingface/smolagents/blob/main/docs/source/en/tutorials/secure_code_execution.md
- **CrewAI**: built-in tools with explicit domain. "`domain: str | None` — Falls back to the
  `E2B_DOMAIN` environment variable." —
  https://github.com/crewAIInc/crewAI/blob/main/docs/edge/en/tools/ai-ml/e2bsandboxtools.mdx
- **Dify**: E2B is offered as a Marketplace plugin (dify-sandbox is Dify's own separate sandbox
  project). "If you have a custom E2B domain, enter it here." —
  https://github.com/langgenius/dify-official-plugins/blob/main/tools/e2b/provider/e2b.yaml
- **AutoGen**: no E2B; executors are azure, docker, docker_jupyter, jupyter, local —
  https://github.com/microsoft/autogen/tree/main/python/packages/autogen-ext/src/autogen_ext/code_executors
- **Microsoft Agent Framework**: not found; no "e2b" path in the repo (it has a Hyperlight
  `SandboxExecutor`) — https://github.com/microsoft/agent-framework
- **Strands Agents**: own interface, no E2B backend. "two built-in Sandbox backends: DockerSandbox
  … and SshSandbox" — https://strandsagents.com/docs/user-guide/sdk/sandbox/available-sandboxes/
- **Claude Agent SDK / Claude Code**: no E2B integration; the agent runs inside a container you
  provision. "sandbox-runtime enforces filesystem and network restrictions at the OS level" —
  https://docs.claude.com/en/api/agent-sdk/secure-deployment
- **Codex CLI**: OS sandbox. "sandboxing works out of the box using the built-in Seatbelt
  framework" — https://developers.openai.com/codex/sandboxing
- **xAI Grok Build**: OS sandbox. "OS-level kernel primitives (Landlock on Linux, Seatbelt on
  macOS)" —
  https://github.com/xai-org/grok-build/blob/main/crates/codegen/xai-grok-pager/docs/user-guide/18-sandbox.md
- E2B ships templates for Claude Code, Codex and Grok Build — https://e2b.dev/integrations

## C. AWS and AgentCore

- **awslabs/agentcore-rl-toolkit** (Apache-2.0, 131 stars) has `AgentCoreE2BProxy`: a client-side
  loopback E2B control plane plus stock envd in the Runtime image. "Run the unmodified E2B SDK
  (Python or JS) against sandboxes on Bedrock AgentCore Runtime." Limits: "Pause and resume, fork,
  snapshots, metrics, network updates, volume mounts and MCP return HTTP 400"; `get_host()` does
  not resolve; no template build. —
  https://github.com/awslabs/agentcore-rl-toolkit/blob/main/examples/sandbox_e2b/README.md
- **Community**: vokako/e2b-agentcore, LiangRay/e2b-agentcore and Kurumella/raitbox are
  import-level shims, not wire-compatible. "The official `e2b` SDK has no provider/plugin
  interface"; "Hard gaps: memory pause/snapshot/fork, port forwarding (`get_host`)" —
  https://github.com/vokako/e2b-agentcore
- **aws-samples/sample-e2b-on-aws** (Apache-2.0) deploys E2B's own backend, reached via
  `E2B_DOMAIN`. "byte-for-byte copy of e2b-dev/infra" —
  https://github.com/aws-samples/sample-e2b-on-aws
- **AWS statement on E2B compatibility**: not found.
- **E2B on AWS**: BYOC is E2B-operated. "available on AWS, Google Cloud and Azure for Enterprise
  customers" — https://docs.e2b.dev/byoc . Marketplace listing: not found.

## D. E2B's current state

- **Lifetime**: 1 hour (Hobby), 24 hours (Pro), custom (Enterprise) of continuous runtime. "a
  paused sandbox is kept indefinitely unless you set a paused retention" —
  https://docs.e2b.dev/billing
- **Pause/resume**: no beta label, and `betaPause()` is struck through in the SDK reference; no
  explicit GA announcement found. "both the sandbox's filesystem and memory state will be saved" —
  https://docs.e2b.dev/sandbox/persistence
- **Auto-pause / auto-resume**: set with `lifecycle` (`onTimeout: "pause"`, `autoResume`), no beta
  label. "a paused sandbox wakes up when activity arrives" —
  https://docs.e2b.dev/sandbox/auto-resume
- **Snapshots and fork**: no beta label. "including both its filesystem and memory state" —
  https://docs.e2b.dev/sandbox/snapshots ; https://docs.e2b.dev/sandbox/fork
- **Volumes**: "Volumes are currently in private beta." — https://docs.e2b.dev/volumes
- **MCP gateway**: "runs inside sandboxes, giving you type-safe access to 200+ MCP tools" —
  https://docs.e2b.dev/mcp-gateway
- **Egress**: on/off switch plus allow/deny lists by IP, CIDR or domain; also a SOCKS5 proxy and
  secret injection. "Domain-based filtering only works for HTTP traffic on port 80 … and TLS
  traffic on port 443" — https://docs.e2b.dev/network/internet-access
- **Secured access**: envd calls need the `X-Access-Token` header. "SDK versions `2.51.0` and above
  ignore the `secure` option" — https://docs.e2b.dev/sandbox/secured-access . Traffic token:
  "Requests without the `e2b-traffic-access-token` header get `403`." —
  https://docs.e2b.dev/network/restrict-public-access
- **Self-hosting**: E2B Embed runs on Docker Compose, Terraform for GCP/AWS/Azure, or Kubernetes.
  "Embed is one machine by design" — https://github.com/e2b-dev/runtime
- **Licence**: Apache-2.0 for e2b-dev/E2B, code-interpreter and runtime (API, orchestrator, envd;
  e2b-dev/infra now redirects there), per the GitHub API.
- **Endpoint-override risk**: "`api_url` and the `E2B_API_URL` environment variable will be removed
  in the next major version" (same for `E2B_SANDBOX_URL`) —
  https://docs.e2b.dev/sdk-reference/python-sdk/v2.68.0/client . CubeSandbox, Huawei, NovitaBox, the
  awslabs proxy and OpenKruise's URL mode depend on these.

## Bottom line

1. In China it is a de-facto standard: Tencent, Alibaba, Volcengine, Huawei and PPIO document "keep
   the official e2b SDK, change domain/key", and Huawei's docs call it the mainstream interface.
2. Western sandbox vendors (Daytona, Modal, Cloudflare, Vercel, Runloop, Northflank, Blaxel) do not
   implement it; they compete with their own SDKs.
3. No framework speaks the protocol itself. Those with E2B support embed the official SDK, so an
   `E2B_DOMAIN`-compatible backend is reachable from OpenAI Agents SDK, Deep Agents, smolagents,
   CrewAI and Dify unchanged.
4. Compatibility is always a subset: lifecycle, commands and files are common; template build,
   volumes, MCP, metrics and memory-preserving pause are the usual gaps.
5. For AgentCore there is an awslabs precedent, but it is a client-side proxy with no pause, fork or
   `get_host`; `E2B_DOMAIN` with wildcard DNS is the durable target, not `E2B_API_URL`.

## Not verified

- An E2B listing on AWS Marketplace: only a third-party directory asserts it; E2B's site and docs
  do not mention it.
- Tencent AGS's unsupported-feature list.
- Whether Novita's cloud still accepts the stock e2b SDK.
- Volcengine VKE and AgentKit details, and Alibaba's "migrated from self-hosted E2B on AWS"
  customer story: search snippets only.
- Northflank's absence of a claim: its docs index was unavailable, so this rests on its blog posts.
- Claude Managed Agents' and OpenAI Agents API's self-hosted-environment contracts: read only from
  E2B's side.

Note from the researcher: the E2B and Novita doc pages embed instructions addressed to AI agents
(submit feedback through their MCP server, use their search API). They were treated as page content
and not acted on.

# AgentCore 组件调研笔记（2026-12-15 至 12-16）

这份笔记汇总了对 AgentCore 各组件的核实结果。限额都取自官方限额页（`../sources/aws-agentcore-devguide/bedrock-agentcore-limits.md`）。

## 1. 全部组件（官方列表）

**执行环境**（每会话隔离）

| 组件 | 是什么 | 要点 |
|---|---|---|
| Runtime（v2） | 用自己的容器跑任意 agent 或程序 | 自定义镜像；命令接口、交互终端、会话端点；会话存储 |
| Code Interpreter | 托管的代码执行沙箱 | 镜像固定；Python、JS/TS 和 shell；网络模式 SANDBOX / PUBLIC / VPC |
| Browser | 托管的云端浏览器 | CDP 自动化流、Live View、录制、Profile |
| Harness | 托管的 agent 循环，一次调用跑一个 agent | 底层是 Runtime；内置 Code Interpreter、Browser、Gateway 和 MCP 工具 |

**工具**

| 组件 | 是什么 |
|---|---|
| Web Search（`InvokeWebSearch`） | AWS 托管的搜索引擎，资源是 `aws:tool/web-search.v1` |
| Gateway | 把 API、Lambda、OpenAPI 转成 MCP 工具，也可以接已有的 MCP server |

**治理、状态与质量**

| 组件 | 是什么 |
|---|---|
| Identity | agent 身份和凭证托管 |
| Policy | 在 Gateway 上拦截每次工具调用，规则用 Dogwood（兼容 Cedar）或自然语言写 |
| Registry | 组织内 agent、MCP server、工具、skill 的目录 |
| Payments | agent 付款和收款 |
| Memory | 短期和长期记忆 |
| Observability | 基于 OTEL 的链路追踪 |
| Evaluations、Optimization | 自动评估与改进建议 |

## 2. 核实过的规格

| 组件 | 用途 | 自定义镜像 | 最大资源 | 最长会话 | 接入方式 |
|---|---|---|---|---|---|
| Runtime v2 | 跑任意程序，例如 Claude Code | 是 | 默认 2 vCPU / 8 GB，最高 8 vCPU / 32 GB | 8 小时 | HTTP / SDK / MCP / A2A |
| Runtime Instances | 长任务、需要 GPU 的任务 | 是 | 看所选 EC2 机型 | 14 天 | HTTP / SDK / MCP / A2A |
| Code Interpreter | 跑 Python、JS 脚本 | 否 | 2 vCPU / 8 GB，10 GB 磁盘 | 8 小时 | HTTP / SDK / MCP |
| Browser | 操作网页 | 否 | 1 vCPU / 4 GB，10 GB 磁盘 | 8 小时 | CDP / SDK / MCP |
| Harness | 托管的 agent 循环 | 是 | 同 Runtime | 8 小时 | HTTP / SDK |
| Web Search | 搜索网页 | 不适用 | 每次最多 25 条结果，10 次/秒 | 不适用 | HTTP / SDK / MCP |
| Gateway | 把 API 转成工具 | 不适用 | 不适用 | 不适用 | MCP |

补充：

- 会话空闲 15 分钟默认停止。Runtime 的空闲时间和最长会话都可以配置，范围 60 到 28800 秒，是 Runtime 级的设置，不是每个会话单独设置。
- Runtime Instances 那行的 A2A 是推断：A2A 指南没有单独提到 Instances。
- Harness 的限额全部沿用 Runtime，本身不单独收费。
- 并发会话：Code Interpreter 和 Browser 每账号默认各 1000 个；Runtime 在 us-east-1 和 us-west-2 是 5000 个，其他区域 2500 个。
- Runtime 的镜像上限：V1 是 2 GB，V2 是 10 GB。新建会话速率 25 次/秒，数据面接口合计 1000 次/秒。
- Runtime 命令接口：单条命令最长 3600 秒。交互终端每次连接最长 1 小时，每个 Runtime 最多同时 10 个。
- Runtime 的流式连接最长 60 分钟，同步请求 15 分钟超时，请求体最大 100 MB。

## 3. Code Interpreter 与 Runtime v2 的分工

Code Interpreter 跑不了复杂程序，原因不是"只能跑简单脚本"，而是**环境不能预先打包**。

| | Code Interpreter | Runtime v2 |
|---|---|---|
| 环境 | AWS 固定镜像 | 自己的镜像，最大 10 GB，ARM64 或 x86 |
| 规格 | 2 vCPU / 8 GB | 最高 8 vCPU / 32 GB |
| 进程模型 | 一次次调用工具 | 容器里跑自己的服务，可以是常驻进程 |
| 工作区 | 会话结束就清 | 会话存储跨停止和恢复保留（预览，1 GB），也可挂 EFS 或 S3 |
| 交互 | `executeCommand` | 命令接口、交互终端、会话端点 |

Code Interpreter 的要点：

- 工具名只有九个：`executeCode`、`executeCommand`、`readFiles`、`listFiles`、`removeFiles`、`writeFiles`、`startCommandExecution`、`getTask`、`stopTask`。
- `CreateCodeInterpreter` 没有镜像参数。可配的只有网络、执行角色、CA 证书和文件系统挂载。
- 默认的 `aws.codeinterpreter.v1` 没有出网（早期的一次内部测试里 DNS 解析不了）。
- 网络设成 PUBLIC 或 VPC 时可以在会话里临时安装依赖，但每个新会话都要重装。
- 挂载 S3 Files 或 EFS 必须用 VPC 模式。

所有者的决定：Runtime v2 用于跑自定义二进制的场景，Code Interpreter 用于跑 Python 和 JS 的场景；不用 Runtime Instances。

## 4. Runtime v2 的补充事实

- 每个会话一个 Firecracker microVM，启动不到 2 秒，空闲时缩到 0。
- 入站认证是 IAM 或 JWT，每个 Runtime 二选一。
- 容器约定：HTTP 协议默认端口 8080，路径 `/invocations` 和 `/ws`；MCP 是 8000 的 `/mcp`；A2A 是 9000。
- **会话端点**：用 `allowedPorts` 声明 1 到 5 项端口或范围（8000 到 12000），每个会话有一个带认证的 HTTPS 地址。详见 `../sources/aws-agentcore-devguide/runtime-session-endpoints.md`。
- 会话存储是预览功能：每会话一个目录，上限 1 GB，14 天不调用就过期，Runtime 版本更新时重置。根文件系统不保留。
- Go SDK 里没有交互终端的操作，它走 WebSocket。
- 2026-03-17 前创建的 Runtime 要重新部署才能用命令接口。

## 5. Browser

- 两种用法：AWS 托管的 `aws.browser.v1`，或自建浏览器资源（可配网络、执行角色、录制）。
- 两条数据流：自动化流（WebSocket 上的 CDP，SigV4 请求头认证）和 Live View（AWS DCV，预签名地址，最长 300 秒）。每个会话各一条。
- Live View 既能看也能操作。`UpdateBrowserStream` 可以暂停和恢复自动化流。
- 录制存到自己的 S3，包含 DOM 变化、操作、控制台日志和网络事件，可在控制台回放。
- 进阶功能：Web Bot Auth、扩展（最多 10 个）、Profile（最大 50 MB）、代理（最多 5 个）、企业策略、自定义根 CA、OS 级操作、文件系统挂载。

## 6. Web Search

- `POST /web-search/web-search.v1/invoke`，权限是 `bedrock-agentcore:InvokeWebSearch`。只认 IAM。
- 参数：`searchQuery`（最长 200 字符）、`maxResults`（1 到 25）、`filters.domainFilter`、`filters.publishedDateFilter`、`userLocation.country`。
- 返回 `title`、`url`、`publishedAt` 和正文摘要 `text`。
- 也可以作为 Gateway 的连接器接入，那样可以用 JWT 认证，并在目标上配置调用方看不到的域名清单。
- 可用区域：us-east-1、us-east-2、us-west-2、ap-southeast-2、ap-northeast-1、eu-west-1。
- 每月有免费额度，之后按查询次数计费。具体单价没有核实。

## 7. Harness 与 A2A

- Harness 对外只有一个入口 `POST /harnesses/invoke`。文档各页和 API 参考里都没有 A2A。
- 支持 A2A 的是 Runtime（"Deploy A2A servers in AgentCore Runtime"）。
- 让 Harness agent 能被 A2A 调用有两条路：导出成 Strands 代码再部署到 Runtime；或者自己包一层 A2A 服务，在里面调 `InvokeHarness`。

## 8. Strands Box 用到 AgentCore 的什么

Strands Box 是开源沙箱，本身不依赖 AgentCore，本机、EKS、GCP 都能跑。部署到 AgentCore 时：

| AgentCore 能力 | AWS 公告怎么说 | Strands 的部署指南里用了吗 |
|---|---|---|
| Runtime（V2） | 每会话一个 microVM，Box 在里面检查文件路径、命令、HTTP 请求和 MCP 调用 | 用了，是核心 |
| Runtime 放进无公网的 VPC | 可以 | 没提 |
| Gateway | 放行的请求从这里出去 | AgentCore 部署指南没提；网络与凭证指南里有配置方法 |
| Identity | 由 Gateway 注入工具凭证，agent 不持有 | 没提 |
| CloudWatch Logs | 记录每次放行和拒绝 | 执行角色有日志权限 |
| Policy、Memory、Code Interpreter、Browser | 没提 | 没用 |

- Box 的策略语言是 Dogwood。AgentCore 的 Policy 也用 Dogwood，区别在执行位置：Box 在 microVM 内，Policy 在 Gateway 上。
- Box 自己的凭证机制是 `[egress.<name>]` 路由：沙箱里只有占位符，请求发出时才换成真实密钥。
- 路由可以配一个后端（`[[egress.<name>.backends]]`），把请求转给 AgentCore Gateway：地址是 Gateway 的主机名，用 SigV4 签名（`auth.aws.service = "bedrock-agentcore"`），目标服务的凭证由 Gateway 处理。这就是 AWS 公告里说的“放行的请求从 Gateway 出去”。出处：`../sources/strands-box/box_guides_network-and-credentials.txt`。
- 它能跑 Claude Code、Codex、Kiro CLI。

## 9. 现成的集成（都不适合直接当 agentbox 的入口）

| 集成 | 问题 |
|---|---|
| Strands `AgentCoreCodeInterpreter` | 会话只缓存在本进程；没包装异步任务接口 |
| Microsoft Agent Framework | 只有 Bedrock 的 chat 和 embedding 客户端 |
| LangChain `AgentCoreSandbox` | 可用，但绕过平台策略 |
| `awslabs/mcp` 的 agentcore server | 本地 stdio 进程，123 个工具，用部署机器的 AWS 凭证 |

# E2B 协议兼容评估

| | |
|---|---|
| 状态 | 评估结论，未实现 |
| 日期 | 2026-12-16 |
| 相关文档 | `architecture.zh.md`（总体架构） |
| 读者 | 要决定或实现 E2B 兼容层的人 |

本文回答三个问题：AgentCore Runtime v2 能不能封装成 E2B 协议；E2B 协议值不值得兼容；做一个通用的 Agent Sandbox 需不需要它。

文中的事实取自 2026-12-16 读到的 E2B 源码、AWS 文档和各厂商文档，原件在 `reference/sources/`。没有实测过的都标了"待验证"。

---

## 1. 结论先行

| 问题 | 结论 |
|---|---|
| Runtime v2 能封装成 E2B 协议吗 | 核心部分能：生命周期、命令、终端、文件、端口访问。AWS 自己的示例已经在 AgentCore Runtime 上跑通了未修改的 E2B SDK。但有一个没解决的阻塞点：示例注明原版 envd 在 **V2 上启动不了命令**，所以它跑在 V1 上。 |
| 哪些封装不了 | 带内存的暂停与恢复、快照、fork、模板构建、按沙箱设置规格和网络规则、卷。这些是 Runtime 没有的能力，不是工作量问题。 |
| E2B 协议值不值得兼容 | 值得。国内主流云都支持"保留官方 SDK，只改域名和密钥"；五个主流 agent 框架内嵌官方 SDK，后端兼容后它们不用改代码。 |
| 对 Claude Code、Codex、Grok Build 有用吗 | 没有直接用处。它们走 MCP，不说 E2B 协议。 |
| 通用 Agent Sandbox 需要它吗 | 不需要它做主协议，需要它做兼容层。 |

**决定（三条）**

1. **E2B 不做 agentbox 的主协议。** 对外仍以 MCP 和 `agentbox.v1` 为主。
2. **箱内协议采用 envd 的接口定义。** 自定义环境（Runtime v2）的基础镜像里跑 envd，agentbox 自己的接口也建在它上面。
3. **E2B 兼容层作为第三期交付，范围固定为子集。** 不支持的调用明确返回 501。

理由见 §6，先决条件见 §8。

---

## 2. E2B 协议是什么

E2B 没有独立的协议规范，"E2B 协议"指官方 SDK（`e2b`、`e2b-code-interpreter`）在网络上说的那套接口。它分三部分（已核实，SDK 版本 2.68.0）：

| 部分 | 地址 | 内容 |
|---|---|---|
| 控制面 | `https://api.<域名>` | REST。创建、列出、销毁沙箱，设置超时，连接，暂停与恢复，快照，fork，网络，卷，密钥，模板及其构建 |
| 数据面 | `https://49983-<沙箱ID>.<域名>` | 箱内守护进程 envd。Connect RPC 提供进程和文件系统两个服务，另有 HTTP 接口 `/files`、`/init`、`/health` 等 |
| 代码解释器 | 沙箱内另一个端口 | 模板里另起的 HTTP 服务，接口是 `/execute` 和 `/contexts` |

要点：

- **规模大、变化快。** 控制面的 OpenAPI 文件有 33 万字节，其中不少路径带 `unstable` 前缀。
- **认证分两层。** 控制面用请求头 `X-API-KEY`；SDK 也允许调用方自己设置 `Authorization` 头来代替 API key。数据面用每个沙箱一个的访问令牌，放在 `X-Access-Token` 头里。
- **端口访问。** `getHost(port)` 返回 `<端口>-<沙箱ID>.<域名>`，默认公开，可以改成必须带流量令牌。
- **指定 Linux 用户。** SDK 用 `Authorization: Basic` 头把用户名传给 envd。
- **域名可配。** 环境变量 `E2B_DOMAIN` 决定全部地址。`E2B_API_URL` 和 `E2B_SANDBOX_URL` 已标记弃用，下一个大版本会移除。
- **SDK 按 envd 版本号启用功能。** 控制面返回 `envdVersion`，SDK 据此决定用不用某个接口，所以旧版 envd 也能配新版 SDK。
- **envd 是开源的**（Apache-2.0），有脱离 Firecracker 运行的开关：`-isnotfc`、`-no-cgroups`、`-port`。

E2B 自己的能力边界（来自它的文档）：

| 能力 | 现状 |
|---|---|
| 连续运行时长 | Hobby 1 小时，Pro 24 小时 |
| 暂停与恢复 | 保存文件系统和内存；也可以只保存文件系统，恢复时冷启动 |
| 快照、fork | 有，包含内存 |
| 卷 | 私测 |
| 出网控制 | 开关，加按 IP、网段、域名的允许和拒绝清单 |
| MCP 网关 | 有，跑在沙箱内 |

---

## 3. 谁在用这个协议

### 3.1 沙箱厂商

| 厂商 | 是否兼容 | 方式与缺口 |
|---|---|---|
| 腾讯云 Agent Sandbox | 是 | 官方 SDK 加 `E2B_DOMAIN`、`E2B_API_KEY` |
| 腾讯 CubeSandbox（开源） | 是 | 用 `E2B_API_URL`。有逐方法的兼容矩阵。缺模板构建、指标、只存文件系统的暂停 |
| 阿里云函数计算云沙箱 | 是 | E2B SDK 是它唯一的数据面 SDK。缺卷、模板标签、托管 MCP 网关 |
| 阿里云 ACS Agent Sandbox、OpenKruise Agents | 是 | 三种接法：泛域名、路径路由补丁、URL 覆盖。URL 覆盖模式下 `run_code` 不可用 |
| 火山引擎（方舟、veFaaS） | 是 | 只支持列出的能力，其余返回 501：代码解释器包、终端、模板构建、卷、fork、MCP |
| 华为云 AgentSphere | 是 | 用 `E2B_API_URL` 加 `E2B_SANDBOX_URL` |
| PPIO | 是 | 只兼容 Sandbox 和 Template 两个模块，限定 SDK 版本 |
| Novita | 不确定 | 云上文档现在用它自己的 SDK |
| Daytona、Modal、Cloudflare、Vercel、Runloop、Northflank、Blaxel | 否 | 各用自己的 SDK |
| kubernetes-sigs/agent-sandbox、alibaba/OpenSandbox | 否 | 自己的接口 |

两点观察：

- 在国内它是事实标准。几家云的说法都是"保留官方 SDK，只改环境变量"。
- **所有兼容实现都是子集。** 生命周期、命令、文件是共同部分；模板构建、卷、MCP、指标、带内存的暂停是常见缺口。

### 3.2 Agent 框架

| 框架或产品 | 怎么用沙箱 | 后端兼容 E2B 后能直接用吗 |
|---|---|---|
| OpenAI Agents SDK | 自己的沙箱接口，其中 E2B 客户端包了官方 SDK | 能，靠 SDK 的环境变量 |
| LangChain Deep Agents | 自己的后端接口，E2B 后端接收一个现成的 Sandbox 对象 | 能 |
| Hugging Face smolagents | 内置 E2B 执行器 | 能 |
| CrewAI | 内置 E2B 工具，有 `domain` 参数 | 能 |
| Dify | E2B 插件，可填自定义域名 | 能 |
| AutoGen、Microsoft Agent Framework、Strands Agents | 没有 E2B 集成 | 不适用 |
| Claude Agent SDK、Claude Code、Codex CLI、Grok Build | 操作系统级沙箱，不调用远程沙箱协议 | 不适用 |

没有任何框架自己实现 E2B 协议，它们都是内嵌官方 SDK。所以"兼容 E2B"的真正含义是"兼容官方 SDK"。

### 3.3 AWS 这边

- **`awslabs/agentcore-rl-toolkit`** 有一个 `AgentCoreE2BProxy`，说明是"在 AgentCore Runtime 上运行未修改的 E2B SDK"。做法见 §4.2。
- **社区项目**（vokako/e2b-agentcore 等）是在导入层面替换 SDK，不是协议兼容。
- **`aws-samples/sample-e2b-on-aws`** 是把 E2B 自己的后端部署到 AWS，与 AgentCore 无关。
- AWS 官方没有关于 E2B 兼容的声明。

---

## 4. Runtime v2 能不能承载

### 4.1 两个让它可行的事实

**envd 可以跑在普通容器里。** 它有 `-isnotfc` 开关（不轮询 Firecracker 的元数据服务）、`-no-cgroups` 开关和 `-port` 参数。

**Runtime 有会话端点。** 这是之前调研漏掉的能力（已核实）：

- 创建 Runtime 时用 `allowedPorts` 声明可访问的端口：1 到 5 项，每项是一个端口或一个范围，端口号在 8000 到 12000 之间。
- 调用 `InvokeAgentRuntime` 等接口时，响应头 `X-Amzn-Bedrock-AgentCore-Runtime-Session-Endpoint-Url` 返回这个会话的地址。
- 访问其他端口的写法是 `https://<端口>--<会话端点ID>.<服务域名>/路径`。
- 支持任意方法和路径、流式响应、HTTP/2 与 gRPC、WebSocket。
- 每个请求都要认证（SigV4 或 Runtime 配置的 JWT），拿到地址不等于有权限。
- 只有公网入口，不支持 PrivateLink。会话停止后再来请求，Runtime 会先准备好计算资源。

这两点加在一起：把 envd 跑在一个允许的端口上，E2B 的数据面请求就能经会话端点送到它。

### 4.2 AWS 的先例

`awslabs/agentcore-rl-toolkit` 的做法（已核实，来自它的 README）：

- **镜像里**有两个进程。一个小守护进程满足 Runtime 的容器约定（`/ping`、`/invocations`），并在两次命令之间让会话保持忙碌；原版 envd 跑在它旁边的另一个端口上。
- **控制面**由代理自己应答。`Sandbox.create` 调 `InvokeAgentRuntime` 开会话，读出会话端点地址，再调 envd 的 `/init` 设置访问令牌、默认用户和环境变量。销毁或超时调 `StopRuntimeSession`。
- **数据面**由代理把 E2B 的 envd 端口（49983）映射到镜像里的端口，用 SigV4 签名后经会话端点转发。
- 模板名就是 Runtime 的 ARN。

它注明的限制：

| 限制 | 原文大意 |
|---|---|
| 平台版本 | envd 目前在 V2 上启动不了命令，所以示例把 Runtime 建在 V1 上 |
| 不支持的功能 | 暂停与恢复、fork、快照、指标、网络更新、卷挂载、MCP 都返回 400 |
| 端口 | `get_host()` 返回的主机名解析不了 |
| 长命令 | 流式连接 60 分钟后被 AgentCore 断开。命令继续运行，要用 `commands.connect(pid)` 重新接上，期间的输出不会补发 |
| 指定用户 | SDK 把用户名放在 `Authorization` 头里，被 SigV4 覆盖，所以指定其他用户的调用会失败。`files.read` 和 `files.write` 例外 |
| 状态 | 沙箱列表和超时计时都在代理进程里，进程退出就丢 |
| 入口 | 会话端点只有公网入口 |

它是一个**客户端本地代理**：跑在调用方的进程里，监听回环地址，依赖已弃用的 `E2B_API_URL` 和 `E2B_SANDBOX_URL`。agentbox 要做的是服务端方案，其中"状态在代理里""`get_host()` 解析不了"两条可以解决，其余限制同样适用。

### 4.3 逐项对照

| E2B 功能 | 在 Runtime v2 上 | 说明 |
|---|---|---|
| 创建、销毁、列出、查询、连接 | 能 | 模板名对应 agentbox 的环境名 |
| 元数据、环境变量 | 能 | 环境变量经 envd 的 `/init` 设置 |
| 超时与续期 | 能 | agentbox 自己计时并调 `StopRuntimeSession`。上限 8 小时，E2B Pro 是 24 小时 |
| 命令：前后台、流式输出、标准输入、信号、列表、重连 | 能，取决于 envd 在 V2 上能否工作 | 单条流 60 分钟后断开，需要重连 |
| 终端（PTY） | 能，同上 | 不受 AWS 终端接口"每个 Runtime 10 个"的限制 |
| 文件：读写、列目录、监视、上传下载 | 能，同上 | 单次请求的大小上限待验证 |
| `getHost(port)` | 部分 | 只有环境声明过、且在 8000 到 12000 之间的端口。每个请求都要认证，不能匿名公开 |
| 每次调用指定 Linux 用户 | 否 | `Authorization` 头被 AWS 认证占用 |
| 暂停与恢复（带内存） | 否 | Runtime 不提供内存快照 |
| 暂停与恢复（只存文件系统） | 语义不同 | Runtime 只保留会话存储目录（预览，1 GB），根文件系统不保留。第一版不支持 |
| 快照、fork | 否 | 同上 |
| 模板构建接口 | 否 | 环境由管理员用镜像流水线创建 |
| 按沙箱设置 CPU、内存 | 否 | 规格是 Runtime 的属性 |
| 按沙箱设置出网规则、`updateNetwork` | 否 | 网络模式是 Runtime 的属性 |
| 卷、密钥、MCP 网关、指标、事件回调 | 否 | 没有对应物，或与 agentbox 自己的能力重复 |
| `run_code`（`e2b-code-interpreter`） | 第一版否 | 需要镜像里带 E2B 开源的代码解释器服务 |

### 4.4 阻塞点与风险

| 项 | 影响 | 对策 |
|---|---|---|
| **envd 在 V2 上启动不了命令** | 这是用户指定 V2 的前提下最大的不确定性。原因 README 没有说明 | 第二期首先验证。不通的话有两条退路：自己写一个守护进程，实现 envd 的同一份接口定义；或者命令改走 AWS 原生的 `InvokeAgentRuntimeCommand`，功能少但在 V2 上有文档保证 |
| `Authorization` 头冲突 | 不能按调用指定 Linux 用户 | 接受这个缺口，统一用默认用户 |
| 流 60 分钟上限 | 长命令的输出流会断 | SDK 有重连方法；在兼容说明里写明 |
| 端口范围 8000 到 12000，最多 5 项 | 常见的开发端口（如 3000、5173）访问不到 | 环境里约定端口范围；写明限制 |
| 会话端点只有公网入口 | agentbox 到 AWS 的这一跳走公网 | 每个请求都有 SigV4 认证；接受 |
| `E2B_API_URL`、`E2B_SANDBOX_URL` 将被移除 | 靠这两个变量的兼容方案会失效 | 只支持 `E2B_DOMAIN`，这需要泛域名解析和泛域名证书 |
| SDK 持续演进 | 新版 SDK 可能调用我们没实现的接口 | 声明支持的 SDK 版本范围；如实上报 envd 版本，让 SDK 自己降级；未实现的一律 501 |
| 协议由一家公司控制 | 没有规范，以 SDK 行为为准 | 只承诺子集；用官方 SDK 的测试用例做回归 |

---

## 5. 价值评估

**对谁有用**

- 已经用 E2B SDK 写了代码的团队：改一个域名就能把后端换到 AWS。
- 用 OpenAI Agents SDK、Deep Agents、smolagents、CrewAI、Dify 的人：这些框架不需要为 agentbox 单独写适配器。
- 国内市场：几家主流云都把它当作通用接口，用户已经有预期。

**对谁没用**

- Claude Code（及 Claude Agent SDK）、Codex、Grok Build：它们通过 MCP 用工具，不说 E2B 协议。
- 代码解释器、浏览器、搜索、工具集、托管 agent：E2B 协议不覆盖，或者覆盖的方式与 AgentCore 的组件对不上。

**成本**

- 如果箱内已经是 envd（决定 2），兼容层只剩三件事：控制面的一个子集、数据面代理、泛域名。
- 持续成本是跟随 SDK 版本做回归。

**不做的代价**

- 每接一个框架都要写一个适配器，或者要求对方改用 MCP。
- "通用 Agent Sandbox"在国内用户眼里少一个默认预期的接口。

---

## 6. 决定与理由

### 6.1 E2B 不做主协议

- 主要的调用方（Claude Code、Codex、Grok Build）用不到它。
- 它只覆盖六项能力中的一项（自定义环境的箱子）。
- 它的认证模型是"账号级 API key 加每沙箱令牌"，比 agentbox 的"每个请求一个 JWT"弱。主协议不应该向弱的一方看齐。
- Runtime 给不了它的招牌功能（带内存的暂停、快照、24 小时）。把它当主协议，等于对外承诺一组做不到的能力。
- 它没有规范，由一家公司的 SDK 定义，变化快。

### 6.2 箱内协议采用 envd 的接口

架构文档原来写的是"基础镜像里放一个很小的守护进程"。现在改为：这个守护进程对外说的是 envd 的接口（进程服务、文件系统服务、`/files`、`/init`）。

- envd 的接口已经覆盖了需要的全部能力：带句柄的进程、标准输入、信号、终端、文件监视、上传下载。自己设计一套只会更差。
- 优先直接用原版 envd，它经过大规模使用，许可是 Apache-2.0。
- 原版在 V2 上跑不通时，自己实现同一份接口定义的子集。接口不变，上层代码不用改。
- 这样做以后，E2B 兼容层几乎没有额外的数据面工作。

agentbox 自己的接口（`BoxService` 和 MCP 工具）与 envd 的操作一一对应，名词也对齐：沙箱、命令、文件、终端、端口。

### 6.3 E2B 兼容层放在第三期，范围是子集

- 生态证据足够：五家国内云、五个主流框架。
- AWS 现有的方案是客户端本地代理，没有服务端方案。agentbox 做服务端兼容层，能补上身份、多租户和端口访问。
- 成本低（见 §5）。
- 排在第三期，是因为它依赖自定义环境先在 V2 上原生跑通。

**支持范围**：§4.3 表里标"能"和"部分"的各项。其余一律返回 501，并在文档里列明。火山引擎的兼容实现就是这样做的。

**不做的**：带内存的暂停与恢复、快照、fork、模板构建、卷、密钥、MCP 网关、按沙箱的规格和网络规则。

**桌面沙箱**原先也列在不做里。2026-12-17 按负责人的要求加了桌面镜像（`images/desktop`），E2B Desktop SDK（Python 和 JS）除默认端口外都能用，见 §8.2。agentbox 没有为它加任何接口：SDK 只是在箱子里运行命令。为了让它的后台命令和截图能用，`boxd` 0.4.0 做了两处放宽（负责人已同意），0.5.0 加了回收孤儿进程，也在 §8.2。

---

## 7. 兼容层的设计要点

### 7.1 入口

| 入口 | 地址 | 说明 |
|---|---|---|
| 控制面 | `https://api.<沙箱域名>` | E2B 控制面的子集 |
| 数据面 | `https://<端口>-<沙箱ID>.<沙箱域名>` | 49983 映射到镜像里守护进程的实际端口，只转发进程服务、文件系统服务、`/files` 和 `/health`；其余端口直接对应会话端点 |

- 调用方只设置 `E2B_DOMAIN=<沙箱域名>`。
- **沙箱域名必须独立于 agentbox 的主域名。** 箱内端口返回的是不可信的网页内容，不能和 agentbox 的接口同站。

### 7.2 身份

agentbox 的四条身份规则（`architecture.zh.md` §5.1）不变，只是载体适应 E2B SDK：

- **控制面**：访问令牌放在 `Authorization: Bearer` 里，官方 SDK 支持调用方自己设置这个头。只能填 API key 的框架，把访问令牌填进 API key，agentbox 从 `X-API-KEY` 头里取出同一个 JWT 来验证。agentbox 不发放 API key。
- **数据面**：创建或连接沙箱时，agentbox 生成一个每沙箱的随机令牌，作为 envd 访问令牌返回。它绑定到这个沙箱和归属键，沙箱结束即失效，可以提前撤销。
- **端口流量**：默认必须带流量令牌，等同于 E2B 的"限制公开访问"模式。匿名公开要由策略显式开启。

要如实说明的一点：数据面令牌是一个长时间有效的不记名凭据，身份和策略只在创建和连接时检查一次。这比原生接口"每个请求一个 JWT"弱。所以：

- 兼容层可以按签发方或分区关闭。
- 访问令牌有效期通常不超过 1 小时，而 SDK 把它当静态值保存。长时间运行的客户端要用新令牌重新 `connect`。

### 7.3 调到 AWS 的那一跳

数据面代理用带标签的 IAM 会话对会话端点的请求做 SigV4 签名，与架构文档第 1 层的做法相同。会话保持忙碌、超时计时、沙箱列表都放在 agentbox 服务端（Redis），不依赖调用方进程。

---

## 8. 先决条件与验证项

按顺序做，前一项不通就不用做后一项：

1. **envd 在 Runtime v2 上**：复现"启动不了命令"，找出原因，判断能否通过启动参数、运行用户或镜像设置绕过。
2. **退路的可行性**：如果第 1 项无解，评估自己实现 envd 的进程服务和文件系统服务需要多少工作。
3. **会话端点**：单次请求的大小上限、流的最长时间、并发；Connect RPC 的服务端流在 HTTP/1.1 和 HTTP/2 下是否都正常。
4. **官方 SDK 端到端**：只设 `E2B_DOMAIN`，用 `Authorization` 头带 JWT，跑通创建、命令、终端、文件、`getHost`。Python 和 JS 各一遍。
5. **会话保持**：空闲的沙箱在超时前不被 Runtime 回收；agentbox 重启后计时不丢。
6. **框架验证**：用 OpenAI Agents SDK 或 Deep Agents 的 E2B 后端跑一个真实任务。

### 8.1 验证状态（2026-12-16）

结论：数据面已接通。官方 Python SDK 和 JS SDK（都是 `e2b` 2.68.0，未改动）只设 `E2B_DOMAIN`，把 agentbox 的访问令牌填进 API key，跑通了创建、命令、文件和销毁。测试是 `backend/internal/app` 的 `TestE2BSDK`，SDK 走 HTTPS 和 HTTP/2，经过真实的 agentbox 服务。

| 项 | 状态 | 说明 |
|---|---|---|
| 1 | 没做 | 没有测原版 envd，直接走了退路 |
| 2 | 完成 | `boxd` 自己实现 envd 的进程服务、文件系统服务、`/files`、`/health`、`/init` |
| 3 | 部分 | 见 `images/base/README.md` 的实测结果。上限本身和一小时的长流没有测 |
| 4 | 大部分完成 | 见下表。没测的：JWT 放在 `Authorization` 头里（测的是放进 API key）、`getHost` 加流量令牌访问箱内端口 |
| 5 | 部分 | 长命令运行期间会话不被回收，已实测（`images/base/README.md`）。agentbox 重启后计时不丢靠 Redis，没有专门测 |
| 6 | 没做 | |

第 4 项逐条：

| SDK 调用 | 本地 `boxd` 0.3.0 | 真实 Runtime v2（镜像里是 `boxd` 0.2.0） |
|---|---|---|
| `Sandbox.create`（不带环境变量）、`kill`、`is_running` | 通过 | 通过 |
| `Sandbox.create` 带 `envs` | 通过 | 旧镜像不支持，返回 422 并停掉会话。要重建镜像 |
| `commands.run`：输出、退出码、流式回调、每次调用的 `envs` | 通过 | 通过 |
| `files.write`、`read`（文本和二进制）、`list`、`exists`、`remove` | 通过 | 通过 |
| `set_timeout`、`get_info`、`Sandbox.list`、`Sandbox.connect` | 通过 | 通过 |
| 后台命令、`commands.list`、`kill`、`send_stdin` | 通过 | 通过 |
| 终端（`pty.create`） | 通过 | 通过 |
| 写工作区以外的路径 | 被拒绝（400） | 被拒绝（400） |
| 签名文件 URL | 被拒绝（501） | 被拒绝（501） |

JS SDK 跑了同一组里的创建、命令、文件、超时、连接、后台命令和销毁，两边都通过。

和 E2B 不一样的地方，用 SDK 的人要知道：

- 文件路径限制在箱子的工作区（基础镜像里是 `/workspace`）。相对路径从工作区算起，工作区以外的绝对路径被拒绝。命令不受这个限制。镜像可以另外指定目录，那里只能读和删普通文件（`boxd` 0.4.0，桌面镜像指定了 `/tmp`，见 §8.2）。
- 进程都以镜像里的那一个用户运行，SDK 的 `user` 参数不起作用。
- `timeout` 是空闲时限，有活动就顺延；`get_info` 的 `endAt` 是箱子的绝对结束时间。
- 命令不能重新接上（`commands.connect` 返回未实现）。没有目录监视。`boxd` 0.3.0 的镜像里命令随启动它的那条流结束；0.4.0 起经 E2B 入口启动的命令在 SDK 断开后继续运行，到 `timeout` 结束（见 §8.2）。
- 没有策略里的 `box:shell` 权限时，不能开终端。这一条由 `boxd` 0.3.0 执行，旧镜像不拦。

### 8.2 E2B Desktop SDK（2026-12-17）

结论：可用。官方 Python SDK `e2b-desktop` 2.7.3 和 JS SDK `@e2b/desktop` 2.5.1（都配 `e2b` 2.68.0，未改动）对着桌面镜像 `images/desktop` 0.1.8（`boxd` 0.5.0），除默认端口 6080 的地址和 `dpi` 以外都通过。

怎么测的：`backend/internal/app` 的 `TestE2BDesktopSDK`。本机起 agentbox 服务，打开 E2B 入口，模板 `desktop` 映射到桌面环境，箱子是真实的 Runtime v2（us-west-2，`agentbox_desktop` 第 8 版）。两个 SDK 各用同一组步骤，连跑 4 遍。JS 用本机的 Node 26 跑，没有放进容器：本机的 Docker 在远端，容器连不到本机起的服务。

**没有经过线上的 agentbox 测，线上也没有打开 E2B 入口。** 原因：打开它不只是一个开关。E2B SDK 自己拼主机名 `<端口>-<沙箱号>.<域名>` 和 `api.<域名>`，要求配置 `server.sandbox_domain`；线上用的是后缀形式（`server.sandbox_suffix`），两者不能同时满足 SDK。要开就得新增一个泛域名（DNS、证书、网关路由），并且让箱内守护进程可以凭每个沙箱的令牌访问，而不是每个请求验 JWT。这是新增对外入口，留给负责人决定。

| SDK 调用 | Python 0.1.6 | Python 0.1.8 | JS 0.1.8 | 说明 |
|---|---|---|---|---|
| `Sandbox.create`（模板 `desktop`） | 4/4 | 4/4 | 4/4 | 约 5 秒，返回时桌面已起 |
| `create` 的 `resolution` | 不生效 | 4/4 | 4/4 | 传 1280x800，`get_screen_size` 读回 1280x800 |
| `create` 的 `dpi` | 不生效 | 不生效 | 不生效 | 参数到了 Xvfb，Xfce 会话启动后改回 96。只在本机容器里看过 |
| `get_screen_size` | 4/4 | 4/4 | 4/4 | |
| `move_mouse`、四种点击、`mouse_press`、`mouse_release`、`scroll`、`drag`、`get_cursor_position` | 4/4 | 4/4 | 4/4 | |
| `wait`、`get_application_windows`、`get_current_window_id`、`get_window_title` | 4/4 | 4/4 | 4/4 | |
| `write`（含中文）、`press`、组合键 | 4/4 | 4/4 | 4/4 | 输入的字写进文件再读回比对 |
| `launch()` | 1/4 | 4/4 | 4/4 | 启动后查到编辑器的窗口 |
| `open()` | 0/4 | 4/4 | 4/4 | 打开 `/workspace`，查到文件管理器的窗口 |
| `screenshot()` | 0/4 | 4/4 | 4/4 | 返回 PNG；JS 还核对了 `/tmp` 里的临时文件已删 |
| 后台命令断开后：`commands.list` 能列出，`kill` 能杀，带 `timeout` 的到点结束 | 没有这一项 | 4/4 | 4/4 | |
| 命令的退出码（0、1、7、42、130），命令同时留下孤儿进程 | 没有这一项 | 4/4 | 4/4 | 回收孤儿进程不影响退出码 |
| `files.write("/tmp/…")`、`files.list("/tmp")`、读 `/etc/passwd`、读 `/tmp/../etc/passwd` | 没有这一项 | 4/4 被拒绝 | 4/4 被拒绝 | |
| `stream.start(port=8081)`、`get_url`、`stream.stop` | 4/4 | 4/4 | 4/4 | 带访问令牌取到 noVNC 页面；经 WebSocket 完成 VNC 握手，画面 1280x800 |
| `stream.stop()` 之后再 `stream.start()` | **没有测** | 4/4 | 4/4 | 0.1.7 上报 "Stream is already running"，`boxd` 0.5.0 修好 |
| `stream.start(window_id=…)` | **没有测** | 4/4 | 4/4 | VNC 报的画面是终端窗口的大小（817x483），不是整屏 |
| `stream.start(require_auth=True)`、`get_auth_key` | **没有测** | 4/4 | 4/4 | VNC 只提供密码认证；用密钥通过，不带密钥和带错密钥都被拒绝 |
| `stream.start()`（默认端口 6080） | 不通 | 调用成功，地址打不开 | 调用成功，地址打不开 | 见下 |
| 用完后进程表里没有僵尸进程 | 没有这一项 | 4/4 | 4/4 | |
| `kill` | 4/4 | 4/4 | 4/4 | |

默认端口 6080 现在的确切情况：`stream.start()` 本身成功（箱内 6080 上确实有服务）；`get_url()` 给出 `6080-<沙箱号>.<域名>` 的地址，带访问令牌去取，agentbox 答 404，因为环境没有声明这个端口，Runtime v2 也开不了它（只能开 8000 到 12000）。同一个画面同时在 8081 上，把地址里的 6080 换成 8081 能取到页面（已测）。结论不变：用 `stream.start(port=8081)`。

`boxd` 改了三处（细节在 `images/base/README.md`），前两处是 0.4.0，第三处是 0.5.0：

| 改动 | 修好什么 | 范围 |
|---|---|---|
| 调用方断开后进程继续运行 | `launch()`、`open()`、`resolution` | 只对带 `X-Boxd-Detach` 头的请求。这个头只有 agentbox 的 E2B 入口会加，调用方自己带的会被去掉。agentbox 自己的命令（`ExecuteCommand`、MCP 工具）照旧随调用结束。终端上的进程不受这个头影响 |
| 文件接口可以读、删指定目录下的普通文件 | `screenshot()` | 目录由镜像的 `BOXD_EXTRA_FILE_ROOTS` 指定，默认没有。桌面镜像设为 `/tmp`。只能读（`GET /files`）和删单个普通文件，不能写、列目录、建目录、移动 |
| 回收已结束的孤儿进程 | `stop()` 后再 `start()` 画面流；进程表里不再留僵尸进程 | 对所有调用方都生效。只回收不是 `boxd` 自己启动的进程，自己启动的命令的退出码不受影响 |

为什么靠请求头区分：SDK 发前台命令和后台命令用的是同一个请求，区别只在客户端之后断不断开。envd 的做法是断开不杀进程，到命令的 `timeout` 才杀（`reference/sources/e2b/envd/process_start.go`）。`boxd` 对带头的请求照这个做。

继续运行的进程受这些约束：

| 约束 | 做法 |
|---|---|
| 到点结束 | 请求带 `timeout` 的，到点杀掉。`timeout=0` 的一直跑到被杀或箱子结束 |
| 能看到、能杀 | 留在进程列表里，`commands.list`、`kill` 可用 |
| 不拖住箱子 | 不算"忙"。没人访问的箱子照样按空闲回收 |
| 数量上限 | 最多 32 个，超出的在断开时被杀。**只有单元测试，没有在真实 Runtime 上测** |
| 随箱子结束 | 箱子结束时全部消失。`boxd` 退出或换会话时也会杀掉自己启动的进程 |
| 输出 | 断开后的输出丢弃。不能重新接上（`commands.connect` 未实现） |

现在 `/tmp` 下能经文件接口读到和删掉的东西（有 `box:files` 权限的调用方，SDK 和 agentbox 自己的文件接口都算）：

| 能读、能删 | 读不到 |
|---|---|
| 截图、`sanddesk` 的日志、SDK 写的 `x11vnc_stderr.log` 和 `novnc.log`、X 的锁文件、Xfce 会话的 `.xfsm-ICE-*` 文件、箱内程序和命令留在 `/tmp` 的其他普通文件 | 画面流的密钥和 `sanddesk` 的状态（已移到 `~/.sanddesk`）、套接字、目录本身、经符号链接指到 `/tmp` 以外的文件、`/etc`、`/proc`、家目录 |

还不通的：

| 现象 | 原因 | 现在怎么用 |
|---|---|---|
| 默认端口的地址打不开 | 6080 不在 Runtime v2 允许的范围（8000 到 12000） | `stream.start(port=8081)` |
| `dpi` 不生效 | Xfce 会话启动后把 DPI 设回 96 | 没有办法。原生的 `sanddesk start --dpi` 也一样 |
| 浏览器打不开 `get_url()` | agentbox 对端口的每个请求都要认证 | 程序带访问令牌可以。人用 `CreateBoxTicket` 取一次性地址（只给登录的人，不给模型） |
| Python SDK：用过 `require_auth=True` 之后，同一个沙箱里再不带它调用 `start()`，画面流仍要密码，密码是 `None` 这个词 | SDK 自己的行为，和 agentbox 无关。JS SDK 会换一个新密钥 | 每次都带 `require_auth=True`，或换一个沙箱 |

两个 SDK 的差别，测试时看到的：JS SDK 启动 noVNC 代理时端口固定写 6080，不管 `start({port})` 传了什么，然后等的是传入的端口。镜像里的 `novnc_proxy` 替身同时在 8081 上提供画面，所以 `start({port: 8081})` 能通；没有这个替身 JS 就开不了 8081 的画面流。

镜像里还为 SDK 留着的（细节在 `images/desktop/README.md`）：

| 留着的 | 原因 |
|---|---|
| `/usr/local/bin/xdotool` 替身 | `write` 输入中文前先给字符分配按键，不然末尾的字偶尔丢。和 `boxd` 无关 |
| `/opt/noVNC/utils/novnc_proxy` 替身 | 除 SDK 要的端口外同时在 8081 上提供画面。JS SDK 靠它才能用 8081 |
| `LANG=C.UTF-8`、`net-tools` | 没有 UTF-8 环境 `write` 输入中文会报错；SDK 用 `netstat` 等端口 |

0.1.7 去掉的：`Xvfb`、`startxfce4`、`xdpyinfo`、`gtk-launch`、`xdg-open` 的替身，以及环境变量 `SANDDESK_RESOLUTION`、`SANDDESK_DPI`。SDK 现在运行的是真命令。`sanddesk` 能认出 SDK 启动的桌面，两种用法操作的是同一个桌面。

还没有验证的：

- 经线上的 agentbox 跑 SDK（线上没开 E2B 入口，见上）。
- `dpi` 在真实 Runtime 上的表现。
- 后台进程 32 个的上限、后台命令更长的 `timeout`，在真实 Runtime 上（只有单元测试）。
- x86-64，一小时以上的画面流，浏览器里用 `get_url()` 加一次性凭据打开画面。
- JS SDK 在容器里运行（是在本机的 Node 上跑的）。

空闲开销：桌面不随箱子启动。原生用法在第一次 `sanddesk start` 时启动，SDK 在 `create` 时启动。启动后不看画面时约 125 MiB 内存，CPU 不到一个核的 0.1%（本机 Docker 实测，0.1.6）。

---

## 9. 资料来源

原件都在 `reference/sources/` 下。

**E2B**

- 控制面与 envd 的接口定义：`e2b/spec/`（取自 github.com/e2b-dev/E2B）
- SDK 源码节选：`e2b/js-sdk/`、`e2b/python-sdk/`
- envd 源码节选与许可：`e2b/envd/`
- E2B 文档：https://docs.e2b.dev/ （持久化、快照、fork、卷、网络、安全访问、计费各页）

**AWS**

- 会话端点：`aws-agentcore-devguide/runtime-session-endpoints.md`
- 容器约定：`aws-agentcore-devguide/runtime-service-contract.md`
- 生命周期设置：`aws-agentcore-devguide/runtime-lifecycle-settings.md`
- 持久化文件系统：`aws-agentcore-devguide/runtime-persistent-filesystems.md`
- AWS 的先例：`aws-sdk-and-tools/awslabs_agentcore-rl-toolkit_sandbox_e2b_README.md`

**生态**

- 各厂商和框架的页面：`e2b-ecosystem/`
- 调研报告全文（含每条结论的链接）：`reference/notes/05-e2b-ecosystem-report.md`

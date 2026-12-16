# 设计过程记录（2026-12-15 至 12-16）

这份记录按时间顺序写下每一步的问题、结论和所有者的决定。它解释"为什么是现在这个方案"。当前方案以 `../../docs/architecture.zh.md` 为准，本文不再更新。

## 1. 所有者的决定

这些是所有者明确说过的，后续工作不要推翻：

| # | 决定 |
|---|---|
| 1 | 大部分情况只用 Code Interpreter，不自定义任何东西；少数情况用标准沙箱 |
| 2 | 这些能力要提取出来给其他 agent 框架用，如 Microsoft Agent Framework、Strands Agents SDK |
| 3 | 不用 Runtime Instances，用 Runtime v2 |
| 4 | Runtime v2 用于跑自定义二进制的场景；Code Interpreter 用于跑 Python 和 JS 的场景 |
| 5 | 打包范围是六项：Code Interpreter、Runtime v2、Web Search、Gateway、Browser、Harness |
| 6 | 使用方是各种 agent，如 Codex、Grok Build、自定义 SDK |
| 7 | 仓库名 `agentbox`，是一个独立的产品；核心内容叫 "Serverless Agent Box By AWS" |
| 8 | 要提供 CDP 和 Live Preview 地址 |
| 9 | 所有对外暴露给其他 agent 的东西都要考虑安全性 |
| 10 | 调用时要能传入 agent 当前的身份信息（用户 ID、部门 ID 等），但身份信息不能写死：用类似 JWT 的方式动态传入，所有 API 参数只感知 JWT |
| 11 | E2B 协议要不要兼容，交给 agent 决定（决定见 `../../docs/e2b-compat-evaluation.zh.md`） |
| 12 | 后续工作在 `agentbox` 目录进行 |

## 2. 过程

### 2.1 起点：用 AgentCore 做类似 e2b 的沙箱

**问题**：调研 re:Invent 和近期特性，用 Bedrock 或 AgentCore 做类似 e2b 的沙箱，分标准沙箱和能执行 Python 的 Code Interpreter 两个需求。

**结论**：

- Code Interpreter 做"执行代码"足够。
- 标准沙箱用 AgentCore Runtime v2。AWS 没有叫 "AgentCore Sandbox" 的产品。

第一轮调研报告全文在 `01-agentcore-survey-report.md`。

### 2.2 Strands Box 用到 AgentCore 的什么

**结论**：Strands Box 本身不依赖 AgentCore，部署上去时主要用 Runtime。AWS 公告提到的 Gateway 和 Identity 集成，在 Strands 自己的部署指南里没有出现。细节在 `02-agentcore-components.zh.md` §8。

### 2.3 Code Interpreter 与 Runtime v2 的分工

**问题**：是不是 Runtime v2 跑复杂程序（如嵌入 Claude SDK 跑 Claude Code），Code Interpreter 只能跑简单脚本？

**结论**：基本是。更准确的说法是 Code Interpreter 的环境不能预先打包，每个会话都从同一个固定镜像起步。

### 2.4 组件对比表

所有者要求列出浏览器和搜索引擎，并要一张对比表，至少包含"自定义镜像""最大计算资源""接入方式"三列，用词要简单。随后要求把标"未核实"的格子核实掉。

**结果**：`02-agentcore-components.zh.md` §2 的表。核实时纠正了一处：Runtime 默认是 2 vCPU / 8 GB，不是 8 vCPU / 32 GB。

**一次没有照办的修改**：所有者要求把 Harness 标成支持 A2A。核对文档后确认 Harness 没有 A2A，A2A 是 Runtime 的协议，所以没有改，并给出了证据。

### 2.5 接入方式

**问题**：agent 主体是 Claude Code SDK 或 Microsoft Agent Framework，是不是大部分走 MCP，Harness 转成 A2A？

**结论**：方向对，有两处调整。

- MCP 要用我们自己的 MCP 服务，不直接用 AWS 的 `awslabs` MCP server。那个是本地 stdio 进程，没有项目和用户的边界。
- Harness 对外用 A2A 可以，但 Claude Code 没有 A2A 客户端，仍然要通过一个工具去调。

| 类别 | 接入 |
|---|---|
| 工具（代码执行、搜索、浏览器的简单操作、Runtime 沙箱） | MCP |
| agent 宿主（Runtime 里跑 Claude Code） | 后端用 HTTP 流式调用 |
| 子 agent（Harness） | A2A；Claude Code 通过一个工具去调 |
| 浏览器的复杂流程和 Live View | CDP 直连，地址由平台签发 |

### 2.6 通用化方案

**问题**：包装成任何 agent 都能用的通用形式。

**结论**：一个服务、一套工具、两个后端。五个设计决定：

1. 用"环境"选择后端，模型不选。
2. 工具只有一套，按环境的能力裁剪。
3. MCP 是主入口，HTTP 接口是同一套操作的另一个入口。
4. 作用域绑定在令牌上，由服务端解析。
5. Runtime 后端：一个环境对应一个 Runtime 资源，一个对话对应一个会话。

### 2.7 命名

先建议 `toolplane`，所有者选了 `agentbox`，并定了路径和产品名（决定 7）。

### 2.8 架构文档

所有者提出 CDP 和 Live View 地址、对外安全、身份动态传入（决定 8、9、10），并要求调研 AgentCore Identity 和 WAG。

**关键发现**：

- 部署所用的授权服务器已经支持令牌交换（RFC 8693），换出的令牌里 `sub` 是用户、`act` 是 agent。
- 所有者的既定规则：产品不自建身份系统。
- 所以 agentbox 设计成纯资源服务器，WAG 应该落在授权服务器的令牌端点上。

调研笔记在 `04-identity-research.zh.md`。

### 2.9 E2B 协议评估

**问题**：Runtime v2 能否封装成 E2B 协议，E2B 协议有没有价值，通用 Agent Sandbox 需不需要它。

**关键发现**：

- Runtime 有会话端点，相当于 E2B 的 `getHost(port)`。第一轮调研漏掉了它。
- AWS 自己的示例（`awslabs/agentcore-rl-toolkit`）用原版 envd 跑通了未修改的 E2B SDK，但注明 envd 在 V2 上启动不了命令。
- E2B 协议在国内是事实标准，五个主流框架内嵌官方 SDK。

**决定**：E2B 不做主协议；箱内协议采用 envd 的接口；E2B 兼容层放第三期，只做子集。

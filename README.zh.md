# agentbox：Serverless Agent Box by AWS

[English](README.md)

**agentbox 让任何 AI agent 在 AWS 上安全地执行代码、操作浏览器、搜索网页、调用企业工具和委托托管
agent，而你不需要自己运维任何沙箱基础设施。**

它是一个服务，把 [Amazon Bedrock AgentCore](https://aws.amazon.com/bedrock/agentcore/) 的六项能力
包在同一组工具、同一套身份模型和同一份审计之后：

| agent 得到什么 | 工具 | 背后的 AgentCore 组件 |
|---|---|---|
| 能跑 Python、JavaScript/TypeScript 和 shell 的箱子 | `box_*` | Code Interpreter |
| 用自己的容器镜像做的箱子（git、ffmpeg、命令行 agent、任意二进制） | `box_*` | Runtime v2 |
| 云端浏览器，agent 用自己的 Playwright 或 Browser Use 经 CDP 操作，人可以观看和接管 | `browser_*` | Browser |
| 网页搜索 | `web_search` | Web Search |
| 把企业 API 变成工具，每次调用都过策略 | `/mcp/toolsets/{name}` | Gateway + Policy |
| 可以委托任务的托管 agent | `agent_invoke`、A2A | Harness |

任何 agent 都能接入：Claude Code、Codex、Strands Agents、Microsoft Agent Framework，或自己写的程序。
入口有四种：**MCP**（主入口）、**HTTP**（同一份 protobuf 接口的 Connect、gRPC 和 REST）、
**A2A**（托管 agent）和 **WebSocket**（CDP 和交互终端）。

> **状态：首版实现，尚未经过生产验证。** 第一期（`code` 箱子经 MCP 和 HTTP 使用，含身份、策略、
> 配额和审计）已在真实 AWS 上端到端跑通。浏览器、Runtime v2、Gateway、Harness、查看页和 E2B
> 兼容层已实现并有单元测试，但没有对真实 AWS 运行过。详见 [README.md 的 Verification status](README.md#verification-status)。

## 它解决什么问题

AgentCore 提供了构件。把这些构件交给很多人使用的 agent，还剩下最难的部分：

- **谁在调用？** agent 代表用户，或者以自己的身份行动。AgentCore 各组件的认证方式不同：
  三个只认 IAM，三个可以自己验 JWT。
- **这个箱子是谁的？** 会话要按用户和 agent 隔离，要计入配额，副本在创建到一半时崩溃也要能回收。
- **什么东西会流出去？** CDP 地址等于浏览器的完全控制权。Live View 地址拿到就能用。
  箱子里的端口返回的是不可信的网页内容。
- **谁做了什么？** 每个动作都要能在你的日志和 CloudTrail 里追到人。

agentbox 把这些问题回答一次，对每项能力、每个入口都用同一种方式。

## 核心设计

1. **身份只来自 JWT。** 每个请求带一个授权服务器签发的访问令牌。所有接口、工具参数和消息里都没有
   `user_id`、`org_id`、`tenant` 这类字段，被提示注入的 agent 没有任何字段可改。agentbox 是纯资源
   服务器：不做登录，不存用户，没有令牌端点。
2. **声明怎么用由配置决定。** 每个签发方一段配置，说明哪些声明是租户边界、归属、策略标签、AWS
   会话标签和配额键。新增一种属性只改配置，不改代码。
3. **scope 封顶，Cedar 判定。** 令牌的 `scope` 是一次调用的上限，Cedar 策略在这个范围内判定。
   默认拒绝，`forbid` 优先。
4. **每个资源都有归属键。** 由签发方、租户、主体类别、主体和代为操作的 agent 算出。别人的箱子返回
   `404`，与不存在没有区别。
5. **入站令牌不往下传。** 每一跳拿到的是用 KMS 重新签的、只对那一跳有效的短期令牌。AWS 能看见是谁
   在调用：带会话标签和来源身份的角色会话（进 CloudTrail），或由 Gateway、Harness 自己验的 JWT。
6. **危险的地址留在内部。** CDP 走 agentbox 的 WebSocket 代理，AWS 的地址不外发。Live View 地址
   只交给在查看页登录并确认的人，不会进入模型能读到的任何文本。箱内端口从独立的沙箱域名提供。

完整设计和每项决定的理由见 [`docs/architecture.zh.md`](docs/architecture.zh.md)。

## 目录

| 路径 | 内容 |
|---|---|
| `protos/` | `agentbox.v1` 公共接口，唯一依据 |
| `backend/` | agentbox 服务（Go）。`internal/tools/` 下每项能力一个子目录：`box`、`browser`、`search`、`toolset`、`agent`；`internal/entry/` 下每个入口一个子目录：`mcp`、`a2a`、`shell`、`ports`、`e2b` |
| `viewer/` | 查看页：独立的小应用，用户登录并确认后观看浏览器 |
| `images/base/` | 自定义 Runtime v2 环境的基础镜像和箱内守护进程 `boxd` |
| `images/desktop/` | 自定义环境示例：按 E2B Desktop 的做法搭的 Linux 桌面（Xvfb、Xfce、x11vnc、noVNC），用 `sanddesk` 命令操作，经箱子端口观看 |
| `sdk/` | 薄 SDK：Go、Python、TypeScript |
| `examples/` | MCP 客户端配置、快速上手、Cedar 策略示例 |
| `charts/` | Helm chart |
| `deploy/` | CloudFormation：KMS 密钥、OIDC 提供方和 IAM 角色 |
| `docs/`、`reference/` | 设计文档，以及支撑它们的调研资料 |

## 上手、配置、部署

命令、配置项、MCP 工具清单、错误码和部署步骤见 [README.md](README.md)。部署顺序和参数见
[`deploy/README.md`](deploy/README.md)，日常用法见 [`docs/usage.md`](docs/usage.md)。

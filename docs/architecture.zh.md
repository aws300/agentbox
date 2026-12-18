# Serverless Agent Box by AWS（agentbox）架构设计

| | |
|---|---|
| 状态 | 首版已实现，六项能力都在真实 AWS 上端到端跑通过。验证状态见 `../README.md` 的“Verification status”，未验证的假设见 §12，实现与设计的差异和已知缺口见 §14 |
| 日期 | 2026-12-16 |
| 读者 | 要实现、接入或评审 agentbox 的人 |
| 相关文档 | `e2b-compat-evaluation.zh.md`（E2B 协议兼容评估）、`usage.md`（用法和运维） |

本文回答四个问题：

1. agentbox 是什么，包了 AgentCore 的哪些能力。
2. 任何 agent 怎么带着身份调用它，而接口里不出现用户 ID、部门 ID 这类字段。
3. CDP 和 Live View 地址怎么安全地交给调用方。
4. Workload Authorization Grant（WAG）和 AgentCore Identity 各自用在哪里。

文中的 AWS、IETF 事实取自 2026-12-15、12-16 读到的官方文档和草案（§13），原件存在 `reference/sources/`。没有实测过的假设都标了"待验证"，汇总在 §12。

---

## 1. 结论先行

| 问题 | 结论 |
|---|---|
| agentbox 是什么 | 一个独立部署的服务。它把 AgentCore 的 Code Interpreter、Runtime v2、Browser、Web Search、Gateway、Harness 包成一组统一的能力，任何 agent 用 MCP、HTTP、A2A 或 WebSocket 接入。 |
| 调用方怎么表明身份 | 每个请求只带一个 JWT 访问令牌（`Authorization: Bearer`）。所有接口都没有用户、部门、租户这类字段。 |
| 身份信息有哪些 | agentbox 不规定。令牌里有什么声明由签发方决定；agentbox 用一份配置说明哪些声明用于隔离、策略、配额和审计。新增一种身份属性只改配置和策略，不改接口和代码。 |
| 令牌谁签发 | 授权服务器。agentbox 只验证令牌：不做登录，不存用户，不注册客户端。 |
| WAG 用在哪里 | 用在授权服务器。无人值守的 agent 用托管平台签发的断言向授权服务器换取自己的访问令牌。代表用户的调用走用户委托。agentbox 自己从不接受 WAG 断言，接入条件见 §5.8。 |
| AgentCore Identity 有用吗 | 用在下游：让 Gateway、Harness、Runtime 自己再验一遍身份，让 Gateway 的策略读到声明，让箱子里的代码按用户取第三方凭证。它不能代替授权服务器。 |
| CDP 和 Live View 地址 | CDP 默认走 agentbox 的 WebSocket 代理。MCP 只返回查看页链接。用户通过验证后，查看页才取得短期 Live View 预签名地址。 |
| 要不要兼容 E2B | 不做主协议。箱内协议采用 E2B 的 envd 接口；E2B 兼容层放在第三期，只做子集。依据见 `e2b-compat-evaluation.zh.md`。 |
| 最大的风险 | 四项没实测的假设：用转签令牌换带标签的 AWS 凭证、AgentCore 接受 agentbox 作为令牌签发方、Live View 能不能只看不操作、原版 envd 在 Runtime v2 上能不能启动命令。见 §12。 |

第一期以一次用户委托调用验收。两个 agentbox 副本在同一归属下创建同名 `code` 箱子，应当只得到一个会话，并能从 AWS 审计记录查回发起人。

---

## 2. 范围

**要做的**

- 把六项 AgentCore 能力包成一组与具体 agent 框架无关的接口。
- 一种身份传递方式：只认 JWT，声明内容不写死。
- 对外暴露面的安全设计，包括 CDP 和 Live View 地址。

**不做的**

- 不自建身份系统。登录和令牌签发都交给授权服务器。
- 不用 Runtime Instances，只用 Runtime v2。
- 不做模型推理，不替 agent 框架跑 agent 循环。唯一的例外是 Harness，它本身就是托管的 agent 循环。
- 不重新实现浏览器操作工具（点击、输入等）。agent 用自己的 Playwright 或 Browser Use 连 CDP 地址。
- 第一版没有控制台界面。

---

## 3. 能力一览

| agentbox 的叫法 | 用途 | 背后的 AgentCore 组件 | 对外入口 |
|---|---|---|---|
| 箱子（Box），环境 `code` | 跑 Python、JS/TS 和 shell 命令 | Code Interpreter | MCP、HTTP |
| 箱子（Box），自定义环境 | 跑自带二进制的程序，镜像自定 | Runtime v2 | MCP、HTTP、终端 WebSocket、端口地址 |
| 浏览器（Browser） | 操作网页 | Browser | HTTP、MCP、CDP WebSocket、Live View |
| 搜索（Search） | 搜索网页 | Web Search | MCP、HTTP |
| 工具集（Toolset） | 调用由企业 API 转成的工具 | Gateway + Policy | MCP |
| 托管 agent（Agent） | 调用一个配置好的 agent | Harness | A2A、MCP、HTTP |

两个贯穿全文的词：

- **环境**：管理员定义的一份命名配置，决定后端、镜像、网络和资源规格。调用方只能按名字选环境，不能在请求里自己指定网络或镜像。
- **主体**：一次请求背后的身份，完全由令牌得出，包含签发方、`sub`、可选的 `act`（代为操作的 agent）和令牌里的全部声明。

---

## 4. 总体架构

```mermaid
flowchart LR
    Auth["授权服务器"] -->|签发访问令牌| Client["agent 和 SDK"]
    Client --> Entry["MCP / HTTP / A2A / WebSocket"]
    subgraph Box["agentbox"]
        Entry --> Check["验签、归属、scope、Cedar"]
        Check --> Adapter["能力适配器"]
        Check --- State[("Redis · 会话、配额、票据")]
        Check --> Audit["审计"]
        Adapter --> Audit
        Adapter --> Relay["KMS 转签"]
    end
    Relay -->|STS 专用 JWT| STS["AWS STS"]
    STS -->|带标签的临时凭证| Adapter
    Adapter -->|SigV4| IAM["Code Interpreter、Browser、Web Search、IAM 模式的 Runtime v2"]
    Relay -->|目标专用 JWT| JWT["Gateway、Harness、JWT 模式的 Runtime v2"]
```

1. 验证签发方、签名、受众和有效期（§5.3）。
2. 按签发方配置得出分区、归属、策略标签和配额键（§5.4）。
3. 在当前归属下定位已有资源，检查本次动作所需的 scope 和 Cedar 策略（§5.6）。
4. 判定通过后，创建操作先在 Redis 预留名额（§6.1），适配器再取该主体的下游凭证（§5.7）。
5. 记录授权结果及下游请求 ID（§8.3）。

---

## 5. 身份模型

### 5.1 四条规则

1. **身份只来自验证过的令牌。** 请求头、请求体、URL 里的任何字段都不代表身份。没验证过的 JWT 不代表任何人。
2. **接口不认识任何身份属性。** 接口定义和代码里没有"用户""部门""租户"这些概念，只有主体和它带的一组声明。
3. **入站令牌不往下传。** 交给下一跳的是 agentbox 重新签的、只对那一跳有效的令牌。
4. **agentbox 不是身份系统。** 它不登录、不存用户、不发客户端凭证、没有令牌端点。

### 5.2 令牌从哪里来

agentbox 在授权服务器登记为一个 API，标识是它的地址，例如 `https://agentbox.example.com`。授权服务器为它签发的令牌，`aud` 都是这个标识。

| 调用方 | 怎么拿令牌 | 令牌里是谁 | 接入条件 |
|---|---|---|---|
| 有人在场的 MCP 客户端 | 通过受保护资源元数据（RFC 9728）找到授权服务器，用授权码和 PKCE 申请面向 agentbox 的访问令牌 | 用户 | 签发方已登记，具体客户端兼容性见 §12 第 12 项 |
| agent 平台代表用户执行任务 | 在普通租户项目做令牌交换（RFC 8693），指定 agentbox 为目标 API | 用户及受委托的 agent | 需要有效委托和可用于该部署的分区声明 |
| 无人值守的 agent | 向授权服务器提交托管平台签发的 WAG 断言，以 agentbox 的 API 标识作为 `resource` | 工作负载本身 | 授权服务器须支持 WAG。目标租户须登记提供方并授予所需 scope，实际接入待联调（§5.8） |
| 使用普通 `client_credentials` 访问令牌的程序 | 向授权服务器申请机器令牌 | 没有主体：部署所用的授权服务器在这一流程省略 `sub` | 缺少稳定主体，agentbox 返回 401。API 受众、请求里的客户端名和令牌流水号都不能充当归属 |
| 自定义 SDK | 通过回调提供上述可接入的访问令牌 | 随签发流程而定 | 与 MCP、HTTP 使用同一套校验 |

下面是一个授权服务器签发的委托令牌的载荷示例。域名、标识和值仅用于说明。

```json
{
  "iss": "https://auth.example.com",
  "aud": "https://agentbox.example.com",
  "sub": "u_8f3k2",
  "act": { "kind": "agent", "sub": "2097693221884055552", "project_id": "team-a" },
  "scope": "box:use browser:use search:use",
  "project_id": "team-a",
  "exp": 1797340500,
  "iat": 1797340200,
  "jti": "5b1c..."
}
```

示例里的委托令牌没有 `organization_id`、`departments` 或 `groups`。令牌带哪些声明由授权服务器决定：工作负载访问令牌可能只带项目和工作负载标识，某些用户令牌带部门，类型是字符串数组。部署必须按本身要求的租户边界选择映射（§5.4）。

令牌里的 `scope` 界定本次授权的上限。每个 scope 覆盖的动作见 §5.6。

### 5.3 agentbox 验证什么

每个请求按以下顺序检查。凭据不合格返回 401，验证所需服务不可用返回 503。

1. 按 `iss` 精确匹配已登记的签发方。
2. 从登记的 JWKS 或登记的发现文档引用的 JWKS 取公钥。发现文档的 issuer 必须与登记值完全相同。令牌头不能指定公钥来源。
3. 用登记的非对称算法和对应公钥验证签名。前两步读取的标识只用于选择验签配置。
4. 确认 `aud` 包含 agentbox 自己的标识。
5. 检查 `iat`、`exp` 和出现的 `nbf`。与当前时间比较时允许 60 秒时钟误差，签发时的总寿命必须满足 `0 < exp - iat <= max_token_ttl`。
6. 按签发方登记的规则校验令牌用途。有的授权服务器在授权码流程里签发的 ID 令牌与访问令牌同受众，前者带已签名的 `at_hash`。登记规则须排除这种 ID 令牌，并要求符合已接入流程的主体结构。遵循 RFC 9068 的签发方校验访问令牌的 `typ`。WAG 断言一律拒绝。
7. 按 §5.4 映射必需的分区和主体字段。按已验签的签发方检查令牌及主体的撤销记录，名单不可读时返回 503。

验证通过后只向后续步骤传主体和授权上下文。令牌关联记录使用签发方与 `jti` 的摘要。已接入的签发方可省略 `jti` 时，改用签发方与已验签令牌的摘要。原始令牌不进日志。

第一期的 Bearer 入口对带 `cnf.jkt` 的访问令牌返回 401。这类令牌绑定了调用方密钥，资源服务器须验证每次请求的 DPoP 证明才能放行。DPoP 接入排在第四期（§11）。[RFC 9449 §7.1](https://www.rfc-editor.org/rfc/rfc9449.html#section-7.1)

### 5.4 声明映射

每个签发方有一份配置。下面以**一个授权项目只服务一个租户**的联调环境为例。只有管理员确认项目就是租户边界后，才可采用这份映射。一个项目内还需按组织隔离的部署必须要求组织声明，缺失就拒绝，不能回退到项目或公共分区。

```yaml
issuers:
  - name: team-a
    issuer: https://auth.example.com
    discovery: https://auth.example.com/.well-known/openid-configuration
    audience: https://agentbox.example.com
    algorithms: [RS256]
    max_token_ttl: 1h
    access_token: {absent: [at_hash, cnf.jkt]}

    partition: [project_id]
    owner: {subject: sub, actor: act.sub}
    principal_kinds:
      user: {absent: [act, workload]}
      delegated: {equals: {act.kind: agent}, required: [act.sub], absent: [workload]}
      workload: {required: [workload.iss, workload.sub, workload.idp], absent: [act]}
    attributes:
      dept: {claim: departments, type: string_set}
    aws_tags: {Project: project_id}
    quota_key: [project_id]
```

| 映射 | 作用 |
|---|---|
| `partition` | 以验签后的签发方和所有必填分区值定位租户。值缺失、为空或类型错误时拒绝。 |
| `owner`、`principal_kinds` | 主体必须是非空字符串。已验签的声明须恰好命中一类，必需的身份值均为非空字符串。委托必须带合法的行为者。 |
| `attributes` | 只把列出的声明交给策略。可选值缺失就省略标签，类型错误就拒绝。例中的部门按字符串集合处理。 |
| `aws_tags` | 只将列出的标量投射到 AWS 会话标签。 |
| `quota_key` | 在本分区按配置的必填值计量。没有配置更细的维度时按分区计量。 |

要支持"成本中心"这样的新属性，只需要签发方把它放进令牌，再在这里加一行，接口和代码都不动。

### 5.5 归属与隔离

- **归属键**取已验证的签发方、分区值、主体类别、主体值及可选的行为者。用带类型和长度的固定顺序元组编码后取摘要，保留字符串原值，为缺席的行为者单设标记。两个签发方即使用了相同的项目号和主体号，也各自命中自己的资源。查询、列表、具名创建和票据绑定都复用这套键。
- **箱子的名字只在归属键内有效。** 同归属、同名、同创建参数的重试复用现有箱子。并发、参数冲突和停止后的规则见 §6.1。
- **隔离的粒度等于 agent 身份的粒度：**

| 令牌里的身份 | 隔离到 |
|---|---|
| 只有用户 | 这个用户的全部资源 |
| 用户 + 平台级 agent | 这个用户在这个平台上的资源 |
| 用户 + 每个项目或会话一个 agent 身份 | 每个项目或会话各自隔离 |
| 无人值守的工作负载 | 同一签发方和分区内，归属于这个工作负载主体的资源 |

完整归属相同的两个对话具有相同的服务端权限。128 位随机箱子 ID 和没有选箱参数的 `/mcp/boxes/{box_id}` 可以防止模型误选。持有同一主体访问令牌的宿主仍能从通用入口访问同归属的箱子。需要会话间强隔离时，签发方须提供可区分的主体或委托身份。

### 5.6 策略

策略用 Cedar 写，由 agentbox 内置的引擎（`cedar-go`）执行。默认拒绝，`forbid` 优先。选 Cedar 是因为 AgentCore 的 Policy 用的是与它兼容的 Dogwood，读声明的写法相同（`principal.getTag(...)`），两边可以共用一套词汇。

所有入口共用下表。把访问令牌的 `scope` 按空格拆开，逐项精确匹配。缺少所需 scope，即使 Cedar 允许也返回 403。操作已有箱子时，策略中的环境取自该箱子的创建记录。

| 所需 scope | Cedar 动作 |
|---|---|
| `box:use` | `box:create`、`box:stop`、`box:exec`、`box:files`、`box:shell`、`box:export`、`box:port`（经沙箱域名访问箱内端口） |
| `browser:use` | `browser:start`、`browser:stop`、`browser:profile` |
| `browser:cdp` | `browser:automate`、`browser:direct`（直连还需环境显式开启） |
| `browser:view` | `browser:view`（查看页及兑换）、`browser:control`（切换人机控制） |
| `search:use`、`toolset:use`、`agent:use` | 分别对应 `search:query`、`toolset:call`、`agent:invoke` |

示例：

```cedar
// 已满足 box:use 的主体可使用默认环境
permit(principal,
       action in [Action::"box:create", Action::"box:stop", Action::"box:exec", Action::"box:files"],
       resource == Environment::"code");

// 示例签发方把部门映射为字符串集合
permit(principal,
       action in [Action::"box:create", Action::"box:stop", Action::"box:exec", Action::"box:files"],
       resource == Environment::"media")
when { principal.hasTag("dept") && principal.getTag("dept").contains("d_17") };

// 任何人都不能拿到直连 AWS 的 CDP 地址
forbid(principal, action == Action::"browser:direct", resource);
```

实现比 Cedar 的默认行为多两条限制，都偏向拒绝。`forbid` 策略的条件求值出错时拒绝请求。策略头里出现未知动作、未知主体或资源类型时服务拒绝启动。

`tools/list` 按当前 scope、策略和已绑定环境过滤。实际调用（含直接发来的 `tools/call`）重新执行同一套检查。

### 5.7 把身份带到 AWS

AgentCore 的六个组件对身份的支持分两类（已核实）：

| 组件 | 入站认证 | 能自己验 JWT 吗 |
|---|---|---|
| Code Interpreter | 只有 IAM | 不能 |
| Browser | 只有 IAM；数据流用 SigV4 头或预签名地址 | 不能 |
| Web Search API | 只有 IAM | 不能 |
| Runtime v2 | IAM 或 JWT，每个 Runtime 二选一 | 能 |
| Harness | IAM 或 JWT | 能 |
| Gateway | IAM、JWT 或交给下游 | 能，Policy 还会把声明变成主体的标签 |

所以身份分三层往下带：

| 层 | 含义 | 适用组件 | 做法 |
|---|---|---|---|
| 0 | agentbox 自己执行归属、策略、配额、审计 | 全部 | §5.3 – §5.6 |
| 1 | AWS 能看见是谁 | Code Interpreter、Browser、Web Search、用 IAM 的 Runtime | 调 AgentCore 用的 IAM 会话带会话标签和来源身份。CloudTrail 能追到人，IAM 策略能按标签写条件 |
| 2 | AWS 自己再验一遍 | Gateway、Harness、用 JWT 的 Runtime | 下游组件校验 agentbox 签的转签令牌 |

**转签令牌**

转签令牌是 agentbox 用 KMS 里的非对称密钥签的 JWT。它只做一件事：把已经验证过的身份，为某一跳重新表述一遍。

```json
{
  "iss": "https://agentbox.example.com/relay",
  "aud": "gateway-example",
  "sub": "p_e940a7ce",
  "act": { "sub": "a_490b" },
  "scope": "toolset:call",
  "iat": 1797340240,
  "exp": 1797340500,
  "jti": "relay-example-1"
}
```

- 示例为一次委托调用。主体标识按分区、主体和下一跳导出，只签入该跳需要且已获准的范围和映射属性。自定义属性不能覆盖保留声明。工作负载以自身身份调用时省略行为者。集合在 Gateway 侧的表示按 §12 第 5 项验收。
- 它不是第二套身份系统：没有登录，没有用户库，没有令牌端点，agent 永远拿不到它。agentbox 只公开一份发现文档和 JWKS，供 AWS 验签。
- 思路与 OAuth 工作组的 Transaction Tokens 草案相同：在一个信任域内，用短期令牌逐跳传递身份。

**不直接转发入站令牌的原因**

- 入站令牌的受众是 agentbox。让下游也接受它，等于允许 agent 绕过 agentbox 直接调用 Gateway 或 Harness，agentbox 的配额和审计就落空了。
- 转签令牌每跳一个受众，到期时间取入站令牌到期时间与当前时间加 5 分钟的较早值。用户令牌的剩余寿命为零时，拒绝发起新的下游调用，包括使用已缓存凭证的调用。

**第 1 层的做法（待验证）**

1. agentbox 签一个受众为 `sts.amazonaws.com` 的转签令牌，里面带 AWS 规定的两个声明：`https://aws.amazon.com/tags`（会话标签，来自 `aws_tags`）和 `https://aws.amazon.com/source_identity`（来源身份）。
2. 用它调用 `AssumeRoleWithWebIdentity`，明确请求 900 秒的角色会话。`SourceIdentity` 取完整归属键的不透明摘要，审计也记这个值。AWS 会在整个角色会话中保留它。[来源身份](../reference/sources/aws-iam/id_credentials_temp_control-access_monitor.md)
3. 凭证只缓存在 Pod 内存中。缓存键包含目标角色 ARN、归属键、`SourceIdentity`、完整且排序后的会话标签和实际会话策略的摘要。任一项不同就重新换证。每次命中前仍要验证本次请求、撤销状态、scope 和策略。缓存最迟随 STS 返回的凭证到期，生命周期上限为 15 分钟。

IAM 侧的信任策略大致如下：

```json
{
  "Effect": "Allow",
  "Principal": { "Federated": "arn:aws:iam::<account>:oidc-provider/agentbox.example.com/relay" },
  "Action": ["sts:AssumeRoleWithWebIdentity", "sts:TagSession", "sts:SetSourceIdentity"],
  "Condition": { "StringEquals": { "agentbox.example.com/relay:aud": "sts.amazonaws.com" } }
}
```

这样做有一个附带的好处：agentbox 的 Pod 角色只有 `kms:Sign` 权限，本身调不了 AgentCore。任何忘了带身份的代码路径都会直接失败。它防的是代码漏传身份，防不了 Pod 被完全攻破。

如果 OIDC 路径实测不通，备选方案需要调整 IAM 部署，允许 Pod 角色仅对指定数据面角色调用 `AssumeRole` 并传标签及来源身份。此时信任的是 Pod 填写的值。运行中换证失败直接报错，不能自动改用 Pod 凭证执行业务操作。

限制（已核实）：会话标签最多 50 个，每个值不超过 256 个字符。

### 5.8 WAG 用在哪里

**它是什么（已核实，草案 -02）**

- WAG 是 RFC 7523（JWT 授权凭据）的一个用法约定，不定义新的授权类型。
- 托管 agent 的平台有一个"工作负载身份提供方"。它签一个短期 JWT，`typ` 是 `oauth-wag+jwt`，`sub` 是 agent 标识，`aud` 是授权服务器的签发方标识。
- agent 把它交给授权服务器的令牌端点（`grant_type` 为 `jwt-bearer`，并用 `resource` 指明要访问的 API），换到访问令牌。
- 授权服务器只需要对这个平台登记一次：签发方标识、公钥、可选的租户声明、把平台的声明映射成权限的本地策略。之后没见过的 agent 也直接接受，不用逐个注册客户端。
- 不发刷新令牌。agent 标识不透明、不可变、不重新分配，资源方只能整串比较，不能解析。

**它的状态**

- 个人草案，还不是 OAuth 工作组的正式项目。-00 版是 2026-08-03，-02 版是 2026-11-02。主编来自 Anthropic，联署作者来自 OpenAI、Okta、Defakto Security、Ping Identity。
- -00 到 -02 之间改动很大：`typ` 头是后加的，`aud` 的规则和章节结构都变过。
- 草案自己列的未决问题：要不要持有证明（现在是不记名凭据）、`jti` 防重放是否强制、agent 归属于谁。

**它不管什么**

草案 -02 的摘要将范围限定为工作负载以自身身份访问。代表用户的授权需另行建立，工作负载令牌不能凭空得到用户或部门权限。[草案原文](../reference/sources/wag/draft-carleton-workload-authz-grant-02.txt)

**放在本方案的哪里**

| 位置 | 做法 | 状态 |
|---|---|---|
| 工作负载身份提供方 | 托管平台为 agent 签发短期断言，受众是目标租户的授权服务器 | 接入方所用提供方的签发和登记待联调 |
| 授权服务器的令牌端点 | 授权服务器校验断言和登记策略，签发受众为所请求 API 的访问令牌 | 取决于授权服务器是否支持 WAG。agentbox 不参与这一步 |
| 用户委托 | agent 平台用客户端凭证证明行为者，以用户令牌申请委托访问令牌 | 与 WAG 相互独立。两者的组合不在草案范围内，由授权服务器另行设计 |
| agentbox | 验证面向本服务的访问令牌，按工作负载主体和 scope 授权 | 已实现：原始 WAG 断言返回 401。尚未用真实的工作负载访问令牌联调（§12 第 9 项） |

提供方由租户管理员在授权服务器登记：密钥来源、可访问的 API 和 scope。授权服务器停用某个工作负载后，它不能再取新令牌；已签发的访问令牌在过期前仍然有效，需要立即失效时用 agentbox 的撤销名单（§5.3 第 7 步）。

授权服务器若签发绑定调用方密钥的访问令牌（DPoP，带 `cnf.jkt`），agentbox 的 Bearer 入口按 §5.3 拒绝，直到第四期接入 DPoP 验证。

**对 agentbox 的实际好处**

授权服务器为同一登记下的同一工作负载签发稳定的主体标识。agentbox 按 §5.5 的归属键隔离资源，配额按管理员配置的维度计量。代表用户的任务继续按委托令牌里的用户和行为者区分。

**为什么不让 agentbox 自己接受 WAG**

那样 agentbox 就成了授权服务器，违反"不建第二套身份系统"的规定。WAG 的设计目标也是只改授权服务器的令牌端点，资源方照旧信任自己的授权服务器。

**agentbox 为它预留的两条规则**

- 直接拿 WAG 当访问令牌的请求一律拒绝（§5.3 第 6 步）。
- agent 标识按不透明字符串整串比较，不解析其中的结构。

### 5.9 AgentCore Identity 用在哪里

| 能力 | 用不用 | 用途 |
|---|---|---|
| 入站 JWT 校验器（Runtime、Harness、Gateway 通用）：发现地址、允许的受众、客户端、范围、必须满足的自定义声明 | 用 | 校验转签令牌，即第 2 层 |
| Policy 的主体标签：JWT 的声明成为 `AgentCore::OAuthUser` 的标签 | 用 | 工具集的细粒度授权（§6.4） |
| 工作负载访问令牌、凭证提供方、代表用户的令牌交换（支持 RFC 8693 和 RFC 7523 两种方式） | 以后用 | 箱子或 Harness 里的代码按用户取第三方服务的凭证，代码接触不到客户端密钥 |
| IAM for agents（预览）：给 Runtime 一个 SPIFFE 形式的身份，资源策略可以按 agent 放行，CloudTrail 记录在 `onBehalfOf` 里 | 以后用 | 自定义环境访问 S3 等 AWS 资源时，按箱子区分 |
| `X-Amzn-Bedrock-AgentCore-Runtime-User-Id` 请求头 | 不用 | AWS 不验证这个字符串，违反规则 1 |
| 把 AgentCore Identity 当授权服务器 | 不用 | 它不给第三方 agent 签发访问令牌，也不接受 WAG |

---

## 6. 各能力的设计

### 6.1 箱子（Code Interpreter 与 Runtime v2）

两种后端对调用方是同一组操作，后端由环境决定。

| | 环境 `code` | 自定义环境 |
|---|---|---|
| 后端 | Code Interpreter | Runtime v2 |
| 镜像 | AWS 固定 | 自己的容器，不超过 10 GB |
| 资源 | 2 vCPU / 8 GB，10 GB 磁盘 | 默认 2 vCPU / 8 GB，最高 8 vCPU / 32 GB |
| 带状态的代码执行 | 有（Python、JS/TS） | 环境配了 `runtime.code` 才有，只有 Python（见下面“自定义环境里执行代码”） |
| 命令执行 | 有 | 有，单条最长 3600 秒 |
| 命令的标准输入 | 无 | 有，要镜像里有 `boxd`（`BoxService.ExecuteCommandStream`） |
| 交互终端 | 无 | 有，每次连接最长 1 小时，每个 Runtime 同时最多 10 个 |
| 文件读写 | 有 | 有，靠镜像里的守护进程 |
| 访问箱内端口 | 无 | 有，经会话端点。最多 5 组，端口在 8000 到 12000 之间 |
| 持久化 | 会话内有效 | 会话存储（预览，1 GB），或挂 S3 |
| 最长会话 | 8 小时 | 8 小时 |

设计要点：

- **一个环境对应一个 AgentCore 资源**（一个解释器或一个 Runtime），一个箱子对应其中一个会话。
- **分开三个标识。** 对外的 `box_id` 由 agentbox 随机生成。Code Interpreter 的创建幂等令牌 `clientToken` 也由 agentbox 生成，创建成功后保存 AWS 返回的 `sessionId`。Runtime v2 的 `runtimeSessionId` 由 agentbox 生成并保存。后续 AWS 请求只读取服务端记录，调用方给的箱名不作下游标识。[创建解释器会话](../reference/sources/aws-agentcore-api/API_StartCodeInterpreterSession.md) · [调用 Runtime](../reference/sources/aws-agentcore-api/API_InvokeAgentRuntime.md)
- **网络是环境的属性。** 默认环境没有出网。需要公网或 VPC 的，管理员另建环境，由策略决定谁能用。
- **箱内协议采用 E2B 的 envd 接口**（进程服务、文件系统服务、`/files`）。首版实现走了下一条里的第一条退路：基础镜像里只有一个进程 `boxd`（`images/base`），它既满足 Runtime 的容器约定，也自己实现 envd 接口的子集。`/init`、`Process/Connect`、`Process/StreamInput` 和文件监听没有实现。`boxd` 的文件接口限制在工作区（`/workspace`）；镜像可以用 `BOXD_EXTRA_FILE_ROOTS` 另外指定目录，那里只能读和删普通文件，默认没有，桌面镜像指定了 `/tmp`。命令随调用结束；只有经 E2B 入口启动的命令在调用方断开后继续运行（`boxd` 0.4.0，按 envd 的做法，到命令的超时、被杀或箱子结束为止）。`boxd` 是容器的 1 号进程，0.5.0 起回收已结束的孤儿进程。三项的细节在 `images/base/README.md`。环境也可以不带守护进程，命令和文件都走 `InvokeAgentRuntimeCommand`（配置项 `runtime.daemon: command`，默认）。理由见 `e2b-compat-evaluation.zh.md` §6.2。
- **自定义环境里执行代码**（boxd 0.8.0 起）：环境写了 `runtime.code.python.command`（例如 `[python3]`）后，这个环境的箱子也能执行代码，能力里 `execute_code` 为真。做法是 `boxd` 为每个箱子留一个 Python 进程，每次调用把代码交给它执行，所以变量和导入在多次调用之间保留，和 Code Interpreter 一样。代码随请求经管道传入，不写文件，工作目录里不会多出东西。进程以箱子用户运行，起始目录就是命令的起始目录（挂载了共享目录时是 `/workspace`）。单次调用有时限（`runtime.code.timeout`，默认 300 秒，最长 1 小时），到时先中断代码，状态保留；3 秒内停不下来才杀掉进程，下次调用换新进程。单次输出最多 8 MiB。同一个箱子的调用排队执行。进程只在执行代码时算箱子在忙，空等不算，所以不影响空闲回收；箱子停止或落盘前它随其他进程一起结束。其他语言返回 `FAILED_PRECONDITION`，原因词 `language_not_supported`；镜像里没有解释器返回 `interpreter_not_available`。与 Code Interpreter 的差别列在 [`usage.md`](usage.md)“Code in a custom image”。
- **挂载的工作目录**（boxd 0.6.0 起；0.7.0 起支持停止前落盘）：`/workspace` 默认是箱子自己的磁盘。创建箱子的初始化请求可以带一个 EFS 访问点和一份只对这个访问点有效的临时凭证，镜像把它挂到 `/workspace`，读写立即和其他挂同一访问点的客户端互通。镜像的 1 号进程是 `boxd-init`，以 root 运行，只做这一次固定的挂载；`boxd` 和箱内所有命令仍是 uid 1000，没有任何特权，不能卸载、重挂或挂别的访问点。一个箱子只在第一次初始化时决定挂不挂、挂哪个，之后不能改。挂载失败时初始化返回带错误码的结果，不会退回本地目录。Runtime 仍是公网模式，挂载经 EFS Endpoints 的 443 端口。请求格式、错误码、哪些程序以 root 运行、凭证放在哪里，见 `images/base/README.md` 的“A mounted workspace”。agentbox 一侧怎么决定挂哪个访问点，见下面的“挂载授权”。
- **已知风险**：AWS 的示例注明原版 envd 目前在 V2 上启动不了命令。跑不通时有两条退路：自己实现同一份接口定义的子集；或者命令改走 `InvokeAgentRuntimeCommand`，它不需要守护进程，但没有进程句柄和标准输入。
- **会话端点**（已核实）：创建 Runtime 时用 `allowedPorts` 声明端口，每个会话得到一个地址，其他端口写成 `https://<端口>--<会话端点ID>.<服务域名>`。支持流式、gRPC 和 WebSocket。每个请求都要 SigV4 或 JWT 认证，只有公网入口。
- **箱内端口对外的地址**由 agentbox 代理给出，放在独立于主域名的沙箱域名下，因为端口返回的是不可信的网页内容。默认必须带令牌访问。主机名有两种形式：`<端口>-<箱子ID>.<沙箱域名>`（配置项 `server.sandbox_domain`，推荐，沙箱域名应是独立的注册域），或 `<端口>-<箱子ID><后缀>`（配置项 `server.sandbox_suffix`，例如 `-abx.example.com`）。后缀形式只占一级标签，可以复用上级域名已有的通配证书，代价是箱内内容与上级域名下的其他站点同站，会收到 `Domain=<上级域名>` 的 cookie。E2B 兼容层只能用第一种形式。
- **端口被别的页面嵌入**默认不允许：别的来源发起的 iframe 导航和其他跨来源请求一样被拒绝。配置项 `server.sandbox_frame_ancestors` 列出可以嵌入端口的来源（只写来源，如 `https://console.example.com`，不能有路径和通配符），用于把箱子里的桌面或预览嵌进自己页面的应用。请求本身证明不了是谁在嵌它，所以规则交给浏览器执行：配置后放行 iframe 导航，并在端口的每个响应上加 `Content-Security-Policy: frame-ancestors <这些来源>`，其他页面嵌入时浏览器拒绝渲染。这一条和应用自己的策略并列，多条策略取交集，应用只能收紧不能放宽；应用的 `X-Frame-Options` 被去掉。别的来源发起的 fetch、图片、表单和 WebSocket 仍然拒绝。会话 cookie 是 `SameSite=Lax`，嵌入页必须和沙箱主机同站（后缀形式、同一上级域名），iframe 里才有会话。
- **箱子里默认没有任何令牌。** 需要让箱内程序知道调用者是谁的环境，要显式开启。开启后 agentbox 通过 Runtime 的自定义请求头，把一个受众为该 Runtime 的转签令牌传给守护进程。
- **交互终端**是接口 `BoxService.Shell`，一条双向流：第一条消息带箱子 ID 和窗口大小，之后是输入和改大小；返回输出，最后是退出。它和其他接口一样验证令牌、判定授权、记审计和指标。终端走 envd，不受 AWS 终端接口“每个 Runtime 10 个”的限制。
- **带标准输入的命令**是 `BoxService.ExecuteCommandStream`：第一条消息是命令，之后是输入、关闭输入、信号（TERM 或 KILL）。只有带 `boxd` 的环境支持（能力 `stdin`）。其他环境返回 `failed_precondition`，消息以 `stdin_not_supported` 开头，调用方改用 `ExecuteCommand`。
- **两条双向流的传输**：gRPC，或 Connect over WebSocket（Connect RFC 008，每次调用一条 WebSocket，地址就是接口路径）。浏览器和只有 HTTP/1.1 的链路用后者。令牌放在第一条消息里，不在握手请求和地址里。别的站点的页面发起的握手被拒绝，除非来源列在 `apis.webSocket.allowedOrigins`。
- **流的三个限制**：一条流最长 1 小时（`max_stream_age`）；打开后 10 秒内要发第一条消息（`first_message_timeout`）；对端 30 秒读不走一条消息就结束这次调用（`slow_reader`），发送队列最多 32 条。读得慢的客户端因此占不住内存和协程。
- **安静的终端**：AgentCore 的会话端点会把 60 秒内两个方向都没有消息的 WebSocket 正常关闭，看起来和终端自己退出一样（2026-12-18 在线上实测到）。所以 agentbox 每 20 秒给箱子发一条 `boxd` 不处理的文本消息 `{"type":"keepalive"}`，它不产生输入、输出，也不改窗口大小。打开着的终端算作箱子在使用：空闲时间从终端关闭时算起，终端最晚在流满 1 小时时关闭。带输入的命令不需要这条消息：`boxd` 的进程流自己每 30 秒发一次保活事件。
- **箱子停止时的流**：`stopping`（正在落盘）和 `stopped` 的箱子不接受新的终端和带输入的命令，和其他调用一样返回 `failed_precondition`。已经打开的流在箱子停止后结束，返回 `failed_precondition`，消息以 `box_ended` 开头。每条流每 2 秒查一次箱子的状态，流自己结束时再查一次，所以从哪个副本停止都一样，也不会把“被停止”报成“终端自己退出”。

**具名箱子的创建、重试和回收**

名字在同一归属内唯一。第一次创建记录请求选定的环境、有效超时和解析后的环境版本，随后重试沿用该版本。同名改环境或显式改超时返回 409。未命名的每次新请求都创建新箱子，客户端需要安全重试时应传同一个名字。

| 时刻 | 服务端行为 |
|---|---|
| 首次创建 | 在同一笔 Redis 原子操作中占用名字、预留一个配额名额、写入 `creating`、资源 ID 和下游创建标识。现有同名记录优先于配额检查。写成功后才发起 AWS 请求。 |
| 并发或丢失响应 | 同参数的调用共享该记录。已就绪就返回原箱子，创建中限时等候，超时返回 503 和重试时间。接替副本处理已授权的重试时沿用原参数和下游创建标识，结果未明时保留名额。 |
| 创建成功或明确失败 | 按资源 ID、状态和版本比较后更新。成功记为 `ready`。确认没有创建出会话时，原子清除本次预留并释放名额，允许重试。过期副本的回写不能覆盖新的状态。 |
| 停止或超时 | 先记 `stopping` 并拒绝新的执行，再结束下游会话（挂了工作目录的箱子先落盘，见“停止前落盘”）。创建期间收到停止也走这条路径，迟到的成功响应只用于回收。确认结束后记 `stopped` 并只释放一次名额。 |

**挂载授权（workspace grant）**

“请求只选环境，不带别的参数”这条规则有一个例外：`CreateBox` 可以带一份签名的挂载授权，指定把哪个 EFS 访问点挂到 `/workspace`。只有这一个字段，只在环境配置了 `workspace` 时生效，默认关闭。MCP 工具和 E2B 入口没有这个字段。

谁做什么：

| 角色 | 做什么 |
|---|---|
| 调用方产品 | 知道一次对话属于哪个项目。为每次创建签一份授权（ES256，最长 5 分钟，只能用一次），写明文件系统和访问点，并带上本次请求访问令牌的 SHA-256（`ath`） |
| agentbox | 按环境配置验证授权；用挂载角色换一份只能访问这一个访问点的临时凭证；交给箱子的第一次初始化；箱子存活期间定期更换凭证；停止前先让箱子落盘 |
| 箱子（`boxd-init`） | 挂载、换凭证、落盘并卸载。箱内用户接触不到凭证 |

验证顺序：格式和算法 → 签发方在环境的允许名单里 → 用该签发方的公钥验签（公钥缓存 15 分钟，取不到时最多沿用 1 小时）→ 受众 → 有效期 → `ath` 等于本次请求令牌的哈希 → 文件系统、账号、区域、挂载路径、类型、读写模式与环境配置一致 → 这份授权没有用过。任何一步不过，箱子不创建。

凭证：

| 项 | 做法 |
|---|---|
| 怎么取 | 用后台身份承担环境的挂载角色，附带一份会话策略，只允许这一个访问点。web_identity 模式用转签令牌（主体 `background`），其他模式用 `sts:AssumeRole` |
| 有效期 | 默认 1 小时（`credential_duration`） |
| 更换 | 到期前一半时间由回收任务发起，经 `InvokeAgentRuntime` 发给箱子的 `boxd-init`，用箱子自己的更换密钥认证。失败按 1 到 10 分钟退避重试并记日志，不停箱子 |
| 存在哪 | 凭证不落库。更换密钥存在箱子的记录里（Redis），落盘后删除 |
| 不记录 | 授权、凭证、更换密钥、初始化请求体都不进日志、审计和调用跟踪。审计只记“挂了哪个访问点”和结果 |

两个项目之间的隔离靠的是这份会话策略，由 AWS 检查，不靠箱子里的任何东西。

同名重试：

| 这个名字现在是 | 请求 | 结果 |
|---|---|---|
| 已就绪、挂着同一个访问点的箱子 | 带同一访问点的新授权，或不带授权 | 返回原箱子和它真实的挂载状态 |
| 已就绪、没有挂载的箱子 | 不带授权 | 返回原箱子，没有 `workspace` |
| 已就绪的箱子 | 授权指向另一个访问点，或箱子没有挂载却带了授权 | 拒绝（`workspace_grant_mismatch`），不会悄悄忽略 |
| 正在停止或已停止（名字保留 10 分钟） | 任意 | 409，和普通箱子一样。调用方换一个名字 |

响应里的 `box.workspace`（`type`、`mount_path`、`mode`）只在箱子确实挂载成功时出现。调用方只能凭 `mount_path == "/workspace"` 判断已挂载。

**停止前落盘**

挂了工作目录的箱子，任何一条结束它的路径都是“先落盘，再停会话”：

1. 记为 `stopping`，立即返回。此后拒绝新命令，仍占配额，名字仍被占用。
2. 后台让箱子落盘：`boxd-init` 结束箱内用户的进程（`SIGTERM`，3 秒后 `SIGKILL`），同步文件系统，卸载。
3. 收到“已落盘”或等待超时（`flush_timeout`，默认 120 秒，最长 300 秒）后停止会话。超时也照停，并在日志和审计里记 `workspace_flush_timeout`。

| 情况 | 做法 |
|---|---|
| 副本在落盘途中重启 | 状态在 Redis。另一个副本的回收任务接手，按箱子加租约，不会同时发两次停止 |
| 重复停止 | 成功，不重复落盘 |
| 空闲和寿命到期 | Runtime 自己到期时不会等落盘，所以 agentbox 抢在它前面：空闲上限封顶为 Runtime 空闲超时减 2 分钟，寿命封顶为 Runtime 最大寿命减落盘等待再减 2 分钟（`runtime_idle_timeout`、`runtime_max_lifetime`，默认 15 分钟和 8 小时，与 Runtime 的注册值一致） |
| 没有挂载的箱子 | 不变，直接停 |

“不丢数据”的含义：进程被停止之前已经交给内核的数据（`write()` 已返回），不管有没有 `fsync`。程序自己缓冲区里、3 秒内没写出来的不算。落盘超时、Runtime 自己崩溃或自己到期时，没写完的部分会丢。实测数字见 §12 第 26 项。

解释器会话使用服务端随机标识作下游会话名，供协调任务在指定解释器内核对。下游会话名没有唯一性保证。若创建仍可能在途，一次未查到会话不足以释放名额。幂等窗口及丢响应后的查询能力见 §12 第 18 项，超出已验证窗口只核对和回收。[AWS 创建参数](../reference/sources/aws-agentcore-api/API_StartCodeInterpreterSession.md)

Runtime v2 重试时复用已保存的 `runtimeSessionId`，镜像的初始化操作必须可重复调用。该 ID 只选择会话，不能为会话内的代码或命令去重。执行结果不明时不自动重放。[Runtime 调用接口](../reference/sources/aws-agentcore-api/API_InvokeAgentRuntime.md)

后台清理按原记录核对或停止会话，使用限于这两种操作的维护凭证，审计同时记后台发起和原归属。重发创建请求需要同归属的有效授权，且必须在记录的创建期限内。一直无法确认下游结果时，保留名额至最迟创建时刻加下游最大寿命，再核销。

停止后，在公布的创建重试窗口内保留名字和终态，重复停止原箱子成功，同名创建返回 409。窗口结束后显式创建才分配新 ID，旧 ID 不能访问新会话。

`idle_timeout` 是 agentbox 计时的空闲上限，由管理员配置封顶。Code Interpreter 的 `sessionTimeoutSeconds` 是绝对寿命，有活动也会到期。agentbox 按环境另设这项上限，在两者中较早的期限关闭，执行请求遇到过期箱子直接报告结束。[AWS 创建参数](../reference/sources/aws-agentcore-api/API_StartCodeInterpreterSession.md)

箱子的关闭有两条路：调用方主动停止，或回收任务自动停止。回收任务每 30 秒运行一次，用回收角色，不依赖调用方在线。

| 触发 | 默认 | 说明 |
|---|---|---|
| 空闲 | 15 分钟 | 活动包括：任何调用、命令执行期间、终端打开期间（没有输入输出也算）、端口请求及响应体读取期间 |
| 绝对寿命 | 8 小时 | Code Interpreter 同时作为 `sessionTimeoutSeconds` 交给 AWS |
| 停止未确认 | 退避重试 1 到 15 分钟 | 记录保持 `stopping` 并占用名额，直到下游会话必然已自行结束，再核销 |

JWT 入站的 Runtime 不接受回收角色的 SigV4 停止（已实测，§12 第 25 项）。这类箱子被回收时立即拒绝新请求，下游会话靠 Runtime 自己的空闲超时结束。

### 6.2 浏览器：CDP 与 Live View 地址

AgentCore Browser 的事实（已核实）：

- 每个会话有两条数据流。
  - 自动化流 `wss://bedrock-agentcore.<region>.amazonaws.com/browser-streams/{browser_id}/sessions/{session_id}/automation`，协议是 CDP，用 SigV4 请求头认证。
  - Live View 流 `https://…/live-view`，协议是 AWS DCV，用 SigV4 预签名地址认证，有效期最长 300 秒。
- 每个会话只能有一条自动化流和一条 Live View 流。
- Live View 既能看也能直接操作。
- `UpdateBrowserStream` 可以暂停和恢复自动化流，用于人接管输入密码。
- 每个会话 1 vCPU / 4 GB。浏览器启动时显式传会话寿命。`StartBrowserSession` 的参数参考给出的默认值是 3600 秒、上限 28800 秒。与解释器一样，agentbox 生成 `clientToken`，保存 AWS 返回的会话 ID。[浏览器创建参数](../reference/sources/aws-agentcore-api/API_StartBrowserSession.md)

**CDP 地址**

CDP 等于对这个浏览器的完全控制：读 cookie、执行任意脚本、下载文件。所以默认不把 AWS 的地址交出去。

| 模式 | 给出的地址 | 认证 | 默认 |
|---|---|---|---|
| 代理 | `wss://<agentbox>/v1/browsers/{id}/cdp` | 升级请求带访问令牌。不能设请求头的客户端，用地址里的一次性票据 | 开 |
| 直连 | AWS 的 `wss://` 地址加一组 SigV4 请求头，几分钟内有效 | 无，拿到就能连 | 关，需要 `browser:direct` |

代理模式的行为：

1. 连接时验证访问令牌，或兑换已绑定的票据。按原主体复核归属、scope 和 `browser:automate`。
2. agentbox 用带标签的 IAM 凭证连上 AWS 的自动化流，双向转发。
3. 所有副本共用每个浏览器的一份连接租约，通过 Redis 原子占用。续租失败的副本关闭旧连接，断开时只释放自己持有的租约。
4. 连接建立后按租约存活，租约上限由策略定，不随访问令牌 5 分钟过期而断开。归属者或管理员撤销时，agentbox 主动断开。
5. 每次连接和断开各记一条审计。

代理的好处：

- 每次连接都校验身份，可以随时切断。
- agent 看不到 AWS 的地址和签名。
- 以后可以在这一层过滤 CDP 方法，例如禁止读取全部 cookie。

代价是流量经过 agentbox，需要 WebSocket 长连接和相应的容量规划。

一次性票据由持访问令牌的客户端申请，绑定资源 ID、动作、归属和原授权，到期取 60 秒和原令牌剩余时间的较小值。服务端只存摘要，升级时检查撤销和资源状态并原子消费。MCP 返回的代理地址不含票据。代理与网关日志对带票据的 URL 隐去查询串。

**Live View 地址**

Live View 按浏览器控制权授权。查看请求和 AWS 预签名地址分别交付。

1. **申请查看。** MCP 工具和公共 HTTP 接口核对浏览器的完整归属及 `browser:view`。仅用户本人或其受委托的 agent 可申请。服务端记录资源 ID、原归属、该归属中的用户主体及 5 分钟有效期，返回只含随机引用的查看页链接。持有链接只能打开页面。
2. **本人确认。** 查看页有自己的 OIDC 登录，只接受经页面登录建立的会话，不接受直接带来的 Bearer 令牌。GET 和聊天预览不消费引用。用户在页面确认后，查看页后端携带该用户的访问令牌，通过双向 TLS 调用内部兑换接口。兑换时核对本人类别、签发方、分区、主体、scope 和策略，并确认浏览器仍属于申请时的完整归属。委托创建的浏览器可经此路径授权本人查看。用户标识无法可靠比对时拒绝兑换。
3. **签发。** 核对通过后原子消费引用，仅向人使用的查看组件交付 AWS 地址和视口尺寸。地址默认 60 秒有效，上限取 300 秒、用户令牌和浏览器剩余寿命的最小值。响应设置 `Cache-Control: no-store`，查看页设置 `Referrer-Policy: no-referrer`。模型可读的响应、错误、日志与追踪均不承载签名地址或可独立兑换它的票据。审计只记录申请与兑换结果。[Live View 集成](../reference/sources/aws-agentcore-devguide/browser-dcv-integration.md) · [SDK 签名时限](../reference/sources/aws-sdk-and-tools/bedrock-agentcore-sdk-python_browser_client.py)

**空闲与寿命**

浏览器默认空闲超时也是 15 分钟。只有客户端发出的 CDP 消息、连接、取地址、Live View 请求和查看页的心跳算活动，页面自己产生的事件不算。绝对寿命始终有效。AWS 已结束的会话在下次连接失败时被发现并记为已停止。

**人接管**

用户选择 `SetControl(HUMAN)` 后，服务先阻止新的 CDP 连接并请求暂停自动化流，收到暂停确认才显示已接管。仅本人经查看页可恢复 `SetControl(AGENT)`。若暂停结果不明，继续拒绝自动化连接。

人在画面里的操作直接发往 AWS，agentbox 看不到，所以查看页在打开期间每 25 秒发一次心跳（`Heartbeat`，只走内部双向 TLS 入口，校验与 `SetControl` 相同）。规则如下：

| 情况 | 处理 |
| --- | --- |
| 有心跳 | 算作浏览器的活动，无论谁在操作；不延长绝对寿命，也不重新签发地址 |
| 人接管中，90 秒没有心跳 | 回收任务把控制权交还 agent，审计记录 `control_returned_view_gone`，此后按环境的空闲上限（默认 15 分钟）计时 |
| 页面关闭，或在后台超过 2 分钟 | 页面停止发心跳；回到前台立即补发，并按应答显示“控制权已交还”，可再次接管 |
| 控制句柄 | 最后一次使用后 10 分钟内有效 |

选择交还控制权而不是停止浏览器：网络抖动只需要人再点一次“接管”，真正没人用的浏览器仍会因空闲被停止。回收角色没有 `UpdateBrowserStream` 权限，因此回收任务只改 agentbox 自己的记录并做标记；agent 下一次 CDP 连接时用自己的会话恢复自动化流。**已实测（2026-12-16，us-west-2）**：有心跳时保持人接管；停止心跳 95 秒后一次回收即交还，agent 重连后自动化流恢复，CDP 可用。

**其他**

- **Profile**（保存 cookie 和本地存储，最大 50 MB）按归属键存放，名字只在归属键内有效，不跨主体共享。
- **网络**：默认用公网模式，浏览器跑在 AWS 的网络里，碰不到我们的 VPC。网址黑白名单用自定义浏览器的托管企业策略实现，属于环境配置。
- **录制**：自定义浏览器可以把会话录到 S3 并回放，作为审计手段按环境开启。

### 6.3 搜索（Web Search）

- 调 `InvokeWebSearch`。参数有查询词、结果数（1 – 25）、域名包含与排除、发布时间范围、国家。
- 这个 API 只认 IAM，身份靠第 1 层带过去。
- 管理员可以按策略给不同主体配置不同的域名清单，agentbox 在请求发出前合并，调用方看不到清单。
- 默认每账号每秒 10 次，agentbox 按配额键限流。
- 只在六个区域可用：us-east-1、us-east-2、us-west-2、ap-southeast-2、ap-northeast-1、eu-west-1。
- 返回的网页内容一律按不可信输入标注。

### 6.4 工具集（Gateway + Policy）

- 管理员登记一个 AgentCore Gateway。它的入站认证配成 JWT，只信任 agentbox 的转签签发方，并挂上 Policy 引擎。
- agent 调用 `POST /mcp/toolsets/{name}`。agentbox 验证、判定 `toolset:call` 后，把 MCP 请求转给 Gateway，带上受众为该 Gateway 的转签令牌。
- Gateway 的 Policy 对每次工具调用再判定一次。用到的标签必须出现在该 Gateway 的转签映射里。缺少标签时，依赖该标签的工具不能放行。数组类型的映射待 §12 第 5 项验证。
- 用时序策略时，agentbox 负责生成并附带策略会话 ID。

不把 Gateway 的地址直接交给 agent 的原因：agent 只需要一个域名和一个令牌；Gateway 永远见不到 agent 的令牌；配额和审计不会被绕过。

Web Search 也可以作为 Gateway 的连接器接入。第一版直接调 API，因为少一层基础设施。

### 6.5 托管 agent（Harness）

- 管理员定义 Harness（模型、提示词、工具、可选的自定义镜像），入站认证配成 JWT，只信任转签签发方。
- agentbox 调 `InvokeHarness`：带转签令牌；会话 ID 由 agentbox 生成；请求体里用于隔离记忆的 `actorId` 由归属键导出，不接受调用方传入。
- Harness 没有原生的 A2A（已核实）。agentbox 自己实现 A2A 服务端：`/a2a/agents/{name}` 提供 agent 卡片、发送消息和流式消息。agent 卡片里的认证方式指向授权服务器。
- 没有 A2A 客户端的 agent（如 Claude Code、Codex）用 MCP 工具 `agent_invoke`。
- 同步调用 15 分钟超时，流式连接最长 60 分钟。更长的任务用 A2A 的任务状态加轮询。
- `EndConversation`（MCP 工具 `agent_end`）结束一段对话：句柄立即失效，正在运行的一轮被取消，再用与调用相同的凭证对 Harness ARN 调 `StopRuntimeSession`。JWT 入站的 Harness 只接受转签令牌（SigV4 已实测被拒，令牌方式已在线上验证，见 §12）。下游停止失败时对话照样结束，会话靠 Harness 空闲超时（默认 15 分钟）结束。A2A 没有结束上下文的方法，用同一接口传 `contextId`。

---

## 7. 接口形态

### 7.1 入口

| 入口 | 地址 | 用途 |
|---|---|---|
| MCP | `POST /mcp`、`/mcp/boxes/{box_id}`、`/mcp/toolsets/{name}` | 给 agent 用的工具 |
| HTTP | `agentbox.v1.*`（Protobuf + ConnectRPC） | 给后端、SDK、前端用 |
| A2A | `/a2a/agents/{name}` | 调用托管 agent |
| WebSocket | `/v1/browsers/{id}/cdp` | CDP |
| Connect over WebSocket | `/agentbox.v1.BoxService/Shell`、`/agentbox.v1.BoxService/ExecuteCommandStream` | 交互终端、带标准输入的命令。也可以用 gRPC 调用 |
| 人使用的查看页 | `/view/{ref}` | 打开后由用户确认。签名地址经 §6.2 的内部兑换接口取得 |
| 元数据 | `/.well-known/oauth-protected-resource` | 告诉客户端去哪个授权服务器取令牌 |
| 转签公钥 | `/relay/.well-known/openid-configuration`、`/relay/jwks.json` | 只给 AWS 验签用 |
| 箱内端口 | `https://<端口>-<箱子ID>.<沙箱域名>` | 访问自定义环境里的服务，如网页预览 |
| E2B 兼容层（第三期） | `https://api.<沙箱域名>` 加上一行的数据面地址 | 让官方 E2B SDK 只改 `E2B_DOMAIN` 就能用 |

### 7.2 MCP 工具

| 工具 | 说明 |
|---|---|
| `box_create`、`box_stop` | 通用入口按已获准的环境创建或按箱子 ID 停止。专用箱子入口只允许操作已绑定的箱子 |
| `box_execute_code` | 在箱子里执行代码，同一个箱子的多次调用共用变量。环境 `code` 支持 Python、JS/TS；配了 `runtime.code` 的自定义环境只支持 Python |
| `box_execute_command` | 执行 shell 命令 |
| `box_write_files`、`box_read_files`、`box_list_files`、`box_remove_files` | 文件操作 |
| `desktop_screenshot` | 给箱子的桌面截图，以图片内容返回，不缩放。仅带桌面的环境 |
| `desktop_click`、`desktop_move_mouse`、`desktop_scroll`、`desktop_drag` | 鼠标操作，坐标是截图的像素 |
| `desktop_write`、`desktop_press` | 输入文字（含中文）、按键或组合键 |
| `desktop_launch`、`desktop_open`、`desktop_wait` | 启动应用、打开文件或地址、等待 |
| `desktop_screen_size`、`desktop_cursor_position` | 屏幕大小、指针位置 |
| `web_search` | 搜索网页 |
| `browser_start`、`browser_stop` | 开关浏览器 |
| `browser_connect` | 返回不带票据的 CDP 代理地址 |
| `browser_live_view` | 返回需要本人确认的查看页链接 |
| `agent_list` | 列出调用方可以调用的托管 agent |
| `agent_invoke` | 调用托管 agent，返回可续接对话的句柄 |
| `agent_end` | 结束一段对话（§6.5） |

- 桌面工具是箱内 `sanddesk` 命令（`images/desktop`）的薄封装，和 `box_execute_command` 走同一条路：同样核对归属，同样按 `box:exec` 授权，同样记审计，范围仍是 `box:use`。环境要在配置里写 `runtime.desktop: true` 才有这组工具，默认没有。
- 桌面工具不启动、也不返回桌面画面的地址。画面地址是持有即可用的凭据，只能由登录的人用 `CreateBoxTicket` 取（§8）。
- 桌面工具没有对应的 HTTP 接口：后端和 SDK 直接用 `ExecuteCommand` 运行 `sanddesk`。
- MCP 服务无状态，不建会话。
- 协议版本默认只接受 `2026-07-28`。这一版没有 `initialize` 和 `ping`，客户端用 `server/discover`。管理员可在 `server.mcp.protocol_versions` 里列出旧版本，列出后旧客户端的握手才生效。第三方客户端是否支持见 §12 第 12 项。
- 配额、不可用这类执行错误作为工具结果返回，HTTP 状态仍是 200。用 429 或 503 会让传输层自动重放命令。401 和 403 仍按 §7.4 返回。
- 未带令牌的请求返回 401，并在 `WWW-Authenticate` 里给出受保护资源元数据的地址，客户端据此走标准授权流程。

### 7.3 HTTP 接口示意

```proto
service BoxService {
  rpc Create(CreateBoxRequest) returns (Box);
  rpc Exec(ExecRequest) returns (stream ExecEvent);
  rpc Stop(StopBoxRequest) returns (StopBoxResponse);
}

message CreateBoxRequest {
  string environment = 1;                    // "code" 或管理员定义的环境名
  string name = 2;                           // 可选。同归属同名的创建重试见 §6.1
  google.protobuf.Duration idle_timeout = 3;
  string workspace_grant = 4;                // 可选。签名的挂载授权，见 §6.1
}

message BoxWorkspace {                       // Box.workspace = 9，只在挂载成功时出现
  string type = 1;                           // "efs"
  string mount_path = 2;                     // "/workspace"
  string mode = 3;                           // "rw"
}

service BrowserService {
  rpc Start(StartBrowserRequest) returns (Browser);
  rpc Connect(ConnectRequest) returns (ConnectResponse);      // CDP 地址
  rpc LiveView(LiveViewRequest) returns (LiveViewResponse);   // 申请查看，供宿主展示给人
  rpc SetControl(SetControlRequest) returns (SetControlResponse);
}

service AgentService {
  rpc ListAgents(ListAgentsRequest) returns (ListAgentsResponse);
  rpc InvokeAgent(InvokeAgentRequest) returns (stream InvokeAgentResponse);
  rpc EndConversation(EndConversationRequest) returns (EndConversationResponse);  // 结束对话，见 §6.5
}

message ConnectResponse {
  string cdp_url = 1;                        // wss://<agentbox>/v1/browsers/{id}/cdp
  google.protobuf.Timestamp expires_at = 2;
}

message LiveViewResponse {
  string view_page_url = 1;                  // agentbox 查看页
  google.protobuf.Timestamp expires_at = 2;  // 查看请求到期时间
}
```

所有请求和响应消息都没有 `user_id`、`org_id`、`dept_id`、`owner` 这类字段，响应也不回显令牌里的声明。

### 7.4 错误

| 情况 | 返回 |
|---|---|
| 没有令牌，或令牌验证失败 | 401，附受保护资源元数据的地址 |
| 已认证，本次动作缺 scope 或策略拒绝 | 403。客户端可凭请求 ID 查审计，策略细节记在服务端 |
| 资源不存在，或不属于当前主体 | 404。两种情况不区分，避免泄露资源是否存在 |
| 同名创建参数冲突，或名字仍在停止后的保留期 | 409 |
| 超过配额 | 429，附建议的重试时间 |
| 状态存储不可用、创建结果待核对 | 503。具名创建可沿用原参数重试。收到此错误的执行命令不能自动重放 |
| E2B 兼容层调用超出声明子集 | 501 |
| 挂载授权不被接受，或箱子挂载失败 | 错误消息以固定的词开头，见下表。不会用 401、404、409、429 |

挂载授权的拒绝原因（Connect 错误码；词在错误消息开头）：

| 词 | 错误码 | 含义 |
|---|---|---|
| `workspace_not_enabled` | `failed_precondition` | 环境没有开启挂载。不带授权重试即可 |
| `workspace_grant_invalid` | `invalid_argument` | 格式、算法、声明或签名不对 |
| `workspace_grant_audience` | `permission_denied` | 签发方或受众不在环境的允许名单里 |
| `workspace_grant_expired` | `permission_denied` | 过期、未生效或有效期太长 |
| `workspace_grant_binding` | `permission_denied` | `ath` 不是本次请求令牌的哈希 |
| `workspace_grant_scope` | `permission_denied` | 文件系统、账号、区域、路径、类型或读写模式与环境不符 |
| `workspace_grant_replayed` | `permission_denied` | 这份授权已经用过 |
| `workspace_grant_keys` | `unavailable` | 取不到签发方的公钥，可重试 |
| `workspace_grant_mismatch` | `failed_precondition` | 这个名字的箱子挂的是别的访问点，或没有挂载 |
| `workspace_mount_failed` | `unavailable` | 箱子挂载失败。会话已停止，不留下半成品，名字立即可用 |

---

## 8. 安全设计

### 8.1 对外暴露面

| 暴露的东西 | 需要的凭证 | 泄露的后果 | 限制手段 |
|---|---|---|---|
| MCP、HTTP、A2A | 访问令牌 | 在令牌有效期内，以该主体的权限调用 | 令牌短期、限定受众；`scope` 封顶；策略；配额 |
| CDP 代理地址 | 访问令牌或一次性票据 | 裸地址只定位资源。带票据的完整 URL 在消费前可建立一次连接 | 绑定资源与动作，单次兑换，主动撤销 |
| CDP 直连地址 | 无 | 几分钟内可完全控制这个浏览器 | 默认关闭 |
| Live View 预签名地址 | 地址本身 | 持有人可在有效期内连接并控制浏览器 | 默认 60 秒，仅交付人使用的查看组件 |
| 查看页链接 | 查看请求引用、本人访问令牌、受信查看页后端 | 仅凭链接无法取得浏览器控制权 | 引用有效 5 分钟，本人确认后单次兑换（§6.2） |
| 终端和带输入的命令（双向流） | 访问令牌，放在第一条消息里 | 同 MCP、HTTP | 同 MCP、HTTP。没有一次性票据；跨站页面的握手被拒绝 |
| 箱内端口地址 | 流量令牌 | 可访问这个箱子里该端口上的服务 | 独立域名；默认必须带令牌；只开放环境声明的端口 |
| E2B 兼容层的每沙箱令牌 | 无，令牌本身就是凭证 | 在沙箱存活期间可执行命令、读写文件 | 绑定到单个沙箱；可撤销；可按签发方关闭兼容层 |
| 转签公钥和发现文档 | 公开 | 无 | 只有公钥 |
| 管理接口（签发方、环境、策略） | 单独的受众和范围 | 可改变信任关系 | 只在集群内可达，不经公网网关 |

### 8.2 威胁与对策

| 威胁 | 对策 |
|---|---|
| 被提示注入的 agent 想碰别人的资源 | 归属键由令牌算出，请求里没有任何字段能改变它；跨分区的键结构上不可达 |
| 令牌被盗 | 有效期短，受众只有 agentbox，`scope` 封顶；撤销名单；以后加持有证明（DPoP） |
| 伪造身份 | 身份不从请求头或参数读取；签发方必须在登记表里；公钥只从登记的地址取 |
| 同部门的两个人共用 AWS 凭证，审计记错人 | 仅复用完整授权上下文相同的 STS 会话（§5.7）。共享环境内的会话隔离由 agentbox 强制执行。AWS 资源标签能否再设一道租户边界见 §12 第 2 项 |
| 绕过 agentbox 直接调 AgentCore | 下游只信任转签签发方；agent 拿不到转签令牌；用 IAM 的资源只允许数据面角色调用 |
| 箱子里的不可信代码 | 每会话一个 microVM；默认无出网；执行角色最小权限；箱内默认没有令牌 |
| 工具结果里的恶意内容 | 搜索结果、网页内容、命令输出都标注为不可信；工具描述是静态的，不随结果变化 |
| 访问内网（SSRF） | 用户给的网址只在 AWS 侧的浏览器和搜索里打开；agentbox 自己只访问管理员登记过的地址 |
| 签发方登记被滥用 | agentbox 的管理员配置访问令牌签发方。工作负载提供方由租户管理员在授权服务器登记，每条登记限制可授予的 scope 和可接入的 agent 数量（§5.8） |
| 费用失控 | 按配额键限制并发箱子数、浏览器分钟数、搜索频率 |
| 令牌或声明进了日志 | 日志只记 `jti` 的哈希和映射后的标签；`sub` 用不透明的标识，因为 AWS 会把它写进 CloudTrail |
| 密钥泄露 | 仓库里没有任何密钥；AWS 访问走 IRSA；转签密钥在 KMS 里，私钥不出 KMS |

### 8.3 审计

每次判定记录请求 ID、时间、签发方、不透明归属标识、允许审计的映射标签、动作、资源、结果、策略和令牌编号摘要。调用 AWS 时补记目标角色或受众、来源身份及 AWS 请求 ID。拒绝发生在本地时 AWS 请求 ID 留空。审计禁止记录票据、原始令牌和预签名 URL。

---

## 9. 部署

### 9.1 服务

- 一个 Go 服务，基于公开模块 `github.com/ti/common-go`，部署在 EKS 上。
- Go 服务可运行多个副本。Redis 保存资源记录、创建操作、配额预留和一次性票据。生产实例配置持久化并禁止驱逐这些键。需原子更新的同分区键在 Redis Cluster 中置于同一哈希槽。
- Redis 不可用时暂停依赖它的授权和创建。故障转移可能丢失最近的写入。恢复后先核对受影响环境的会话和配额，再开放新建。缺失可信归属的会话不能按箱名重新认领。若单次消费记录可能回滚，暂停兑换至旧票据和查看请求全部过期。资源记录的保留期覆盖下游最大寿命、清理和重试窗口。[Redis Cluster 规范](https://redis.io/docs/latest/operate/oss_and_stack/reference/cluster-spec/)
- 签发方、环境、策略第一版用声明式配置（随 Helm 发布），不建数据库。

### 9.2 AWS 资源

| 资源 | 用途 |
|---|---|
| KMS 非对称密钥 | 签转签令牌 |
| IAM OIDC 提供方 | 让 STS 信任转签签发方 |
| 数据面 IAM 角色 | 由目标专用转签令牌换取，只授业务需要的 AgentCore 数据面权限 |
| 回收用 IAM 角色 | 仅后台按已保存的归属换取，权限限于核对和停止会话，不能创建或执行 |
| Pod 角色（IRSA） | 只有 `kms:Sign` |
| 每个环境一个 AgentCore 资源 | 解释器、Runtime（加 ECR 镜像）、浏览器 |
| Gateway、Policy 引擎、Harness | 按需 |
| S3 | 浏览器录制、文件导出 |

所有 AgentCore 资源放在同一个账号和区域。Policy 的多跳身份传递不支持跨账号或跨区域（已核实）。

### 9.3 仓库结构

```
agentbox/
├── protos/            agentbox.v1，公共接口的唯一依据
├── backend/           Go 模块
│   ├── cmd/server
│   ├── configs/       config.yaml、agentbox.yaml、policies/*.cedar
│   └── internal/
│       ├── core/      各包共用的约定：主体、授权、存储、转签、错误
│       ├── identity/、authz/、audit/、relay/、awscreds/、state/
│       ├── tools/     每项能力一个目录：box（含 codeinterpreter、runtime 两个后端）、browser、search、toolset、agent
│       ├── entry/     不由 protos 生成的入口：mcp、a2a、ports、e2b
│       └── app/       总装
├── viewer/            查看页：独立的后端、前端和 protos，唯一带登录的组件
├── images/base/       自定义环境的基础镜像和 boxd
├── images/desktop/    自定义环境示例：E2B Desktop 式的 Linux 桌面和 sanddesk 命令
├── sdk/               薄 SDK（Go、Python、TypeScript），只做取令牌和调用
├── examples/          MCP 客户端配置、快速上手、Cedar 策略
├── charts/            Helm
├── deploy/            CloudFormation：KMS 密钥、OIDC 提供方、IAM 角色
├── scripts/
├── docs/              设计文档、用法
├── reference/         调研资料：原始页面（sources/）和调研笔记（notes/）
└── AGENTS.md          给 agent 的工作说明（CLAUDE.md 是它的符号链接）
```

资源记录、名字索引和配额计数放在 Redis 的同一个哈希槽，保证 §6.1 的首次创建是一笔原子操作。这部分数据因此不能分片。票据、租约、撤销名单和限流桶各自单键，可以分散。

---

## 10. 接入方怎么取令牌

接入方是调用 agentbox 的 agent 平台或程序。它只需要一个面向 agentbox 的访问令牌，取法按有没有用户在场分两种（§5.2）。

| 场景 | 取令牌的方式 | 令牌里是谁 |
|---|---|---|
| 有用户的对话 | 用用户的令牌在授权服务器做令牌交换（RFC 8693），指定 agentbox 为目标 API | 用户及受委托的 agent |
| 无人值守的运行 | 目标租户登记接入方使用的工作负载身份提供方后，用该提供方的断言换取面向 agentbox 的访问令牌（§5.8） | 工作负载本身 |

- 接入方通过网络调用 agentbox，不引用它的源码。本仓库也不依赖其他产品的源码。
- 是否把某次执行交给 agentbox，由接入方的服务端决定，不取自它的客户端。
- 接入方不需要另设进程间凭据。访问令牌本身就是短期凭据。

---

## 11. 分期

| 期 | 内容 | 依赖 |
|---|---|---|
| 1 | MCP、HTTP、令牌验证、策略、审计、带来源身份的 AWS 会话。`code` 箱子支持具名创建、并发上限和回收 | 第 1、10、11 项先验证首个租户，第 18、19 项验收多副本和授权 |
| 2 | 自定义环境、终端和端口代理、搜索、浏览器及相应配额。CDP 和本人查看页随浏览器一起交付 | 第 6、7、8、15、16 项。自定义环境先做第 15 项 |
| 3 | 工具集（Gateway + Policy）、托管 agent（Harness、A2A）、E2B 兼容子集 | 第 4、5、17 项。兼容层依赖第二期自定义环境 |
| 4 | 工作负载身份接入、DPoP、CDP 方法过滤、出站凭证和 IAM for agents | 第 9、14 项，目标租户完成工作负载接入验证 |

---

## 12. 待验证与未决问题

**没有实测过的假设**

1. **已实测通过（2026-12-16，us-west-2）**：KMS 的 RS256 密钥签出的转签令牌被 STS 接受，IAM OIDC 提供方的地址带路径（`<主机>/relay`）可用，信任策略里的 `aud` 和 `sub` 条件生效。CloudTrail 的 `AssumeRoleWithWebIdentity` 记录里有转签签发方、不透明主体、会话标签和来源身份，与 agentbox 审计里的 STS 请求 ID 对应。经换来的会话创建并执行了 `code` 箱子和 Runtime v2 箱子。AgentCore 数据面的调用不出现在 `cloudtrail lookup-events` 里，请求 ID 只在 agentbox 的审计日志里。仍未测：相同标签的两个用户、同一用户的两个委托身份各自的审计记录，以及换证延迟。原始问题：在目标账号验证 `AssumeRoleWithWebIdentity` 的签名算法、延迟和 CloudTrail 来源身份。用相同标签的两个用户及同用户的两个委托身份各创建箱子，核对 AWS 请求 ID 和来源身份。切换角色、会话策略或标签必须换证，同一上下文可复用。
2. AgentCore 的资源能否按 `aws:PrincipalTag` 和资源标签写 IAM 条件，从而在 AWS 侧强制租户隔离。
3. `InvokeAgentRuntimeCommand` 是否支持 JWT 入站认证。文档只写了交互终端支持；命令接口的请求里也没有自定义请求头。
4. **已实测通过（2026-12-16，us-west-2）**：Gateway 和 Harness 的 JWT 校验器都接受只有签发方、`jwks_uri` 和算法的最小发现文档，转签令牌只带 `iss aud sub act scope iat exp jti`、校验器只配允许的受众即可，不需要 `client_id`。原始问题：4. AgentCore 的 JWT 校验器是否接受一个只有签发方标识和 JWKS 的最小发现文档。
5. **大部分已实测（2026-12-16）**：每个顶层声明都变成一个标签。`act` 是一个标签，值是整个对象的 JSON 文本，没有 `act.sub` 这样的标签。所有标签的类型都是字符串，策略里不能用 `.contains()`，只能用 `==` 或 `like`。工具参数里的数字是 Cedar 的 `decimal`。无条件的 permit 会被判为“过度放行”而拒绝创建。任何策略增删都会让已有的策略会话失效（−32005），实现现在会换新会话重试一次。启用策略会话后，Gateway 自己的角色需要 `GetWorkloadAccessToken` 权限。被策略拒绝的工具仍会出现在 `tools/list` 里。Policy 的拒绝以 HTTP 200 加 JSON-RPC 错误返回，agentbox 的审计目前把它记成成功。仍未测：JSON 数组类型的声明如何呈现。原始问题：5. Gateway 的 Policy 把哪些类型的声明变成标签。数组和嵌套对象（如 `act`）可能要在转签时展开成字符串。
6. Live View 能否只看不操作、DCV 能否代理、地址过期对已连接会话有何影响。**部分已实测（2026-12-16）**：`UpdateBrowserStream` 只有自动化流一项，接口层面没有“只看”的开关。停用自动化流会以“Disconnected by admin”关闭已连接的 CDP，新的升级返回 403，恢复后页面仍在。预签名地址的用法是对 `<路径>/auth` 做 WebSocket 升级（子协议 `dcv`）：签名有效返回 101，过期返回 403。同一地址在有效期内可以多次使用，所以它确实是拿到就能用的凭据。委托创建、本人兑换已跑通，第二次兑换返回 404。同日在真实浏览器里实测（Chromium 158，DCV Web Client SDK 1.15.5）：查看页登录（带 `resource`）、确认、兑换后，DCV 连上真实的 AgentCore 浏览器会话并出画面，画面是整个浏览器窗口而不只是视口。“接管”后 agent 的 `ConnectBrowser` 返回 400、CDP 升级返回 422，人在画面里点击生效；“交还”后 agent 重连成功，画面不中断。SDK 有两个要绕开的行为：成功之后还会以错误回调报告认证连接关闭，必须忽略；`baseUrl` 为相对路径时会拼到页面地址上，必须传绝对地址。委托令牌即使带着查看页的客户端证书也兑换不了。Chrome 自己的控制台会在认证连接关闭时打印一次预签名地址，页面代码拦不住。仍未测：过期是否断开已连接的 DCV 会话、DCV 能否代理、客户端层面的只看、双副本同时兑换、其他浏览器。原始问题：用委托创建浏览器，由同一用户经查看页兑换。核对两种令牌的用户标识是否可比。聊天预览、其他用户、工作负载和只拿到链接的人均不能兑换。两个副本同时处理本人确认，最多签发一次。
7. **部分已实测（2026-12-16）**：经 agentbox 代理用令牌和一次性票据都能连上并操作页面（导航、取标题、截图、双向 4 MiB 帧）；同一会话的第二条上游自动化流被 AWS 以 429 拒绝，第一条不受影响；票据最多消费一次；连接保持 2 分钟以上可用。同日经公网网关实测：`wss://<主机>/v1/browsers/{id}/cdp` 用 Bearer 和一次性票据都能升级并操作页面，票据第二次使用返回 401，人接管期间升级返回 422。仍未测：最长连接时间、双副本同时升级同一会话、租约到期。原始问题：浏览器自动化流最长连接时间，双副本同时升级、租约到期或撤销时旧连接是否关闭，票据是否最多消费一次。
8. **已实测（2026-12-16，us-west-2，V2，IAM 入站）**：只用命令接口时，容器只需要 `/ping`、`/invocations`、`/bin/bash` 和 coreutils。空闲超时设为 60 秒的 Runtime 上，一条 150 秒的命令在同一会话内跑完，两种模式都是如此。会话闲置 105 秒后被回收，下一个请求得到的是一个空的新会话，实现现在会识别并报告箱子已结束。创建箱子：boxd 模式 1.6 到 2.5 秒，命令模式 5 到 10 秒。Runtime 创建或更新到 READY 要 3 到 4 分钟。命令模式的输出一行一个事件，快速输出时有少量乱序，写文件约每 MiB 6 秒。每个 Runtime 的并发终端上限没有测，终端走的是 boxd。原始问题：Runtime v2：只用命令接口时容器最少需要什么；一条长命令执行期间会话会不会被判为空闲；冷启动时间；每个 Runtime 最多 10 个并发终端对多租户的影响。

**需要和授权服务器对齐的**

9. 在目标租户核对接入方所用提供方的登记、发现文档及 agentbox 的授权范围。用该平台的真实断言换取 `aud` 为 agentbox 的令牌。验证该令牌可访问本工作负载的箱子，其他受众的令牌及原始断言均返回 401。各方的分工见 §5.8。
10. **已实测（2026-12-16）**：部署所用的授权服务器的测试租户签发的本人令牌和委托令牌通过验证，两者的 `sub` 相同；登录令牌、ID 令牌和 `client_credentials` 机器令牌被拒绝。令牌头里没有 `typ`。带 `resource` 的授权码流程里，ID 令牌的受众也是 API，只有 `at_hash` 能把它和访问令牌分开，所以映射里的 `absent: [at_hash]` 不能去掉。用户令牌默认寿命 7200 秒，要在 API 登记里设为不超过 3600 秒。原始问题：用目标项目实际签发的令牌对照 §5.2 的主体、受众、类型和寿命。确认项目能否作为租户边界。须按组织隔离的部署，在委托令牌具备受信组织声明前不能启用该路径。
11. 部署所用的授权服务器按"agent + API"批准用户对 agent 的授权（delegation）。第一方 agent 平台怎么为每个用户建立授权，需要确认。

**未决的设计问题**

12. 第三方客户端（Codex、Grok Build）是否支持 MCP `2026-07-28`，以及是否支持用客户端 ID 元数据文档完成授权。如果不支持，要明确决定是否为它们加兼容路径。2026-12-16 实测：MCP 官方 Go SDK v1.9.0 的客户端能用 `2026-07-28` 完成发现、列工具和调用；Claude Code 2.1.348 对一个只接受该版本的桩服务发出了 `server/discover` 和 `tools/list`。Codex 和 Grok Build 没有测。兼容路径已经有了：在 `server.mcp.protocol_versions` 里加旧版本。
13. 接入的 agent 平台把自己的 agent 发布成端点（A2A、MCP）并被外部调用时，传给 agentbox 的身份是外部调用者还是该 agent 的所有者。
14. 跟踪 WAG 草案，以及授权服务器对签发断言和 DPoP 的支持。若由一台授权服务器充当接入方的提供方，验证断言以目标授权服务器为受众。第四期验证绑定令牌时，检查正确的持钥证明能访问、缺少证明或使用其他密钥时被拒绝。用户委托继续按 §5.2 独立接入。

**自定义环境与 E2B（2026-12-16 新增）**

15. 首版用自己的守护进程 `boxd`，它在 V2 上启动命令正常（2026-12-16 实测）。原版 envd 没有测。原始问题：原版 envd 在 Runtime v2 上能否启动命令。AWS 的示例（`awslabs/agentcore-rl-toolkit`）注明不能，并退回了 V1，没有说明原因。
16. **大部分已实测（2026-12-16）**：会话端点形如 `https://<id>.runtime.bedrock-agentcore.<region>.on.aws`，其他端口写成 `<端口>--<id>…`。用调用者会话的 SigV4 签名，GET、POST、Connect 服务端流、SSE 和 WebSocket 都被接受。未声明的端口返回 403，没有进程监听返回 502。单次 128 MiB 上传、分块上传、16 MiB 文件双向、16 条并发流、150 秒的流都没有碰到上限。自定义请求头加入允许清单后能到达容器。60 分钟的流上限没有测。原始问题：会话端点的单次请求大小上限、流的最长时间和并发上限；Connect RPC 的服务端流经过它是否正常。
17. 官方 E2B SDK 只设 `E2B_DOMAIN` 能否端到端跑通：**已验证（2026-12-16）**。Python 和 JS SDK（`e2b` 2.68.0，未改动）把访问令牌填进 API key，经 HTTPS 和 HTTP/2 跑通了创建、命令、文件、调超时、重新连接、销毁；对本地 `boxd` 0.3.0 和真实 Runtime v2 各跑一遍，测试是 `backend/internal/app` 的 `TestE2BSDK`。真实 Runtime 上还验证了带环境变量创建沙箱、`set_timeout`，以及策略不含 `box:shell` 时 pty 被 `boxd` 拒绝而普通命令照常执行。线上部署用后缀形式的沙箱主机名，E2B SDK 无法寻址，所以线上没有开启 E2B，这一项是本地起的服务加真实 Runtime 验证的。仍未验证：JWT 放在 `Authorization` 头里、流量令牌访问箱内端口、嵌入 SDK 的 agent 框架。清单见 `e2b-compat-evaluation.zh.md` §8.1。 E2B Desktop SDK（Python `e2b-desktop` 2.7.3 和 JS `@e2b/desktop` 2.5.1）对桌面镜像 0.1.8 和真实 Runtime 各跑了 4 遍（2026-12-17），结果见同一文档 §8.2。这一项仍未验证：经线上的 agentbox 跑 Desktop SDK（线上没开 E2B 入口；开它要新增泛域名和按沙箱令牌访问的入口，留给负责人决定）、后台进程 32 个的上限在真实 Runtime 上的表现、基础镜像单独升到 `boxd` 0.5.0 后的环境（只有桌面镜像部署了 0.5.0）。

**第一期实现验收**

18. 两个副本同归属同名创建，在 AWS 成功后、写回 Redis 前中断一个副本，只能产生一个下游会话和一份配额。实测同一 `clientToken` 的重试窗口、是否返回原会话 ID，以及响应丢失时如何核对。覆盖并发 Stop、明确失败、Redis 故障转移和迟到的成功响应，最终名额只释放一次。2026-12-16 在 us-west-2 实测：同一 `clientToken` 重发返回同一会话 ID，会话停止后重发仍返回原来已终止的 ID 且不报错；按名字能立刻查到新会话；`clientToken` 至少 33 个字符。单副本的具名创建、同名幂等、同名异参 409 和停止已端到端跑通。仍未测：`clientToken` 被记住多久（实现按 2 分钟的重发窗口处理）、双副本中断、Redis 故障转移。同日在线上双副本实测：同归属同名的 10 个并发创建平均落在两个副本上，全部返回同一个箱子，审计只有一条启动记录，AWS 侧只多一个会话；第 11 个箱子返回 429；创建途中正常终止一个副本，进行中的请求和之后的重试都返回同一个箱子。仍未测：副本在 AWS 成功后、写回 Redis 前被强杀。浏览器一侧同日实测结果相同：同令牌同参数返回同一会话 ID，同令牌异参数返回 `ConflictException`；用另一个令牌停止已停止的会话返回 `ConflictException: Session already terminated`，实现已把它当作“已结束”处理。
19. 用两个签发方签出相同项目号和主体号，并轮换同一用户的委托行为者。MCP 和 HTTP 均不能访问另一归属的具名资源（404）。有效令牌缺 scope 时，直接调用工具也应返回 403，AWS 调用数为零。缺主体、错误的令牌类型、签发寿命过长均返回 401。

**运维路径实测（2026-12-16，线上双副本）**

- 撤销令牌：在后端 Pod 内执行 `server revoke-token`，被撤销的令牌随即连续 6 次请求都返回 401，同一用户新签发的令牌仍返回 200。`revoke-subject` 没有在线上执行。
- REST 请求体上限：声明长度超过 32 MiB 的 `/v1/` 请求返回 413，服务端不读完请求体就关闭连接。

**生命周期在线上的实测（2026-12-17，us-west-2）**

- Harness 会话的停止：对 JWT 入站的 Harness，agentbox 用转签令牌调用 `StopRuntimeSession` 成功，`EndConversation` 返回已停止；结束后的句柄再发消息返回 404，重复结束仍成功。没有在 AWS 侧列出会话确认其状态。
- 回收任务：空闲超时后，回收任务经 `AssumeRoleWithWebIdentity` 取得回收角色，停掉了 Code Interpreter 会话（空闲上限设为 60 秒，约 90 秒后）和浏览器会话（默认 15 分钟，15 分 02 秒后）。记录变为已停止，配额释放，AWS 侧会话状态为 TERMINATED。
- 查看页心跳：页面每 25 秒一次心跳。人接管且页面开着的 3 分钟里，agent 的 CDP 握手一直是 422。关闭页面 104 秒后控制权交还，agent 随即可以连接。页面隐藏 2 分钟后心跳停止，再过约 108 秒交还；这一项是用脚本模拟页面可见性测的，真实的后台标签页没有验证。
- 滚动重启：有 CDP 连接时重启后端，客户端收到 1001 关闭码，第一次重连即成功。

**首版实现中发现的（2026-12-16 新增）**

20. `InvokeWebSearch` 的 `userLocation`。**已实测（2026-12-16，us-west-2）**：接口接受 `userLocation.country` 的两位国家码（US、JP、DE 均成功），无效码返回 `ValidationException`。开发者指南里“请求体只能有查询词、结果数和过滤器”的说法已过时。
21. 浏览器 Profile 的标识由 AWS 分配，不能由归属键导出。实现按归属键导出名字，再用主体自己的会话调用控制面的 `ListBrowserProfiles` 和 `CreateBrowserProfile`。**已实测（2026-12-16）**：两个接口可用，名字过滤是精确匹配，重名返回 `ConflictException`；保存后用该 Profile 新开浏览器，cookie 保留。两次实测中 `localStorage` 的值没有保留，原因未明，与 AWS 指南的说法不符。实测用的是管理员角色，最小 IAM 权限仍未证实。
22. Live View 地址用兑换者本人的 AWS 会话签名，CloudTrail 记到观看的人。若按第 2 项在 AWS 侧加标签条件，用户本人的标签必须能访问其 agent 创建的浏览器。2026-12-16 实测：`ambient` 模式下本人会话签出的地址被 AWS 接受。带标签条件的情况没有测。
23. JWT 入站的 Harness 可以用 Go SDK 调用：选匿名认证方案，再用中间件带上转签令牌。**已对真实 Harness 实测通过（2026-12-16）**：流式返回文本，第二轮能记得第一轮，同一对话的并发轮次返回 409。错误的令牌返回 403 而不是 401。`allowedTools: []` 确实表示没有工具。Harness 会自带一个托管 Memory 资源。A2A 用官方 `a2a-sdk` 1.4.1 客户端对线上跑通了卡片、发消息、流式、查任务和取消任务，协议不用改。
24. 查看页要拿到受众为 agentbox、主体类别为本人的访问令牌。实现是在授权请求里带 `resource`（RFC 8707）。目标授权服务器是否为同一签发方、分区和主体签出这样的令牌，需实测确认。
25. **已实测（2026-12-16）**：JWT 入站的 Runtime 拒绝回收角色的 SigV4 `StopRuntimeSession`（Authorization method mismatch）。回收任务对这类箱子不再发无用的调用，记录保持 `stopping` 直到核销。原始问题：Runtime v2 的 JWT 入站环境里，后台回收没有主体可以签转签令牌，只能用回收角色的 SigV4，这条路径是否可用。
26. 挂载的工作目录（§6.1），镜像一侧**已实测（2026-12-18，us-west-2，三个测试用 Runtime）**；经 agentbox 的整条路径**已实测（2026-12-18，本机进程内的 agentbox 对两个测试用 Runtime，`ambient` 凭证）**，结果在本项后半。镜像一侧实测到的：
    - Runtime v2 的容器以 root 启动时有 `CAP_SYS_ADMIN`，可以在公网模式下经 EFS Endpoints（443 端口）挂载访问点；工具镜像和桌面镜像都挂成功，箱子和集群里的 Pod 互相能立即看到对方写的文件，属主都是 1000:1000。
    - AgentCore 调用容器的 `/invocations` 时，来源地址是 `127.0.0.1`，和箱内进程分不开。所以靠“第一次初始化定终身”来挡住箱内用户，而不是靠地址。
    - 容器返回非 200 时，调用方只收到 `424 RuntimeClientError`，响应体丢失。所以初始化失败也返回 200，错误码放在响应体里，调用方必须读 `status` 和 `workspace` 两个字段。
    - `StopRuntimeSession` 会给容器的 1 号进程发 `SIGTERM`，几秒后箱子消失。已经 `fsync` 的数据每次都在；全速写入又不 `fsync` 的程序会丢掉最后一段（实测丢 88 到 310 MiB）。
    - 更新 Runtime（换镜像）不影响正在运行的会话，旧会话继续用旧镜像。
    - 凭证过期后挂载不会马上断，但连接会不定期重建（两个测试箱子分别在 40 分钟和 76 分钟后重建，另两个 3 小时都没有重建；代理进程重启时一定重建），重建时凭证或证书已过期就会被拒绝，之后 `/workspace` 不可用。所以凭证必须在箱子存活期间一直有效：要么一次给够长，要么在过期前用 `workspace-refresh` 更换。
    - 箱内的 uid 1000 试了 48 种办法（卸载、重挂、挂别的访问点、读凭证、读 `boxd` 内存、伪造初始化请求等），都被拒绝。清单在 `images/base/README.md`。

    经 agentbox 实测到的（测试在 `backend/internal/app/live_workspace_test.go`，授权由测试里的本地密钥签发）：

    | 项目 | 结果 |
    |---|---|
    | 带授权创建 | 2.3 到 4.3 秒返回，`box.workspace.mount_path` 为 `/workspace`；箱内是 NFS，用户 1000。工具镜像和桌面镜像都通过 |
    | 同项目两个箱子 | 互相立即看到对方写的文件 |
    | 两个项目 | 互相看不到文件 |
    | 用项目 B 的凭证挂项目 A | 被 EFS 拒绝（`workspace_access_denied`）；同一份凭证挂 B 成功 |
    | 不带授权 | 得到本地磁盘的箱子，响应里没有 `workspace` |
    | 各种拒绝 | `workspace_not_enabled`、`_grant_invalid`、`_grant_binding`、`_grant_replayed`、`_grant_mismatch`、`workspace_mount_failed` 都按 §7.4 返回 |
    | 挂载失败 | 2.3 秒返回；列表里没有残留箱子；同名可以立即再建 |
    | 更换凭证 | 凭证有效期设 15 分钟，20 分钟内更换 2 次（第 7.5 和第 15 分钟）；第一份凭证过期后箱子仍能读写、能新建文件 |
    | 日志 | 没有授权、令牌、凭证和更换密钥 |

    停止前落盘（写入程序是一个不调用 `fsync` 的进程，每次写 1 MiB，约 235 MiB/s，写到 2000 MiB 时调用停止；之后在同项目的另一个箱子里看文件大小）：

    | 情况 | 停止接口返回 | 落盘用时 | 停止时已交给内核 | 文件系统里实际有 |
    |---|---|---|---|---|
    | 全速写，工具镜像，3 次 | 1 毫秒内，状态 `stopping` | 34.8 到 34.9 秒 | 至少 2,155,872,256 到 2,160,066,560 字节 | 2,159,448,064 到 2,162,180,096 字节，都不少于前一列 |
    | 全速写，桌面镜像，3 次 | 同上 | 34.8 秒 | 至少 2,155,872,256 字节 | 2,159,198,208 到 2,159,935,488 字节 |
    | 慢速写（每 0.2 秒 64 字节） | 同上 | 0.1 秒 | 3,840 字节 | 3,840 字节 |
    | 空闲到期（45 秒），后台全速写 | 不适用 | 23.2 秒 | 至少 3,774,873,600 字节 | 3,774,873,600 字节 |
    | 落盘等待设成 5 秒（故意不够） | 同上 | 6.6 秒后超时，照常停止，记 `workspace_flush_timeout` | 至少 2,160,066,560 字节 | 854,589,440 字节（丢 1.3 GiB） |

    “已交给内核”是写入程序最后一次报告的累计字节数，所以是下限。落盘 35 秒是这种箱子的上限附近：箱子 8 GiB 内存，内核最多攒约 1.3 GiB 未写出的数据，EFS 写出约 43 MiB/s。镜像一侧不落盘直接停的对照：丢 983 MiB。

    没有测的：VPC 模式的 Runtime、跨账号或跨区域的文件系统、一个访问点上同时挂很多箱子、web_identity 和 assume_role 模式下取挂载凭证（实测用的是 `ambient`）、CloudFormation 新建的挂载角色、落盘超过 35 秒（`InvokeAgentRuntime` 能否撑满 300 秒未知）、两个副本下落盘途中杀掉一个副本（只有单元测试）、Runtime 自己崩溃时的数据。
27. 终端和带输入的命令改成 Connect over WebSocket 之后（2026-12-17）**没有在真实部署上测过**。本机测过：真实的服务进程加本地 `boxd`，Go 客户端和三个 SDK 都通。没测的有三项：网关是否把这两个接口的握手请求（带 `Upgrade: websocket`）送到 HTTP/1.1 端口，同路径的 gRPC 和 Connect 请求是否仍走 h2c 端口；网关的空闲超时会不会切断安静的终端（服务端每 30 秒发一次 ping）；真实 Runtime v2 上的 `boxd`。**2026-12-18 部署到 nxdev 后实测**：两个接口经网关可用；安静的终端在 60 秒时被 AgentCore 的会话端点正常关闭，已用保活消息修复（§6.1），修复后 `tools` 和 `desktop` 的终端安静 150 秒仍可用，带输入的命令安静 150 秒正常结束；空闲超时 60 秒的箱子在终端开着时不被回收，终端关闭 80 秒后被回收。

28. 自定义环境执行代码（2026-12-18）**没有在线上部署测过**。本机测过：真实的服务进程加本地 `boxd` 和真实的 Python。在测试用的 Runtime（`agentbox_tools_mnt`，镜像 `base:0.8.0-python3-data`，带预热钩子）上用本机启动的服务测过：

    | 项目 | 结果 |
    |---|---|
    | 镜像大小（ECR 压缩后） | 308.3 MB；原镜像 `0.7.0-python3` 是 109.5 MB |
    | 创建箱子 | 1.7 到 2.5 秒；同一个 Runtime 换镜像前是 1.6 到 1.8 秒 |
    | 箱子里第一次调用（启动解释器） | 0.09 到 0.17 秒，之后每次约 35 毫秒 |
    | 第一次导入 numpy、pandas、scipy、scikit-learn、matplotlib 等 | 有预热 1.8 到 3.7 秒；没有预热 29.5 秒 |
    | 状态保留、异常、时限（5 秒）、清空状态 | 通过 |
    | matplotlib 画图存成 PNG，再用读文件接口取回 | 通过，19,019 字节 |

    没测的：线上的 `tools` Runtime 和 Helm 发布都没有改；挂载了共享目录的箱子里执行代码；常驻的 Python 进程占多少内存（每个执行过代码的箱子有一个，直到箱子结束）。

---

## 13. 资料来源

**WAG**

- 概览：https://oauth.net/workload-authorization-grant/
- 草案 -02（2026-11-02）：https://www.ietf.org/archive/id/draft-carleton-workload-authz-grant-02.txt
- 草案 -00（2026-08-03）：https://www.ietf.org/archive/id/draft-carleton-workload-authz-grant-00.txt

**相关规范**

- RFC 7523（JWT 授权凭据）：https://datatracker.ietf.org/doc/html/rfc7523
- RFC 8693（令牌交换）：https://www.rfc-editor.org/rfc/rfc8693
- RFC 8707（资源指示）：https://datatracker.ietf.org/doc/html/rfc8707
- RFC 9068（JWT 访问令牌）：https://www.rfc-editor.org/rfc/rfc9068
- RFC 9728（受保护资源元数据）：https://www.rfc-editor.org/rfc/rfc9728
- ID-JAG：https://datatracker.ietf.org/doc/draft-ietf-oauth-identity-assertion-authz-grant/
- Transaction Tokens：https://datatracker.ietf.org/doc/draft-ietf-oauth-transaction-tokens/
- Cedar 的 Go 实现：https://github.com/cedar-policy/cedar-go

**AgentCore**（均在 `https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/` 下）

- 入站 JWT 校验器：`inbound-jwt-authorizer.html`
- Runtime 的入站与出站认证：`runtime-oauth.html`
- Runtime 的请求头透传：`runtime-header-allowlist.html`
- IAM for agents（预览）：`runtime-agent-workload-identity.html`
- 工作负载访问令牌：`get-workload-access-token.html`
- 代表用户的令牌交换：`on-behalf-of-token-exchange.html`
- Gateway 入站认证：`gateway-inbound-auth.html`
- Policy 核心概念、条件、身份传递：`policy-core-concepts.html`、`policy-conditions.html`、`policy-session-based-temporal.html`
- Harness 安全：`harness-security.html`；Harness 与 Runtime 对比：`harness-vs-runtime.html`
- 浏览器会话、Live View、Profile、企业策略：`browser-managing-sessions.html`、`browser-dcv-integration.html`、`browser-profiles.html`、`browser-enterprise-policies.html`
- 交互终端：`runtime-get-started-command-shell.html`、`harness-command-shell.html`
- 会话端点与容器约定：`runtime-session-endpoints.html`、`runtime-service-contract.html`
- Web Search：`web-search-api.html`
- 限额：`bedrock-agentcore-limits.html`
- 浏览器 SDK（Live View 预签名上限 300 秒）：https://github.com/aws/bedrock-agentcore-sdk-python/blob/main/src/bedrock_agentcore/tools/browser_client.py

**AWS IAM**

- 用 OIDC 令牌传会话标签：https://docs.aws.amazon.com/IAM/latest/UserGuide/id_session-tags.html
- 来源身份：https://docs.aws.amazon.com/IAM/latest/UserGuide/id_credentials_temp_control-access_monitor.html
- [STS 的 AssumeRoleWithWebIdentity 会话时长与权限范围](https://docs.aws.amazon.com/STS/latest/APIReference/API_AssumeRoleWithWebIdentity.html)

---

## 14. 实现与设计的差异和已知缺口

首版实现于 2026-12-16。本节记录它与前文设计不一致的地方，以及已知但还没有补上的缺口。没有实测过的假设仍在 §12。

**与设计不一致的地方**

| 设计 | 实现 | 原因 |
|---|---|---|
| 基础镜像里两个进程：小守护进程加 envd | 一个进程 `boxd`，自己实现 envd 接口的子集 | AWS 的示例注明原版 envd 在 V2 上启动不了命令（§12 第 15 项），直接走了设计里的退路 |
| 沙箱域名是独立域名 | 两种形式都支持（§6.1）。首次部署用了后缀形式 `<端口>-<箱子ID><后缀>` | 后缀形式可以复用已有的通配证书。代价是箱内内容与上级域名下的其他站点同站，E2B 兼容层在这种形式下不能开启 |
| MCP 只支持 `2026-07-28`，有 `initialize` | `2026-07-28` 没有握手，用 `server/discover`。旧版本要管理员在配置里列出才接受 | 协议本身如此 |
| Profile 标识由归属键导出 | 名字由归属键导出，标识由 AWS 分配，要先查找或创建 | AgentCore 的 Profile 标识不能自定 |
| Live View 用创建者的凭证签名 | 用兑换者本人的会话签名 | 兑换时只有本人的令牌在场 |
| 查看页用宿主已有的登录 | 查看页自带 OIDC 登录，只接受经页面登录建立的会话，拒绝直接带来的 Bearer 令牌 | 否则 agent 可以拿用户令牌自己确认 |
| 资源记录按分区分槽 | 资源记录、名字索引和配额计数在同一个哈希槽 | 查询只带归属键，定位不到配额键所在的槽 |
| E2B 子集支持签名文件 URL | 返回 501 | SDK 用 envd 令牌签名，agentbox 不保留这个令牌 |
| 终端是手写的 WebSocket 路由 `/v1/boxes/{id}/shell`，可用一次性票据 | 终端是接口 `BoxService.Shell`，走 Connect over WebSocket 或 gRPC。旧路由和终端票据已删除，`CreateBoxTicket` 只发端口票据 | 和其他接口共用认证、授权、审计、指标和排空；令牌在第一条消息里，不需要票据 |

| 请求只选环境，不带别的参数 | `CreateBox` 多一个签名的挂载授权（§6.1） | 负责人批准的唯一例外。调用方产品才知道对话属于哪个项目；授权有签名、绑定本次令牌、只能用一次 |
| 停止箱子时同步结束下游会话 | 挂了工作目录的箱子先返回 `stopping`，后台落盘后再停 | 落盘最长要几十秒，不能让调用方等 |

**已知缺口**

- WebSocket 上的调用，访问日志只有握手那一行（状态 101），看不到调用的结果码。结果在审计和指标里。
- 终端退出时不返回退出码：`boxd` 的终端接口不传。
- 终端结束时的排空靠 common-go 的 `WithDrainStreams`，agentbox 没有单独测。
- 挂载的工作目录已部署到 nxdev（2026-12-18：`tools` 和 `desktop` 两个环境开启，Runtime 换成带 `boxd-init` 的镜像），但调用方产品还没有开始签发授权。所以线上只验证了“不带授权照常创建”和各种拒绝；web_identity 模式下取挂载凭证、后台更换凭证和落盘，在线上还没有跑过。IAM 是手工改的：挂载角色不是 CloudFormation 建的，回收角色多了一条单独的内联策略；要纳入模板，见 `deploy/README.md` 的“A shared workspace”。
- 挂载凭证更换失败和落盘超时只有日志和审计记录，没有指标（后端目前没有自己的指标）。
- 挂了工作目录的箱子，更换凭证和落盘都靠后台身份调用 `InvokeAgentRuntime`，所以只支持 IAM 入站的 Runtime，回收角色要多一项权限。
- 落盘只保护 agentbox 自己发起的停止。Runtime 自己崩溃，或 Runtime 的注册超时比配置里写的短时，没写完的数据会丢。
- Gateway Policy 的拒绝在 agentbox 审计里被记成成功，因为它以 HTTP 200 加 JSON-RPC 错误返回。
- 结束 Harness 对话时停止下游会话已实测（2026-12-17），但只看到接口成功和后续 404，没有在 AWS 侧列出会话确认。
- JWT 入站的 Runtime 箱子被回收时停不了下游会话（§12 第 25 项），靠 Runtime 自己的空闲超时结束。
- 查看页的每次心跳（25 秒一次）都写一条授权判定的审计记录。
- 存储层不检查 Redis 是否开了持久化和 `noeviction`。
- 转签密钥轮换只有配置和文档，没有演练过。`revoke-subject` 没有在真实部署上执行过。
- 演示应用的对话和产物存在内存里，只能单副本。它按对话记录并关闭自己打开的箱子、浏览器和子 agent 对话，这份记录也在内存里；进程崩溃后靠 agentbox 的空闲超时回收。
- Chrome 的控制台会在 DCV 认证连接关闭时打印一次预签名地址，页面代码拦不住。
- 首版开发时没有在本机跑过 `golangci-lint`，以 CI 的结果为准。
- 桌面工具（`desktop_*`）十二个都已对真实的桌面箱子调用过（2026-12-17，镜像 0.1.7 和 0.1.8，经线上的 agentbox），每个都核对了效果。截图超过 2 MiB 会被拒绝，不会缩小。
- E2B Desktop SDK（Python 和 JS）对桌面镜像 0.1.8 可用：`screenshot()`、`launch()`、`open()`、`resolution`、带密钥的画面流、单窗口画面流、`stop()` 后再 `start()` 都已通过。仍不通：默认端口 6080 的地址（调用成功，地址打不开）、`dpi`。原因和逐条结果见 `e2b-compat-evaluation.zh.md` §8.2。
- `boxd` 0.5.0 起回收已结束的孤儿进程，进程表里不再留僵尸进程。0.5.0 里它是容器的 1 号进程；0.6.0 起 1 号进程是 `boxd-init`，`boxd` 把自己设为子进程收养者，回收的做法不变。它只回收不是自己启动的进程，做法和理由在 `images/base/README.md`。0.4.0 及更早的镜像不回收。
- 桌面镜像的箱子里，有 `box:files` 权限的调用方能读、删 `/tmp` 下的普通文件（`BOXD_EXTRA_FILE_ROOTS=/tmp`）。其他环境不变。
- 自定义环境执行代码用的是普通 Python，不是 IPython 内核：没有 `%` 魔法命令和 `!命令`，顶层不能直接 `await`，结果只有文本，图要先存成文件再读。只支持 Python。`sys.exit(3)` 的退出码是 3（Code Interpreter 是 1）。数据镜像的包是自己挑的一部分（约 50 个，含依赖），不是 Code Interpreter 那约 280 个，没有 pyarrow、polars、duckdb、plotly。

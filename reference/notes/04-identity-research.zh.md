# 身份调研笔记：WAG、AgentCore Identity、IAM、授权服务器（2026-12-15）

这份笔记记录调研得到的原始事实和出处。设计结论在 `../../docs/architecture.zh.md` §5。路径都相对于 `../sources/`。

> **2026-12-16 更正。** §8 记录的是调研当时的状态，部署所用的授权服务器此后已支持 WAG 的 `jwt-bearer` 授权。§1 所述草案 -02 在摘要中明确将代表用户的访问列为范围之外。当前接入方式见架构 §5.8。[草案 -02 原文](../sources/wag/draft-carleton-workload-authz-grant-02.txt) · [当前架构](../../docs/architecture.zh.md)

## 1. Workload Authorization Grant（WAG）

出处：`wag/draft-carleton-workload-authz-grant-02.txt`、`wag/oauth-net-workload-authorization-grant.html`。

**版本**

| 版本 | 日期 | 作者 |
|---|---|---|
| -00 | 2026-08-03 | P. Carleton（Anthropic） |
| -01 | 介于两者之间 | 未细读 |
| -02 | 2026-11-02 | P. Carleton（Anthropic，主编）、N. Steele（OpenAI）、A. Parecki（Okta）、A. Schwenkschuster（Defakto Security）、B. Campbell（Ping Identity） |

- 是个人草案，不是 OAuth 工作组的正式项目。oauth.net 的页面称它是"早期探索"。
- 所有者提到的"2026-12-08 发布"没有在读到的页面上找到对应日期。

**-02 版的规则**

- 它是 RFC 7523（JWT 授权凭据）的用法约定，不定义新的授权类型和令牌格式。
- JWT 头的 `typ` 必须是 `oauth-wag+jwt`。
- 声明：`iss`（工作负载身份提供方的签发方标识，https 地址）、`sub`（agent 标识）、`aud`（授权服务器的签发方标识，单值）、`exp`、`iat`、`jti` 必填；`scope`、`nickname` 可选；可以带其他关于 agent 的声明。
- `nickname` 只用于显示，绝不能用于授权判断。
- 令牌请求：`grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer`，JWT 放在 `assertion`，建议用 `resource`（RFC 8707）指明目标。可以不做客户端认证，`client_id` 没有含义。
- 授权服务器不得要求每个 agent 注册客户端，不得为这种授权发刷新令牌，访问令牌不应比凭据活得长很多。
- agent 标识不透明、不可变、不重新分配，按区分大小写的字符串比较。授权服务器记录 agent 时必须同时带上提供方，不能只凭 `sub`。
- 授权服务器对每个提供方登记一次：签发方标识、公钥（直接录入 JWK Set、JWK Set 地址，或元数据里的 `jwks_uri`）、可选的租户声明、把声明映射成权限的本地策略。这不是客户端注册。
- 验签只能用登记的密钥，绝不用凭据里带的密钥或密钥地址。
- 多租户：建议每个租户一个签发方；共用签发方时用一个声明区分，建议用 `tenant`。
- 授权服务器的元数据用 `authorization_grant_profiles_supported` 里的 `urn:ietf:params:oauth:grant-profile:wag` 声明支持。
- 令牌类型标识：`urn:ietf:params:oauth:token-type:wag`。

**草案自己列的未决问题**：agent 归属于谁；要不要持有证明（现在是不记名凭据）；`jti` 防重放是否强制。

**安全考虑里与我们有关的**：

- agent 首次出示凭据就被接受，授权服务器可以对每个提供方限制新 agent 的数量。
- 谁控制了签发方标识或它的域名，谁就控制了所有信任它的授权服务器会接受什么。

**范围**

- -00 版 §1.3 明确：范围内是 agent 以自己的身份行事；范围外是代表他人访问、静态凭据、运行时证明、agent 之间的协议。它说设计上要能与"agent 作为行为者而非主体"的委托机制组合，例如 RFC 8693 的 `act` 声明和 `actor_token`，或 ID-JAG。
- -02 版删掉了这一节，只说"信任如何建立、一个工作负载能做什么，留给部署方"。
- -00 到 -02 的其他变化：`typ` 头是后加的；`aud` 从"建议同时包含签发方标识和令牌端点地址"变成"单值的签发方标识"。

## 2. AgentCore 的入站 JWT 校验

出处：`aws-agentcore-devguide/inbound-jwt-authorizer.md`、`runtime-oauth.md`、`gateway-inbound-auth.md`、`harness-security.md`。

- Runtime、Gateway、Harness 共用同一种配置（`CustomJWTAuthorizerConfiguration`）：
  - 发现地址：必须以 `/.well-known/openid-configuration` 或 `/.well-known/oauth-authorization-server` 结尾。
  - 允许的受众（对 `aud`）、允许的客户端（对 `client_id`）、允许的范围（对 `scope`）、必须满足的自定义声明（字符串相等，或字符串数组包含）。四者至少配一项。
- 文档称它与身份提供方无关，任何 OAuth 2.0 兼容的提供方都行。
- Runtime 的入站认证是 IAM 或 JWT，二选一，不能同时用。
- Gateway 还有两种"交给下游"的模式：`AUTHENTICATE_ONLY`（只验 SigV4 签名）和 `NONE`。
- JWT 入站会把 `sub` 写进 CloudTrail，AWS 建议 `sub` 不要用个人信息。
- 用 OAuth 调用 Runtime 时不能用 AWS SDK，要直接发 HTTPS 请求。

## 3. Runtime 的请求头透传

出处：`aws-agentcore-devguide/runtime-header-allowlist.md`、`runtime-oauth.md`。

- 最多 20 个请求头，每个值不超过 10 KB。
- `x-amz-` 开头的一律不行；`x-amzn-` 开头的只有 `X-Amzn-Bedrock-AgentCore-Runtime-Custom-` 前缀可以。
- `Authorization` 头可以透传给容器里的代码，前提是 Runtime 配了 JWT 校验器。
- `X-Amzn-Bedrock-AgentCore-Runtime-User-Id`：用 IAM 调用时传用户标识，需要额外的 `InvokeAgentRuntimeForUser` 权限。**AWS 不验证这个值**，文档建议生产环境改用 JWT。
- `InvokeAgentRuntimeCommand` 的请求语法里没有用户标识头和自定义请求头。

## 4. AgentCore Identity

出处：`aws-agentcore-devguide/understanding-agent-identities.md`、`get-workload-access-token.md`、`on-behalf-of-token-exchange.md`。

- **工作负载身份**：agent 在 AgentCore 里的身份。Runtime 和 Gateway 自动创建；自托管的 agent 可以用 `CreateWorkloadIdentity` 手动创建。
- **工作负载访问令牌**：AWS 签发的不透明令牌，只用于访问 AgentCore 自己的服务（如凭证提供方），同时绑定用户身份和 agent 身份。
  - `GetWorkloadAccessTokenForJWT`：验证用户的 JWT，用它的 `iss` 和 `sub` 唯一标识用户。生产环境推荐。
  - `GetWorkloadAccessTokenForUserId`：只传一个用户标识字符串，AWS 不验证。
- **代表用户的令牌交换**：建在 OAuth 凭证提供方上。调 `GetResourceOauth2Token`，流程选 `ON_BEHALF_OF_TOKEN_EXCHANGE`。
  - 两种方式：`TOKEN_EXCHANGE`（RFC 8693，入站 JWT 作 `subject_token`）和 `JWT_AUTHORIZATION_GRANT`（RFC 7523，入站 JWT 作 `assertion`）。
  - `TOKEN_EXCHANGE` 的 `actor_token` 可以是 `M2M`、`AWS_IAM_ID_TOKEN_JWT` 或 `NONE`。
  - agent 代码接触不到入站令牌和客户端密钥。

## 5. IAM for agents（预览）

出处：`aws-agentcore-devguide/runtime-agent-workload-identity.md`。

- 这是 IAM 的概念，与 AgentCore Identity 的工作负载身份不是一回事：前者用于 agent 调 AWS 服务时表明身份，后者用于访问 AWS 之外的服务。
- 创建 Runtime 时指定 `workloadIdentityTemplateArn`。agent 的 AWS 调用带上一个 SPIFFE 形式的标识，例如 `spiffe://<账号>.aws.internal/<区域>/bedrock-agentcore/runtime/<名字>/<ID>`，也可以带上会话 ID。
- 资源策略里用 `aws:OriginIdentity/Subject` 和 `aws:OriginIdentity/Issuer` 放行。CloudTrail 把它记在 `AssumeRole` 事件的 `userIdentity.onBehalfOf` 里。
- 需要 V2 或 Instances，SDK 要在 2026-12-01 之后的版本。
- 文档提醒：不要把"每会话一个身份"当作调用方之间的安全边界，因为会话 ID 是调用方选的。

## 6. Policy

出处：`aws-agentcore-devguide/policy-core-concepts.md`、`policy-conditions.md`、`policy-session-based-temporal.md`。

- 两种主体：`AgentCore::OAuthUser`（Gateway 用 OAuth 时，由 JWT 的 `sub` 创建，JWT 的声明成为标签）和 `AgentCore::IamEntity`（Gateway 用 IAM 时，`id` 是 IAM ARN）。
- 读标签的写法：`principal.hasTag("username")`、`principal.getTag("username") == "refund-agent"`。工具参数在 `context.input` 里。
- 语言是 Dogwood，Cedar 的超集，多了时序条件和护栏条件。默认拒绝，`forbid` 优先。
- 时序策略按"策略会话"计算，会话 ID 由调用方用请求头 `x-amzn-bedrock-agentcore-policy-session-id` 传入，Gateway 不代为生成。
- 多跳（Gateway → Runtime → Gateway）的身份传递只支持同一账号、同一区域。

## 7. 用 OIDC 令牌传 AWS 会话标签

出处：`aws-iam/id_session-tags.md`、`aws-iam/id_credentials_temp_control-access_monitor.md`。

- `AssumeRoleWithWebIdentity` 可以从 JWT 里读会话标签。两种写法：
  - 嵌套：`"https://aws.amazon.com/tags": {"principal_tags": {...}, "transitive_tag_keys": [...]}`。
  - 扁平：`"https://aws.amazon.com/tags/principal_tags/Department": "Engineering"`。
- 来源身份用声明 `https://aws.amazon.com/source_identity`。一旦设置就不能改，角色链里一直保留。
- 角色的信任策略要允许 `sts:TagSession` 和 `sts:SetSourceIdentity`。
- 限制：最多 50 个标签，每个值不超过 256 个字符。

## 8. 部署所用授权服务器的状态（调研当时）

以下是 2026-12-15 读该授权服务器的文档和源码得到的事实，它不在本仓库里。换一台授权服务器时要逐条重新核对。

- 支持的授权类型：授权码、刷新令牌、`client_credentials`、设备码、令牌交换（RFC 8693）、CIBA。**没有 `jwt-bearer`**，所以还不支持 WAG。
- 支持客户端 ID 元数据文档，没有动态客户端注册。
- agent 是一等身份：有客户端 ID 和密钥，有"允许的范围"上限。
- API 和 MCP server 在项目里登记，标识是一个绝对 URI，它就是签发给该 API 的令牌的 `aud`，也是令牌请求里的 `resource`。
- **委托**：用户批准某个 agent 访问某个 API。之后 agent 用用户的访问令牌做令牌交换，得到 `sub` 是用户、`act` 是 agent、`aud` 是那个 API 的令牌。
  - 有效期 30 到 3600 秒，默认 300 秒。不发刷新令牌。
  - 已经持有用户访问令牌的第一方应用可以直接创建委托，不经过同意页。
  - 平台项目（控制台自己登录用的那个项目）不能用委托。
- 令牌里的预定义声明：`iss`、`sub`、`aud`、`exp`、`iat`、`project_id`、`organization_id`、`departments`、`scope`、`groups`，以及姓名、邮箱等资料字段。不支持任意自定义声明。

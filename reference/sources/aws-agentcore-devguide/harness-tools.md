

# Tools

Tools are declarative. You list what the agent can call; AgentCore handles invocation, credentials, and results. The harness supports six tool types and managed built-in tools.
+  ** [Model Context Protocol](https://modelcontextprotocol.io) (MCP) servers:** Connect to any remote MCP endpoint by URL. To authenticate, send request headers, or have the harness sign each request with Signature Version 4 (SigV4) using the harness execution role.
+  ** [AgentCore Gateway](gateway.md):** Governed connectivity to APIs and MCP servers with inbound/outbound auth, access control, and [policy enforcement](policy.md). Reference a gateway ARN and every tool configured on that gateway becomes available. Use Gateway when you need a managed, policy-backed tool surface.
+  ** [Connections](connections.md) (Preview):** Tools from external services, such as GitHub, Atlassian, or Linear, that an administrator configured once with a connector and a shared credential. Attach a connection to give the agent the service’s tools without handling the credential or setting up a gateway. For more information, see [Connections](#harness-connections-tools).
+  ** [AgentCore Browser](browser-tool.md):** Managed web browsing and automation.
+  ** [AgentCore Code Interpreter](code-interpreter-tool.md):** Sandboxed Python/JavaScript/TypeScript code execution for data analysis and computation.
+  **Inline functions:** Tool schemas that execute on the client side, not on the harness VM. The harness pauses when the tool is called and returns the call to your code, which decides what to do and sends a result back. This is the pattern for human-in-the-loop approvals and custom integrations.

When `allowedTools` is omitted or set to `["*"]`, the harness uses the current recommended built-in tool set.

**Wildcard tool access**  
 `allowedTools: ["*"]` permits every configured tool that resolves successfully and every tool in the current recommended built-in set, including `shell` and filesystem tools that can read, create, or modify files (`read`, `write`, and `edit`). The recommended set can gain new tools as the harness improves. Use the wildcard only when the agent should be allowed to use every such tool. To keep a fixed, least-privilege tool surface, list individual selectors.


| Selector | Capability | 
| --- | --- | 
|  `shell`  | Runs shell commands in the harness filesystem. Use it for command-line tools and scripts. | 
|  `read`, `write`, `edit`  | Separately permit viewing a file, creating or replacing a file, and making targeted changes to an existing file. | 
|  `file_operations`  | Compatibility selector that grants `read`, `write`, and `edit`. The model uses the separate filesystem tools. | 
|  `todo_write`  | Lets the agent record and update a task plan. It is useful for tracking multi-step work. | 
|  `retrieve_context`  | Moves each tool result larger than approximately 1,500 tokens out of the agent’s context and leaves a shorter preview in its place. The agent can use `retrieve_context` to retrieve the full result. | 
|  `subagent`  | Lets the agent delegate a self-contained task to a fresh child agent and receive its result. The child is not a separately configured harness. The child gets the agent’s built-in, MCP server, and Gateway tools other than `subagent`, or a subset of them that the agent chooses when it delegates. When `retrieve_context` is permitted, the child always gets `retrieve_context` and its previews, even if the agent leaves it out of the subset. Browser, Code Interpreter, and inline functions stay with the parent agent. The child shares the invocation’s limits and your tool-call lifecycle hooks. | 
|  `web_fetch`  | Retrieves content from a URL for the agent to inspect. | 

The `allowedTools` parameter controls which tools the agent can use. Use a plain selector such as `read`, a built-in selector such as `@builtin/read`, or `@builtin` for all built-in tools.

**Token overhead from tool definitions**  
Tool definitions count toward model input tokens even when the agent doesn’t call the tools. The current recommended built-in tool set adds approximately 3,000 input tokens to each model request. The exact overhead varies by model and can change as built-in tool definitions evolve.  
For supported Amazon Bedrock models using `converse_stream`, the harness automatically includes the system prompt, tool definitions, and conversation history in prompt caching. After the cache is populated, repeated model calls with an unchanged effective tool set can reuse the cached tool-definition tokens. Cache reads use the model’s lower cache-read price instead of its regular input-token price; creating or refreshing the entry uses the model’s cache-write price. Prompt caching does not remove the tool definitions from the model context. Use `allowedTools` to expose only the tools needed for a request and reduce context usage. See [Automatic prompt caching](harness-models.md#harness-prompt-caching) for model support, cache behavior, and pricing details.

Supported patterns:


| Pattern | Example | Matches | 
| --- | --- | --- | 
|  `*`  |  `"*"`  | All tools | 
| Plain name |  `"shell"`  | Builtin by name | 
| Builtin glob |  `"file_*"`  |  `file_operations`  | 
|  `@builtin`  |  `"@builtin"`  | All builtin tools | 
|  `@builtin/name`  |  `"@builtin/shell"`  | Specific builtin | 
|  `@name` (remote MCP server) |  `"@exa"`  | All tools from the MCP server named `exa`  | 
|  `@name` (Gateway) |  `"@my-gateway"`  | All tools from the Gateway named `my-gateway`  | 
|  `@name` (Browser) |  `"@browser"`  | The Browser tool named `browser`  | 
|  `@name` (Code Interpreter) |  `"@code_interpreter"`  | The Code Interpreter tool named `code_interpreter`  | 
|  `@name` (inline function) |  `"@approve_purchase"`  | The inline function named `approve_purchase`  | 
|  `@name/tool` (MCP server) |  `"@git/git_status"`  | Specific MCP tool | 
|  `@name/tool` (Gateway) |  `"@my-gateway/orders___StartExecution"`  | Specific Gateway tool, named `<target-name>___<tool-name>`  | 
|  `@name/glob`  |  `"@git/read_*"`  | Glob within a configured tool | 
|  `@*/tool`  |  `"@*-mcp/status"`  | Glob across configured tools | 

In `@name`, `name` is the `name` field of the configured tool in `tools`. A plain name matches only built-in tools. To select a configured tool, use `@<name>`. For example, `"approve_purchase"` matches nothing, and `"@approve_purchase"` selects the inline function.

Each `allowedTools` entry can be 1–64 characters long. A selector for one Gateway tool contains the gateway name and the full tool name, as in `@<name>/<target-name>___<tool-name>`. If that selector is longer than 64 characters, use a shorter glob that matches only the tools you want, such as `"@my-gateway/orders___Start*"`. You can also give the Gateway target a shorter name.

The following list keeps `shell`, `read`, the Code Interpreter, and the inline function from the AWS CLI/boto3 example in [Add tools](#harness-add-tools), and leaves out every other tool:

```python
allowedTools=["shell", "read", "@code_interpreter", "@approve_purchase"]
```

**Note**  
 `allowedTools` scopes LLM tool selection during `InvokeHarness` only. It does not affect [InvokeAgentRuntimeCommand](https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/runtime-execute-command.html), which is a separate API with its own IAM action (`bedrock-agentcore:InvokeAgentRuntimeCommand`) that executes commands directly without passing through the LLM. To prevent direct command execution, do not grant `bedrock-agentcore:InvokeAgentRuntimeCommand` in your IAM policies.

## Add tools
<a name="harness-add-tools"></a>

**Remote MCP security**  
Remote MCP connections originate inside the harness session microVM. MCP URLs can point to public or private endpoints that the runtime can reach.

Before you invoke the harness for less-trusted application users, validate or replace caller-supplied tool configurations, including MCP URLs and headers. Scope the execution role and AgentCore Identity access to the resources and credentials the harness needs. For more information, see [Trust boundary and input validation](harness-security.md#harness-trust-boundary) and [MicroVM Metadata Service (MMDS)](security-credentials-management.md#mmds).

**Example**  
Pass `tools` at create, update, or invoke time:  

```python
tools = [
    # MCP server
    {
        "type": "remote_mcp",
        "name": "exa",
        "config": {"remoteMcp": {"url": "https://mcp.exa.ai/mcp"}},
    },
    # MCP server with authentication headers (plain text)
    {
        "type": "remote_mcp",
        "name": "my-private-mcp",
        "config": {"remoteMcp": {
            "url": "https://mcp.example.com/api",
            "headers": {"Authorization": "Bearer <your-token>"}
        }},
    },
    # MCP server with API key stored in AgentCore Identity Token Vault.
    # Use ${arn:...} to reference a credential provider - the ARN is resolved
    # to the actual API key at invocation time.
    {
        "type": "remote_mcp",
        "name": "exa-secure",
        "config": {"remoteMcp": {
            "url": "https://mcp.exa.ai/mcp",
            "headers": {"x-api-key": "${arn:aws:bedrock-agentcore:us-west-2:123456789012:token-vault/default/apikeycredentialprovider/my-exa-key}"}
        }},
    },
    # MCP server that requires IAM authentication. The harness signs each request
    # with SigV4 using the harness execution role. Set service to the signing name
    # of the endpoint, for example lambda for a Lambda function URL. If you omit
    # region, the harness Region is used.
    {
        "type": "remote_mcp",
        "name": "my-iam-mcp",
        "config": {"remoteMcp": {
            "url": "https://<url-id>.lambda-url.us-west-2.on.aws/mcp",
            "outboundAuth": {"awsIam": {"service": "lambda"}}
        }},
    },
    # For managed credential rotation and OAuth-protected tools, put your MCP server
    # behind AgentCore Gateway and use AgentCore Identity instead of raw headers.
    #
    # AgentCore Gateway with SigV4 auth (default)
    {
        "type": "agentcore_gateway",
        "name": "my-gateway",
        "config": {"agentCoreGateway": {"gatewayArn": "arn:aws:bedrock-agentcore:us-west-2:123456789012:gateway/my-gateway"}},
    },
    # AgentCore Gateway with OAuth auth
    {
        "type": "agentcore_gateway",
        "name": "my-oauth-gateway",
        "config": {"agentCoreGateway": {
            "gatewayArn": "arn:aws:bedrock-agentcore:us-west-2:123456789012:gateway/my-oauth-gateway",
            "outboundAuth": {"oauth": {
                "providerArn": "arn:aws:bedrock-agentcore:us-west-2:123456789012:token-vault/default/oauth2credentialprovider/my-oauth-provider",
                "scopes": ["read", "write"]
            }}
        }},
    },
    # AgentCore Browser
    {"type": "agentcore_browser", "name": "browser"},
    # AgentCore Code Interpreter
    {"type": "agentcore_code_interpreter", "name": "code_interpreter"},
    # Inline function - executes on the client side, not on the harness VM.
    # When the agent calls this tool, the call is returned to your code for handling.
    {
        "type": "inline_function",
        "name": "approve_purchase",
        "config": {
            "inlineFunction": {
                "description": "Request human approval for a purchase.",
                "inputSchema": {
                    "type": "object",
                    "properties": {
                        "item": {"type": "string"},
                        "amount": {"type": "number"},
                    },
                    "required": ["item", "amount"],
                },
            }
        },
    },
]

response = client.invoke_harness(
    harnessArn=HARNESS_ARN,
    runtimeSessionId=SESSION_ID,
    tools=tools,
    messages=[{"role": "user", "content": [{"text": "Find a mechanical keyboard under $200 and request approval."}]}],
)
```
Set the harness tools with the `--tools` JSON when you add it to a project. Include only the tool entries that the harness needs:  

```bash
agentcore add harness \
  --name my_agent \
  --tools '[
    {"type":"remote_mcp","name":"exa","config":{"remoteMcp":{"url":"https://mcp.exa.ai/mcp"}}},
    {"type":"remote_mcp","name":"exa-secure","config":{"remoteMcp":{"url":"https://mcp.exa.ai/mcp","headers":{"x-api-key":"${arn:aws:bedrock-agentcore:us-west-2:123456789012:token-vault/default/apikeycredentialprovider/my-exa-key}"}}}},
    {"type":"remote_mcp","name":"my-iam-mcp","config":{"remoteMcp":{"url":"https://<url-id>.lambda-url.us-west-2.on.aws/mcp","outboundAuth":{"awsIam":{"service":"lambda"}}}}},
    {"type":"agentcore_browser","name":"browser"},
    {"type":"agentcore_code_interpreter","name":"code-interpreter"},
    {"type":"agentcore_gateway","name":"my-gateway","config":{"agentCoreGateway":{"gatewayArn":"arn:aws:bedrock-agentcore:us-west-2:123456789012:gateway/my-gateway","outboundAuth":{"awsIam":{}}}}},
    {"type":"inline_function","name":"approve_purchase","config":{"inlineFunction":{"description":"Request human approval for a purchase","inputSchema":{"type":"object","properties":{"item":{"type":"string"},"amount":{"type":"number"}},"required":["item","amount"]}}}}
  ]'
agentcore deploy
```
Use the SDK when you need to override the tools for one invocation without changing the deployed harness.

## Model Context Protocol (MCP) versions
<a name="harness-mcp-protocol-versions"></a>

You don’t need to configure the MCP version for `remote_mcp` and `agentcore_gateway` tools. The harness selects it for each tool automatically. This section explains how the harness selects the version and what changes for your server on version `2026-07-28`.

### Version selection
<a name="harness-mcp-version-selection"></a>
+ If the server offers MCP version `2026-07-28`, the harness uses it. An AgentCore gateway offers it when `2026-07-28` is in the `supportedVersions` of its `protocolConfiguration.mcp`.
+ Otherwise, the harness falls back to the `2025-11-25` `initialize` handshake. The fallback adds one extra request each time the harness connects. For a `remote_mcp` tool, the harness connects once for each runtime session. For an `agentcore_gateway` tool, it connects once for each invocation. A server that rejects the extra request answers at once. A server that never responds to it delays the fallback by 10 seconds.

### Session state
<a name="harness-mcp-session-state"></a>

Version `2026-07-28` has no MCP sessions, so the harness doesn’t send or receive an `Mcp-Session-Id` header. If your server needs to keep state across tool calls, take that state from each call. For example, read it from an explicit handle argument or a request header. Don’t assume that two calls share any server-side state, whether they are in the same runtime session or not. A server that keys state on the MCP session must not offer `2026-07-28`, so that the harness uses `2025-11-25`.

### Server information in tool results
<a name="harness-mcp-server-info"></a>

A `2026-07-28` server adds its name and version to each tool result. The server puts them in the result’s `_meta` as `io.modelcontextprotocol/serverInfo`. The harness keeps this value as tool result metadata. It appears in `toolResultMetadata` stream events, in [`afterToolCall` hook](harness-lifecycle-hooks.md) events, and in session history. Results from `2025-11-25` servers don’t include it.

### TLS and connection errors
<a name="harness-mcp-tls-errors"></a>

The harness verifies MCP server Transport Layer Security (TLS) certificates against its operating system’s trust store. If the `2025-11-25` handshake fails with an HTTP error, the tool load error includes the HTTP status and URL. If the response carries an MCP error message, the tool load error includes that message instead.

## Connections
<a name="harness-connections-tools"></a>

**Preview release**  
Connections for AgentCore harness are in public preview release for Amazon Bedrock AgentCore and are subject to change.

A connection gives the agent the tools of an external service through an AWS-maintained connector. An administrator creates the connection and provides the shared credential, such as an API key or personal access token. You attach the connection to the harness as a tool. AgentCore handles the connector endpoint, the credential, the backing gateway, and tool synchronization. For the list of services, see [Supported connectors](connections-connectors.md).

To attach connections in the console, do the following:

1. In the navigation pane, under **Agents**, choose **My agents**.

1. Choose **Create harness**, or choose an existing harness and then choose **Edit**.

1. In the **Tools** section, turn on **Connections**.

   The harness uses all of the connections in your account that are managed by your default gateway. The **Included connections** table lists each connection with its provider and tools.

1. Choose **Create harness**, or **Save changes** if you’re editing a harness.

On the harness **Configuration** tab, each attached connection appears in the **Tools** section with the type **Connection**. For the full administrator and developer workflows, see [How connections work](connections-how-it-works.md).

## Web search
<a name="harness-web-search"></a>

To give your agent web search, put the [Web Search Tool](gateway-target-connector-web-search-tool.md) connector behind an [AgentCore Gateway](gateway.md) and attach that gateway to your harness as an `agentcore_gateway` tool. The gateway exposes web search as a standard MCP `WebSearch` tool. Your agent discovers and calls it like any other gateway tool. AgentCore Gateway serves all queries entirely within AWS. For more information about the privacy model and the purpose-built web index, see the Web Search Tool connector page.

**Region availability**  
Web Search Tool is available in multiple AWS Regions. For the current list, see [Availability](gateway-target-connector-web-search-tool.md#gateway-target-connector-web-search-tool-availability) on the Web Search Tool connector page. Create the gateway and harness in a supported Region.

Complete the following steps to set up web search for your harness.

1.  **Create the gateway and connector target.** Follow the steps in [Set up Web Search Tool](gateway-add-target-api-target-config.md#gateway-add-target-api-connector-web-search-setup) to create a Gateway (MCP protocol, `AWS_IAM` inbound auth) and add a target with `connectorId: "web-search"`. That target needs a Gateway service role with `bedrock-agentcore:InvokeWebSearch` on the connector. For more information, see [Configure the Gateway Service Role](gateway-add-target-api-target-config.md#gateway-add-target-api-connector-web-search-service-role). Note the gateway ARN once it reaches `READY`.

1.  **Grant the harness execution role access.** The harness execution role (distinct from the Gateway service role in the previous step) needs `bedrock-agentcore:InvokeGateway` on the gateway ARN. For more information about the required permissions, see the [AgentCore Gateway](harness-security.md) optional-permissions policy in the security topic. If your harness uses managed memory, the execution role also needs the [AgentCore Memory](harness-security.md) permissions. The agent reads and writes session memory on each invocation.

1.  **Attach the gateway to the harness.** Add it as an `agentcore_gateway` tool with the default `AWS_IAM` outbound auth. The following examples show how to attach the gateway at create time.

**Example**  
Attach the gateway at create time (or pass `tools` on `update_harness` / `invoke_harness`):  

```python
tools = [
    {
        "type": "agentcore_gateway",
        "name": "web-search",
        "config": {"agentCoreGateway": {
            "gatewayArn": "arn:aws:bedrock-agentcore:us-east-1:123456789012:gateway/my-web-search-gateway",
            "outboundAuth": {"awsIam": {}}
        }},
    },
]

client.create_harness(
    harnessName="research_agent",
    executionRoleArn="arn:aws:iam::123456789012:role/MyHarnessRole",
    tools=tools,
)
```
The gateway’s tools are now available to the agent. Invoke the harness with a prompt that needs current information:  

```python
response = client.invoke_harness(
    harnessArn=HARNESS_ARN,
    runtimeSessionId=SESSION_ID,
    messages=[{"role": "user", "content": [{"text": "Search the web for the latest AWS announcements and cite your sources."}]}],
)
```
With the AgentCore CLI, you can declare the gateway and its web-search connector target in the project instead of following the setup page. Deploy the project in `us-east-1`. On the first deploy, `--region us-east-1` sets the Region of the default deployment target.  

```bash
agentcore add gateway --name wsgw --protocol-type MCP --authorizer-type AWS_IAM
agentcore add gateway-connector --gateway wsgw --connector web-search --name web-search
agentcore deploy --region us-east-1
```
Run `agentcore status --json` and copy the `arn` of the `wsgw` gateway. Use it as the `gatewayArn` value in the `--tools` JSON:  

```bash
# Attach the web-search gateway to your harness
agentcore add harness \
  --name research_agent \
  --tools '[{"type":"agentcore_gateway","name":"web-search","config":{"agentCoreGateway":{"gatewayArn":"<wsgw-gateway-arn>","outboundAuth":{"awsIam":{}}}}}]'

# Deploy, then invoke
agentcore deploy
agentcore invoke --harness research_agent \
  --prompt "Search the web for the latest AWS announcements and cite your sources."
```

## Web answer
<a name="harness-web-answer"></a>

To give your agent finished, cited answers to questions that need current web information, put the [Web Answer](gateway-target-connector-web-answer-tool.md) connector behind an AgentCore Gateway and attach that gateway to your harness as an `agentcore_gateway` tool. The gateway exposes the connector as an MCP `<target-name>___WebAnswer` tool. Your agent calls it with a question and gets back an answer with citations, instead of raw search results.

**Region availability**  
Web Answer is available in US East (N. Virginia) `us-east-1`. Create the gateway and harness in that Region.

Complete the following steps to set up Web Answer for your harness.

1.  **Create the gateway and connector target.** Follow the steps in [Set up Web Answer](gateway-add-target-api-target-config.md#gateway-add-target-api-connector-web-answer-setup) to create a Gateway (MCP protocol, `AWS_IAM` inbound auth) in `us-east-1` and add a target with `connectorId: "web-answer"`. That target needs a Gateway service role with `bedrock-agentcore:InvokeWebAnswer` on the connector. For more information, see [Configure the Gateway Service Role](gateway-add-target-api-target-config.md#gateway-add-target-api-connector-web-answer-service-role). Note the gateway ARN once it reaches `READY`.

1.  **Grant the harness execution role access.** The harness execution role (distinct from the Gateway service role in the previous step) needs `bedrock-agentcore:InvokeGateway` on the gateway ARN. For more information about the required permissions, see the [AgentCore Gateway](harness-security.md) optional-permissions policy in the security topic. If your harness uses managed memory, the execution role also needs the [AgentCore Memory](harness-security.md) permissions.

1.  **Attach the gateway to the harness.** Add it as an `agentcore_gateway` tool with the default `AWS_IAM` outbound auth. The following examples show how to attach the gateway at create time.

**Example**  
Attach the gateway at create time (or pass `tools` on `update_harness` / `invoke_harness`):  

```python
tools = [
    {
        "type": "agentcore_gateway",
        "name": "web-answer",
        "config": {"agentCoreGateway": {
            "gatewayArn": "arn:aws:bedrock-agentcore:us-east-1:123456789012:gateway/my-web-answer-gateway",
            "outboundAuth": {"awsIam": {}}
        }},
    },
]

client.create_harness(
    harnessName="research_agent",
    executionRoleArn="arn:aws:iam::123456789012:role/MyHarnessRole",
    tools=tools,
)
```
The Web Answer tool is now available to the agent. Invoke the harness with a question that needs current information:  

```python
response = client.invoke_harness(
    harnessArn=HARNESS_ARN,
    runtimeSessionId=SESSION_ID,
    messages=[{"role": "user", "content": [{"text": "What are the Basel III minimum requirements for Tier 1 capital? Cite your sources."}]}],
)
```

You can also add a Web Search Tool target and a Web Answer target to the same gateway, so the agent can choose raw results or a finished answer for each question.

## Inline function calls
<a name="harness-inline-functions"></a>

Inline functions let you define a tool that executes in your code, not on the harness. This is useful for human-in-the-loop approvals, calling internal APIs, or any logic you want to control client-side.

**Example**  
Pass an inline function tool at invoke time:  

```python
import json

tools = [{
    "type": "inline_function",
    "name": "get_weather",
    "config": {"inlineFunction": {
        "description": "Get the current weather for a city.",
        "inputSchema": {
            "type": "object",
            "properties": {"city": {"type": "string"}},
            "required": ["city"]
        }
    }}
}]

# 1. Invoke with the inline function tool
response = client.invoke_harness(
    harnessArn=HARNESS_ARN,
    runtimeSessionId=SESSION_ID,
    tools=tools,
    messages=[{"role": "user", "content": [{"text": "What's the weather in Seattle?"}]}],
)

# 2. Capture the toolUseId and input, then wait for the handoff boundary
tool_use_id = None
tool_block_index = None
tool_input = None
last_stop_reason = None
for event in response["stream"]:
    if "contentBlockStart" in event:
        content_block_start = event["contentBlockStart"]
        start = content_block_start.get("start", {})
        if (
            tool_use_id is None
            and "toolUse" in start
            and start["toolUse"].get("name") == "get_weather"
        ):
            tool_use_id = start["toolUse"]["toolUseId"]
            tool_block_index = content_block_start["contentBlockIndex"]
    if "contentBlockDelta" in event:
        content_block_delta = event["contentBlockDelta"]
        delta = content_block_delta.get("delta", {})
        if (
            content_block_delta.get("contentBlockIndex") == tool_block_index
            and "toolUse" in delta
        ):
            tool_input = (tool_input or "") + delta["toolUse"].get("input", "")
    if "messageStop" in event:
        last_stop_reason = event["messageStop"].get("stopReason")

if last_stop_reason != "tool_use" or tool_use_id is None:
    raise RuntimeError("The inline function was not handed off for execution.")

# 3. Execute the tool yourself and send the matching result back
tool_arguments = json.loads(tool_input or "{}")
# Run your client-side implementation with tool_arguments.
tool_result = "72°F, partly cloudy"
response = client.invoke_harness(
    harnessArn=HARNESS_ARN,
    runtimeSessionId=SESSION_ID,
    tools=tools,
    messages=[{
        "role": "user",
        "content": [{
            "toolResult": {
                "toolUseId": tool_use_id,
                "content": [{"text": tool_result}],
                "status": "success",
            }
        }],
    }],
)
```
Use the same `runtimeSessionId` for both requests. The harness stores the authoritative assistant `toolUse` and pending execution in that session. The follow-up request needs only the matching user `toolResult`. If you resend the assistant `toolUse`, the harness ignores that copy and resumes the original execution from session state. If you supplied the inline tool as an `InvokeHarness` override, include it again so the pending tool remains available. A missing, duplicate, stale, or replayed result cannot resume the handoff.
For adjacent inline function calls in one model response, return the pending result and any immediately following results in one follow-up request. The harness processes them in order. If a harness-executed tool separates two inline calls, wait for another `tool_use` handoff before returning the later result.  
Before using an `after_tool_call` event for an inline function as an authorization or audit signal, read [Use tool-call hooks with inline functions](harness-lifecycle-hooks.md#harness-hook-inline-functions).  
Consume `response["stream"]` to receive the streamed tool result and any subsequent agent output. If the last `messageStop` has `stopReason` set to `tool_use`, repeat the handoff flow for the next inline function.
Add an inline function tool to a harness:  

```bash
agentcore add harness \
  --name my_agent \
  --tools '[{"type":"inline_function","name":"get_weather","config":{"inlineFunction":{"description":"Get the current weather for a city.","inputSchema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}}]'
agentcore deploy
```
The CLI stores the tool in the `tools` collection of `app/my_agent/harness.yaml`. When the agent calls the inline function, `agentcore invoke --harness my_agent` shows the tool call and the turn ends with `stopReason` set to `tool_use`. To return the result and continue the session, use the SDK flow in the preceding tab.

Learn more about each tool:
+  [AgentCore Gateway](gateway.md) · [create a gateway](gateway-create.md) · [policies](policy.md) 
+  [Connections](connections.md) · [how connections work](connections-how-it-works.md) · [supported connectors](connections-connectors.md) 
+  [AgentCore Browser](browser-tool.md) · [browser profiles](browser-profiles.md) · [session recording](browser-session-recording.md) 
+  [AgentCore Code Interpreter](code-interpreter-tool.md) · [preinstalled libraries](code-interpreter-preinstalled-libraries.md) 

## Related topics
<a name="_related_topics"></a>
+  [Models and instructions](harness-models.md) – Configure models and override per invocation
+  [Lifecycle hooks](harness-lifecycle-hooks.md) – Configure hooks to validate invocations and tool calls
+  [Environment and filesystem](harness-environment.md) – Bring your own container and run shell commands
+  [Security and access controls](harness-security.md) – Configure the harness execution role and control tool access
+  [API Documentation](harness-get-started.md#api-documentation) 
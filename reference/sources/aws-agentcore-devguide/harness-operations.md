

# Observability and cost controls

This page covers monitoring your harness, controlling execution costs, and managing resource tags.

## Observability
<a name="harness-observability"></a>

Every harness invocation automatically generates traces, logs, and metrics through [AgentCore Observability](observability.md) in CloudWatch. Model calls, tool invocations, memory operations, and shell commands each appear with timing and payload details. Before you can view traces, turn on CloudWatch Transaction Search in your account and Region. For instructions on enabling CloudWatch Transaction Search, see [Enabling CloudWatch Transaction Search](observability-configure.md#observability-configure-builtin-cw). Without Transaction Search, the harness can’t deliver spans, and its runtime logs show span export errors (`Failed to export span batch`).

Traces, logs, and metrics flow to CloudWatch through the harness execution role. View them on the [AgentCore observability](https://console.aws.amazon.com/bedrock-agentcore/observability) page or the [CloudWatch generative AI observability](https://console.aws.amazon.com/cloudwatch/home#/gen-ai-observability/agent-core/agents) page, or query programmatically through the CloudWatch Logs and X-Ray APIs.

For more information about setup, see [Get started with AgentCore Observability](observability-get-started.md). When you deploy with the AgentCore CLI, `agentcore deploy` enables Transaction Search for you. To opt out, run `agentcore config transactionSearch false`.

Learn more: [Observability overview](https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/observability.html) · [metrics](https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/observability-runtime-metrics.html) · [telemetry](https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/observability-telemetry.html) 

## CloudTrail
<a name="harness-cloudtrail"></a>

Harness operations are logged to AWS CloudTrail as management events (control plane) and data events (data plane). In CloudTrail, harness resources appear under the `AWS::BedrockAgentCore::Runtime` resource type rather than a harness-specific type. Harness is a managed abstraction over AgentCore Runtime, and CloudTrail events reflect the underlying runtime resource for consistency.

All harness CloudTrail events use `resources.type` = `AWS::BedrockAgentCore::Runtime`. The event names are:
+  `CreateHarness`, `UpdateHarness`, `DeleteHarness`, `GetHarness`, `ListHarnesses` (management events)
+  `InvokeAgentRuntime`, `InvokeAgentRuntimeCommand`, `InvokeAgentRuntimeCommandShell` (data events)

**Note**  
Data plane operations appear as `InvokeAgentRuntime`, `InvokeAgentRuntimeCommand`, and `InvokeAgentRuntimeCommandShell` in CloudTrail, matching the underlying Runtime API. The `resources.ARN` field contains the harness ARN for control plane events and the runtime ARN for data plane events.

## Understand harness costs
<a name="harness-costs"></a>

There is no additional charge for the harness itself. You pay standard rates for the underlying capabilities that the harness uses. For current rates, see [Amazon Bedrock AgentCore pricing](https://aws.amazon.com/bedrock/agentcore/pricing/) and the pricing page for your model provider.

The following table describes the capabilities that can incur charges when you use the harness.


| Capability | When charges apply | What determines usage | 
| --- | --- | --- | 
| AgentCore Runtime | AgentCore Runtime starts a microVM for every harness session. | AgentCore Runtime bills for actual CPU consumed and peak memory consumed each second from microVM startup through termination, including system overhead. CPU charges don’t apply during model or tool I/O wait if no background process uses CPU. Memory remains billable while the session runs. | 
| Model inference | The model provider bills each time the agent calls the configured model. One harness invocation can make multiple model calls. | The provider calculates charges from input and output tokens. Input includes the system prompt, conversation history, retrieved memory, skill instructions, and definitions for allowed tools. For tool-definition overhead, see [Tools](harness-tools.md). | 
| AgentCore Memory | AgentCore Memory bills when the harness writes events or retrieves records. Managed Memory is enabled by default; charges also apply to attached Memory. | AgentCore Memory meters new short-term events, stored long-term memory records, and long-term memory retrieval requests. | 
| AgentCore Browser and Code Interpreter | Browser and Code Interpreter bill when the agent uses these configured tools. | Each service meters active CPU and memory consumption for its sessions. Their tool definitions can still add model input tokens when allowed, even if the agent doesn’t call them. | 
| AgentCore Gateway, Web Search, and Web Answer | Gateway bills when the harness discovers or invokes tools, performs searches, or uses indexed tools. Web Search bills when the harness submits a query. Web Answer bills when the harness asks a question. | Gateway meters API operations, search queries, and indexed tools, as applicable. Web Search meters its queries separately. Web Answer meters its calls separately. | 
| Observability | CloudWatch bills for the traces, logs, and metrics that every invocation emits. | CloudWatch meters ingestion, storage, and query usage. | 
| Storage and network | Storage and network services bill when you use a custom container, persistent filesystems, or data transfer. | Amazon ECR meters image storage. Amazon S3 and EFS meter resource usage. Standard data transfer rates apply to network traffic. | 

### Estimate Runtime cost
<a name="_estimate_runtime_cost"></a>

Runtime billing uses per-second active consumption rather than provisioned instance time:

```text
CPU cost = consumed vCPU-seconds / 3,600 * vCPU-hour rate
Memory cost = sum of peak GB consumed in each second / 3,600 * GB-hour rate
```

Don’t estimate CPU cost from wall-clock invocation or session duration alone. Model and tool I/O waits don’t incur CPU charges when no other process uses CPU. However, memory consumption remains billable. A shorter `idleRuntimeSessionTimeout` can reduce how long memory remains billable after the last invocation, at the cost of more frequent cold starts.

### Measure and attribute usage
<a name="_measure_and_attribute_usage"></a>
+ Read `metadata` events in the invocation stream for model token usage.
+ Use [AgentCore Observability](observability.md) traces, CloudWatch Logs, and X-Ray APIs to identify model calls, tool calls, memory operations, and their duration. Observability explains activity but is not a billing report.
+ Use AWS Cost Explorer or the AWS Cost and Usage Report for billed usage. Activate your harness tags as cost allocation tags to filter supported charges.

AgentCore copies the tags that you specify in `CreateHarness` to the managed Runtime, Runtime endpoint, and managed Memory when it creates them. Later tag changes on the harness don’t update tags on these resources, so include cost allocation tags in `CreateHarness`. For details, see [Tags](#harness-tags). Tag separately created resources, such as Gateway, EFS, S3, or a bring-your-own Memory resource, independently.

## Control cost with limits
<a name="harness-limits"></a>

Set hard caps so a runaway agent can’t burn through resources:
+  ** `maxIterations` ** - reasoning/action cycles per invocation. Default 75.
+  ** `timeoutSeconds` ** - wall-clock timeout for a single invocation. Default 3600.
+  ** `maxTokens` ** - token budget per invocation. Default N/A.
+  ** `idleRuntimeSessionTimeout` ** - how long an idle microVM stays warm. Default 900. Valid range 60–28800, and must be less than or equal to `maxLifetime`.
+  ** `maxLifetime` ** - maximum lifetime of a microVM session. Default 28800. Valid range 60–28800 (8 hours).

All limits are optional; omit them to use service defaults. Because harness is backed by AgentCore Runtime, harness invocations are also subject to Runtime service quotas. For more information, see [AgentCore harness Service Quotas](https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/bedrock-agentcore-limits.html#harness-service-limits) and [AgentCore Runtime Service Quotas](https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/bedrock-agentcore-limits.html#runtime-service-limits).

**Example**  

```bash
aws bedrock-agentcore-control update-harness \
  --harness-id "MyHarness-UuFdkQoXSL" \
  --max-iterations 50 \
  --timeout-seconds 1800 \
  --max-tokens 8192
```
Or override on a single invocation by passing `maxIterations`, `timeoutSeconds`, or `maxTokens` in `invoke_harness`.
Set defaults:  

```bash
agentcore add harness \
  --name bounded_agent \
  --max-iterations 50 \
  --timeout-seconds 1800 \
  --max-tokens 8192 \
  --truncation '{"strategy":"sliding_window"}' \
  --lifecycle-config '{"idleRuntimeSessionTimeout":600,"maxLifetime":14400}'
agentcore deploy
```
The `strategy` field in the `--truncation` JSON accepts `sliding_window`, `summarization`, or `none`. The lifecycle values are in seconds. Use the SDK when you need to override limits for a single invocation.

## Tags
<a name="harness-tags"></a>

Apply tags to your harness for cost allocation and access control.

**Example**  

```bash
aws bedrock-agentcore-control create-harness \
  --harness-name "MyHarness" \
  --execution-role-arn "arn:aws:iam::123456789012:role/MyHarnessRole" \
  --tags '{"team": "platform", "environment": "staging"}'
```
Set tags when you add the harness:  

```bash
agentcore add harness \
  --name MyHarness \
  --tags '{"team":"platform","environment":"staging"}'
agentcore deploy
```

AgentCore copies tags to the resources that it creates for a harness only when it creates them:
+ The managed Runtime, its `DEFAULT` Runtime endpoint, and the managed Memory get the tags that you specify in `CreateHarness`.
+ A harness endpoint that you create with `CreateHarnessEndpoint`, and the Runtime endpoint that AgentCore creates for it, get only the tags that you specify in that request, not the harness tags.
+ AgentCore doesn’t copy tag keys that begin with `aws:`, such as the `aws:cloudformation:*` tags that AWS CloudFormation adds, to the managed Runtime, Runtime endpoints, or Memory.

Tags that you later add or remove on the harness with `TagResource` or `UntagResource` apply to the harness only. `UpdateHarness` and `UpdateHarnessEndpoint` don’t change tags on existing managed resources. Separately created resources retain their own tags.

## Related topics
<a name="_related_topics"></a>
+  [Memory](harness-memory.md) - memory persists conversation context across sessions
+  [Environment and filesystem](harness-environment.md) - environment variables and custom containers
+  [Interactive shells (terminals)](harness-command-shell.md) - interactive terminal access to harness sessions
+  [Security and access controls](harness-security.md) - execution role policy and IAM permissions
+  [API Documentation](harness-get-started.md#api-documentation) 
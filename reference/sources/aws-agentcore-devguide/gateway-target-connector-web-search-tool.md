

# Getting ranked web search results with the Web Search Tool connector

AI agents are transforming how organizations interact with information, but they face a fundamental limitation: their knowledge is frozen at training time. When a user asks about today’s stock prices or a software release that shipped an hour ago, an agent relying solely on its training data cannot provide accurate answers.

Building custom web search integrations to solve this is costly — procuring third-party search APIs, managing keys and quotas and rate limits, parsing inconsistent result formats across providers, building snippet extraction logic so models get relevant passages instead of raw HTML, reasoning about where customer queries travel and how data might be retained, and maintaining freshness and coverage over time. Each of these is a project in itself.

Web Search Tool on Amazon Bedrock AgentCore eliminates that complexity. It is a fully managed, MCP-compliant web search capability that lets your agents retrieve information from the web without any infrastructure overhead. It is available as a managed connector that you connect to your AgentCore Gateway. Agents discover it with a standard `tools/list` call and invoke it like any other Model Context Protocol tool. There are no search APIs to provision, no outbound credentials to manage, and no result-parsing glue to maintain.

If your agent needs a finished answer with citations instead of ranked results, use [Web Answer](gateway-target-connector-web-answer-tool.md).

To search the web directly from your code without a gateway, use [AgentCore Web Search](web-search-api.md). Its `InvokeWebSearch` API takes the search text in the `searchQuery` field. The MCP tool that this connector exposes takes it in the `query` field.

The following sections walk through the key capabilities, the architecture of the purpose-built web index, privacy guarantees, use cases, and how to set up Web Search Tool.

**Topics**
+ [Overview](#gateway-target-connector-web-search-tool-overview)
+ [Setting up Web Search Tool](#gateway-target-connector-web-search-tool-setup)
+ [Web Search Tool reference](#gateway-target-connector-web-search-tool-reference)
+ [Availability and acceptable use](#gateway-target-connector-web-search-tool-availability-use)

## Overview
<a name="gateway-target-connector-web-search-tool-overview"></a>

The following sections describe what Web Search Tool does, how it keeps your data private, how it works, and when to use it.

### Key capabilities
<a name="gateway-target-connector-web-search-tool-key-capabilities"></a>

The Web Search Tool connector provides these capabilities:
+  **Up-to-date information access** — Retrieve current web results with titles, URLs, snippets, and publication dates to ground agent responses in up-to-date information.
+  **Zero infrastructure management** — No third-party search APIs to provision or scaling to configure. The Gateway exposes web search as a standard MCP tool automatically.
+  **Framework agnostic** — Works with Strands Agents, LangChain, LangGraph, CrewAI, or any MCP-compatible client through the standard Model Context Protocol.
+  **Domain and date filtering** — Restrict searches with a target-level domain exclude list. In connector version `1.2.0` and later, targets also support a domain include list, and agents can pass per-request domain include and exclude lists and published-date bounds.
+  **Purpose-built web index** — Backed by an Amazon-operated web index spanning tens of billions of documents.
+  **Knowledge graph for high-confidence facts** — Grounds entities and their relationships to provide factual answers rather than leaving the model to infer them from extracted page text.
+  **Semantic snippet extraction** — Pulls semantically relevant passages from each web page, optimized for a model’s context window, rather than returning raw HTML or full pages.

### Purpose-built web index
<a name="gateway-target-connector-web-search-tool-web-index"></a>

Many solutions that add web search to an agent are wrappers over a third-party search engine. Web Search Tool on Amazon Bedrock AgentCore is different — it is backed by a web index that Amazon builds and operates directly.

 **Broad coverage**   
The index spans tens of billions of documents. That scale matters for coverage — long-tail questions about niche libraries or obscure product specifications can be more effectively answered when the index is broad rather than limited to the most popular pages.

 **Continuously updated**   
Amazon refreshes the index on an ongoing basis, reflecting new and changed content within minutes. For agents answering questions about price movements, or just-published announcements, that recency window is the difference between a grounded answer and a confidently wrong one. When your agent searches for "what happened today," the results reflect what actually happened today.

 **Knowledge graph for high-confidence facts**   
Web Search Tool includes a built-in knowledge graph that grounds entities and their relationships. For factual questions — such as who holds a role or when something was founded — the knowledge graph provides high-confidence answers rather than leaving the model to infer them from extracted page text. This reduces the kind of subtle factual drift that can occur when an agent stitches together an answer from snippets alone.

 **Semantic snippet extraction optimized for model context**   
Rather than handing the model a raw HTML dump or a full page, the tool performs semantically relevant snippet extraction. It pulls the passages from each web page that actually bear on the query and returns them in a form optimized for a model’s context window. The result is denser, more relevant context per token — the model sees the parts that matter and spends fewer tokens on boilerplate and navigation chrome, which helps improve the precision of cited answers.

### Private by design
<a name="gateway-target-connector-web-search-tool-privacy"></a>

For many enterprises, the question that stalls a web search rollout isn’t "does it work" — it’s "where do my users' queries go, and what happens to them?" Web Search Tool is built so those answers are straightforward.

 **Queries never leave AWS **   
When your agent issues a search, the query is served entirely within AWS infrastructure. Customer queries are not sent to a third-party search engine or routed outside AWS. The Gateway authenticates to the AWS-owned connector and routes the request internally, so the data path stays inside AWS end to end. For teams with data egress concerns, this removes an entire category of review.

### How it works
<a name="gateway-target-connector-web-search-tool-how-it-works"></a>

The Web Search Tool is a built-in **connector**. The Gateway handles schema management, parameter governance, endpoint resolution, and service authentication.

A Web Search Tool request moves through these stages:

1.  **Gateway setup** — Create a Gateway and add a Web Search Tool target using `connectorId: "web-search"`. The Gateway snapshots the tool schema and provisions the integration.

1.  **Tool discovery** — Your agent calls `tools/list` on the Gateway endpoint and discovers the `WebSearch` tool with its input schema.

1.  **Search invocation** — Your agent calls `tools/call` with a natural language query (up to 200 characters) and, in connector version `1.2.0` and later, optional request-level filters for domains and published dates. The Gateway authenticates to the backend and routes the request internally within AWS.

1.  **Structured results** — The tool returns results with semantically relevant text snippets, URLs, titles, and publication dates in both text and structured JSON formats.

1.  **Grounded response** — Your agent uses the results to compose a response with cited sources.

### Use cases
<a name="gateway-target-connector-web-search-tool-use-cases"></a>

Common use cases include:
+  **Up-to-date research** — Answer questions about current events, stock prices, or recent announcements by searching the web and synthesizing results with source citations.
+  **Fact-checking** — Verify claims in documents by searching for primary sources and confirming or correcting figures using knowledge graph-backed factual answers.
+  **Competitive intelligence** — Monitor competitor announcements, product launches, or pricing changes from public web sources.
+  **Stale knowledge elimination** — Give agents access to information published after their training cutoff, such as new software releases, policy changes, or breaking developments.

## Setting up Web Search Tool
<a name="gateway-target-connector-web-search-tool-setup"></a>

For instructions on how to create a Gateway Target with the Web Search Tool connector configuration, including setup examples using the Python SDK and CLI, see [Set up Web Search Tool](gateway-add-target-api-target-config.md#gateway-add-target-api-connector-web-search-setup) in the target configuration guide.

### Using with a harness
<a name="gateway-target-connector-web-search-tool-harness"></a>

To give an [AgentCore harness](harness.md) web search capability, attach the gateway that you created in Set up Web Search Tool to the harness as an `agentcore_gateway` tool. The harness execution role requires the `bedrock-agentcore:InvokeGateway` permission on the gateway ARN. For the end-to-end walkthrough, see [Tools](harness-tools.md) in the harness documentation.

### Using Web Search Tool with Claude
<a name="gateway-target-connector-web-search-tool-claude"></a>

Add Web Search Tool to Claude when you want Claude to answer with current, cited web results through a gateway in your own AWS account. Claude connects to the gateway as a custom connector.

Claude calls the gateway over Model Context Protocol (MCP) with an Open Authorization (OAuth) access token. For this reason, the gateway uses JSON Web Token (JWT) inbound authorization instead of AWS Identity and Access Management (IAM).

Before you begin, make sure that you have the following:
+ An AWS account in an AWS Region that offers Web Search Tool.
+ Permissions to create Amazon Cognito user pools and AgentCore gateways.
+ The [AgentCore command line interface (CLI)](https://github.com/aws/agentcore-cli) installed.
+ A Claude plan that supports custom connectors.

To create the user pool and app client, complete the following steps:

1. Open the Amazon Cognito console at https://console.aws.amazon.com/cognito/.

1. Create a user pool with a domain.

1. In the user pool, create an app client with a client secret.

1. For the app client, select the authorization code grant.

1. Add the `openid`, `email`, and `profile` scopes.

1. Add the callback URL `https://claude.ai/api/mcp/auth_callback`.

**Note**  
Instead of Amazon Cognito, you can use any OpenID Connect identity provider that supports the authorization code grant.

To create the gateway and the Web Search Tool target, complete the following steps:

1. Create an AgentCore CLI project without an agent. Run the following AgentCore CLI commands:

   ```bash
   agentcore create --name WebSearchClaude --project-name WebSearchClaude --no-agent
   cd WebSearchClaude
   ```

1. Add a gateway that uses your app client for JWT inbound authorization. In the following command, replace `<region>` with your Region code, `<user-pool-id>` with your user pool ID, and `<app-client-id>` with your app client ID. Then run the following AgentCore CLI command:

   ```bash
   agentcore add gateway --name web-search-claude --protocol-type MCP --authorizer-type CUSTOM_JWT \
     --discovery-url https://cognito-idp.<region>.amazonaws.com/<user-pool-id>/.well-known/openid-configuration \
     --allowed-clients <app-client-id> --no-semantic-search
   ```

   The `--no-semantic-search` option keeps Web Search Tool as the only tool on the gateway.

1. Add the Web Search Tool target. Run the following AgentCore CLI command:

   ```bash
   agentcore add gateway-target --name amazon-web-search --gateway web-search-claude --type connector --connector web-search
   ```

   To add a target-level domain exclude list, add the `--exclude-domains` option to the `add gateway-target` command.

1. Deploy the project. Run the following AgentCore CLI command:

   ```bash
   agentcore deploy -y
   ```

   The deploy output includes the gateway URL.

To add the connector in Claude, complete the following steps:

1. In Claude, add a custom connector.

1. For the server URL, enter the gateway URL from the deploy output.

1. Select the option to use your own OAuth client.

1. Enter the app client ID and secret.

1. Sign in with a user from your user pool.

Claude lists the tool as **Web Search** and marks it read-only.

Connector version `1.3.0` adds the tool annotations that Claude uses. Targets that you create without a version use `1.3.0`, the default. To use an existing target with Claude, update the target to `1.3.0`. For more information about connector versions, see [Connector versions](gateway-target-connector-versions.md).

The citation requirements in [Acceptable use](#gateway-target-connector-web-search-tool-acceptable-use) apply to answers that Claude shows to your users.

### Configure filters
<a name="gateway-target-connector-web-search-tool-domain-filtering"></a>

Web Search Tool supports target-level domain filters and request-level domain and published-date filters. The filters compose on every request:
+  **Target-level domain exclude list and include list.** When setting up the target, the administrator configures lists of domains that the target excludes from or restricts every search to. Both lists are hidden from the calling agent and applied to every request that flows through the target.
+  **Request-level filters (connector version `1.2.0` and later).** The calling agent can pass an optional `filters` object with each `tools/call` request:
  +  `filters.domainFilter` — `include` and `exclude` lists, up to 100 domains per list. Web Search Tool returns results only from domains on the `include` list and drops any result whose domain appears on the `exclude` list.
  +  `filters.publishedDateFilter` — `from` and `to` bounds, inclusive, ISO-8601 UTC. Web Search Tool returns only results with a published date that falls on or between the `from` and `to` dates.

Request-level filters compose with the target-level exclude list and include list:
+ A domain is dropped from results if it appears on either the target-level exclude list or the request-level exclude list.
+ Web Search Tool returns a domain only if it appears on every include list that is set:
  + If only one include list is set, Web Search Tool honors that list.
  + If both include lists are set, Web Search Tool keeps only domains that appear on both lists.
  + If the two lists share no domains, the tool call fails with a validation error and does not return search results.

When comparing the two include lists, Web Search Tool matches exact domain names, ignoring case. A subdomain on one list does not match its root domain on the other. For example, `docs.example.com` does not match `example.com`.

Request-level filters cannot override the target-level exclude list or expand results beyond the target-level include list.

In Europe (Ireland), the target-level domain exclude list is limited to 400 domains for connector version `1.3.1`.

For examples of configuring target-level domain filters, see [Configure domain filtering](gateway-add-target-api-target-config.md#gateway-add-target-api-connector-web-search-domain-filtering) in the target configuration guide.

### Set user location
<a name="gateway-target-connector-web-search-tool-user-location"></a>

The `userLocation` object is optional and available in connector version `1.3.1` and later. Connector version `1.3.1` isn’t available in AWS GovCloud (US-West), so `userLocation` isn’t supported in that Region. The object shares location information with Web Search, which uses the information to localize results. AgentCore Gateway currently supports the `country` field.

Set `country` to an assigned ISO 3166-1 alpha-2 country code. Country values aren’t case sensitive, and Web Search normalizes them to uppercase. For example, `de` is accepted and normalized to `DE`. Common alternatives that aren’t assigned ISO codes, such as `UK`, aren’t accepted; use `GB`. User-assigned codes, such as `XK`, aren’t accepted. For assigned codes, see [ISO 3166-1 alpha-2 country codes on the ISO website](https://www.iso.org/iso-3166-country-codes.html).

The following example sets the location to Germany:

```json
{
  "query": "local technology news",
  "userLocation": {
    "country": "de"
  }
}
```

In this example, Web Search normalizes `de` to `DE`, the country code for Germany.

### Configuring the Gateway service role
<a name="gateway-target-connector-web-search-tool-service-role"></a>

The Gateway needs a service role that allows the AgentCore service to perform actions on your behalf. For the required IAM permissions and policy configuration, see [Configure the Gateway Service Role](gateway-add-target-api-target-config.md#gateway-add-target-api-connector-web-search-service-role) in the target configuration guide.

## Web Search Tool reference
<a name="gateway-target-connector-web-search-tool-reference"></a>

The following sections describe the Web Search Tool’s input schema and response format.

### Input schema
<a name="gateway-target-connector-web-search-tool-input-schema"></a>

The `filters` field is available only when the target is pinned to connector version `1.2.0` or later. On earlier versions, the schema exposes only `query` and `maxResults`. The Web Search Tool accepts the following input schema when invoked through `tools/call`:

```json
{
  "inputSchema": {
    "type": "object",
    "properties": {
      "query": {
        "description": "The search query string",
        "type": "string"
      },
      "maxResults": {
        "description": "Maximum number of results to return. Valid range: 1-25. Defaults to 10.",
        "type": "integer"
      },
      "filters": {
        "description": "Optional request-level filters (connector version 1.2.0+). Applied on top of the target-level exclude list and include list.",
        "type": "object",
        "properties": {
          "domainFilter": {
            "description": "Per-call domain filter. Include and exclude lists each hold up to 100 domains. Root domain matches subdomains.",
            "type": "object",
            "properties": {
              "include": {
                "description": "Restrict results to these domains.",
                "type": "array",
                "items": {"type": "string"}
              },
              "exclude": {
                "description": "Drop results from these domains.",
                "type": "array",
                "items": {"type": "string"}
              }
            }
          },
          "publishedDateFilter": {
            "description": "Per-call published-date filter. Bounds inclusive, ISO-8601 UTC. Applies to web results only.",
            "type": "object",
            "properties": {
              "from": {
                "description": "Earliest publication date (ISO-8601 UTC).",
                "type": "string"
              },
              "to": {
                "description": "Latest publication date (ISO-8601 UTC).",
                "type": "string"
              }
            }
          }
        }
      },
      "userLocation": {
        "description": "Optional location information that Web Search uses to localize results. Available in connector version 1.3.1 and later, except in AWS GovCloud (US-West).",
        "type": "object",
        "properties": {
          "country": {
            "description": "Assigned ISO 3166-1 alpha-2 country code. Values aren't case sensitive and are normalized to uppercase.",
            "type": "string"
          }
        }
      }
    },
    "required": ["query"]
  }
}
```


| Field | Type | Required | Description | 
| --- | --- | --- | --- | 
|  `query`  | string | Yes | The search query string. Must be 200 characters or fewer. | 
|  `maxResults`  | integer | No | Maximum number of results to return. Valid range: 1-25. Defaults to 10. | 
|  `filters`  | object | No | Optional request-level filters. Available in connector version `1.2.0` and later. | 
|  `filters.domainFilter.include`  | array of strings | No | Domains to include. Up to 100 entries. | 
|  `filters.domainFilter.exclude`  | array of strings | No | Domains to exclude. Up to 100 entries. | 
|  `filters.publishedDateFilter.from`  | string | No | Earliest publication date, ISO-8601 UTC. | 
|  `filters.publishedDateFilter.to`  | string | No | Latest publication date, ISO-8601 UTC. | 
|  `userLocation`  | object | No | Optional location information that Web Search uses to localize results. Available in connector version `1.3.1` and later, except in AWS GovCloud (US-West). | 
|  `userLocation.country`  | string | No | Assigned ISO 3166-1 alpha-2 country code. Values aren’t case sensitive and are normalized to uppercase. | 

### Response format
<a name="gateway-target-connector-web-search-tool-response-format"></a>

The Web Search Tool returns results in the following MCP-compliant format:

```json
{
  "isError": false,
  "content": [
    {
      "type": "text",
      "text": "{\"id\":\"824f89d0\",\"results\":[{\"text\":\"Python 3.13 was released on October 7, 2024, featuring improvements to the interactive interpreter, experimental free-threaded mode, and a preliminary JIT compiler...\",\"publishedDate\":\"2024-10-07\",\"url\":\"https://example.com/python/releases/3.13\",\"title\":\"Python 3.13 Release Highlights\"}]}"
    }
  ]
}
```


| Field | Type | Required | Description | 
| --- | --- | --- | --- | 
|  `text`  | string | Yes | Text content or snippet of the search result | 
|  `url`  | string | No | URL of the source webpage | 
|  `title`  | string | No | Title of the source webpage | 
|  `publishedDate`  | string | No | Publication date of the result | 

## Availability and acceptable use
<a name="gateway-target-connector-web-search-tool-availability-use"></a>

The following sections describe the free monthly query allowance, where Web Search Tool is available, and the requirements for using it.

### Free monthly queries
<a name="gateway-target-connector-web-search-tool-free-queries"></a>

With web search, you get free queries every month. For more information about the number of free queries and the price after them, see [Amazon Bedrock AgentCore pricing](https://aws.amazon.com/bedrock/agentcore/pricing/).

The following rules apply to the free queries:
+ The free queries apply automatically to every AWS account. You don’t need to turn anything on.
+ The Web Search Tool and the Web Search API share the free queries.
+ The free queries are shared across all AWS Regions where web search is available, except AWS GovCloud (US). For example, queries that your agents make in US East (N. Virginia) and Europe (Ireland) count against the same monthly amount.
+ If your account is in an organization in AWS Organizations, all accounts in the organization share the free queries, as with the AWS Free Tier.
+ The free queries reset at the start of each calendar month (UTC). Unused free queries don’t carry over.
+ After you use the free queries, the rest of the month’s queries are billed at standard pricing. Your agents keep working. AgentCore doesn’t throttle, pause, or stop requests.

To see your usage, open the [AWS Billing and Cost Management console](https://console.aws.amazon.com/billing/home). Free queries show no charge. To get notified before you’re charged, create a zero-spend budget in AWS Budgets. For instructions on creating a zero-spend budget, see [Using a budget template (simplified)](https://docs.aws.amazon.com/cost-management/latest/userguide/budget-templates.html) in the * AWS Cost Management User Guide*.

 AWS may limit free usage for any account to prevent fraud or abuse.

### Availability
<a name="gateway-target-connector-web-search-tool-availability"></a>

The Web Search Tool connector is available in the following AWS Regions:
+ US East (N. Virginia) `us-east-1` 
+ US East (Ohio) `us-east-2` 
+ US West (Oregon) `us-west-2` 
+ Europe (Frankfurt) `eu-central-1` 
+ Europe (Ireland) `eu-west-1` 
+ Asia Pacific (Singapore) `ap-southeast-1` 
+ Asia Pacific (Sydney) `ap-southeast-2` 
+ Asia Pacific (Tokyo) `ap-northeast-1` 
+  AWS GovCloud (US-West) `us-gov-west-1` 

Connector version `1.3.1` isn’t available in AWS GovCloud (US-West). Features introduced in that version, including `userLocation`, aren’t supported in that Region. For version availability by Region, see [Supported AWS Regions](agentcore-regions.md).

Because Amazon operates the full search stack, improvements to freshness, coverage, relevance, and snippet quality flow to your agents automatically through the same managed connector. No version upgrades or migrations are needed on your side.

### Acceptable use
<a name="gateway-target-connector-web-search-tool-acceptable-use"></a>

If you use Web Search Tool, you are responsible for your use, and any use by your end users, of content retrieved from Web Search Tool ("Search Results"). You must retain and display the source citations and links provided with each Search Result in any output you surface to your end users that uses the Search Result. You may not use Web Search Tool to (a) extract, store, or reproduce content from Search Results in bulk, or (b) build or populate a competing index or database.
## /box

Strands Box is an open source sandbox for agents. Start your agent with one command, give it the access it needs, and keep the rest of your computer and data out of reach.

Once Box and Claude Code are installed:

`$box run claude`

The first run creates a profile and asks for its settings.

[Set up Box for Claude Code](https://github.com/strands-agents/box/blob/main/resources/packs/claude/README.md)

Your profile and policy determine how Box handles each request.

Access

### Choose what it can access

Give the agent the project files and programs it needs. Keep everything else out of reach.

/profile.toml

```
packs = ["box/claude", "box/bedrock", "box/git"]
policies = ["policy.dw"]

[options]
claude.host = "bedrock"
bedrock.region = "us-east-1"
claude.import-mcp = "false"
claude.import-hooks = "false"
```

[Set up access](https://strandsagents.com/docs/user-guide/box/profiles/)

Policy

### Set limits on what it can do

Allow or block commands, file changes, network requests, and tool calls while it runs.

/policy.dw

```
@id("no_env")
@description("Block shell-mediated reads of .env files.")
forbid (principal, action == Box::Action::"fs:read", resource)
when { context.input.path like "*/.env" };

@id("docs_connect")
permit (principal, action == Box::Action::"net:connect", resource)
when { context.input.host == "docs.example.com" && context.input.port == 443 };

@id("docs_request")
permit (principal, action == Box::Action::"http:request", resource)
when { context.input.host == "docs.example.com" };
```

[Set up rules](https://strandsagents.com/docs/user-guide/box/reference/policy/)

Credentials

### Keep credentials private

Let the agent call approved services without seeing the real API keys or tokens.

/profile.toml

```
[egress.github]
destinations = ["api.github.com"]
secret.ref = "env://GITHUB_TOKEN"
```

[Protect credentials](https://strandsagents.com/docs/user-guide/box/guides/network-and-credentials/)

## Box content

Watch and read

- 

	[videoAWS Developers](https://www.youtube.com/watch?v=Z18kFF3uhSA)

	### Sandbox Your AI Agents in One Command with Strands Box

	See how Box limits files, websites, tools, and credentials while Claude Code, Codex, or Kiro CLI runs in a local sandbox.

	November 23, 2026 9:57

	[View original](https://www.youtube.com/watch?v=Z18kFF3uhSA)
- 

	[articleStrands Blog](https://strandsagents.com/blog/strands-box-cli/)

	### Strands Box adds native support for Claude Code, Codex, and Kiro CLI

	Run Claude Code, Codex, or Kiro CLI in YOLO mode inside Strands Box with one command. Profiles and packs set up the agent, credentials stay outside the box, and Dogwood rules decide what it can reach.

	November 23, 2026

	[View original](https://strandsagents.com/blog/strands-box-cli/)
- 

	[articleStrands Blog](https://strandsagents.com/blog/strands-box-linux-sandbox/)

	### Strands Box brings its open source sandbox to Linux

	Strands Box now supports Linux, bringing file and network controls, credential protection, and Dogwood policies to agents on Kubernetes, Amazon Bedrock AgentCore Runtime, and Linux hosts across cloud providers or your own infrastructure.

	[View original](https://strandsagents.com/blog/strands-box-linux-sandbox/)

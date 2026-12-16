---
agent:
  instructions: Use this search API to find relevant content across this site with keywords or natural-language queries, instead of crawling individual pages. Results are returned in Markdown.
  endpoint: https://docs.novita.ai/.well-known/search?q={query}
  method: GET
  documentation: https://developers.cloudflare.com/ai-search/how-to/search-for-agents/
---

> ## Documentation Index
> Fetch the complete documentation index at: https://docs.novita.ai/llms.txt
> Use this file to discover all available pages before exploring further.

# Install Sandbox SDK & CLI

> Install the novita-sandbox SDK for Python 3.9+ or Node.js 20+, the novita-sandbox-cli for terminal use, and the Novita Sandbox agent skill.

Novita Sandbox provides official SDKs for multiple programming languages, along with a CLI for performing sandbox operations from the terminal.

Currently supported:

* Python
* JavaScript & TypeScript
* CLI

You can install the Novita SDK for application code and the CLI for terminal-based sandbox operations.

## Install SDK

You can install the Novita SDK by executing the following commands.

> [!NOTE]
>
> **Prerequisites:**
>
> * JS: Node.js 20+
> * Python: Python 3.9+

```js JavaScript & TypeScript icon="js" theme={"system"}
npm i novita-sandbox
```

```python Python icon="python" theme={"system"}
pip install novita-sandbox
```

## Install CLI

The Novita Sandbox CLI helps you manage sandboxes, run commands, build templates, and perform common development tasks directly from the terminal.

```bash CLI icon="terminal" theme={"system"}
npm i -g novita-sandbox-cli
```

## Install Agent Skills

If your agent supports skills, install the Novita Sandbox skill with the following command:

```bash theme={"system"}
npx skills add novitalabs/novita-skills --skill novita-sandbox-skills
```

[View the skill on GitHub →](https://github.com/novitalabs/novita-skills).


This documentation is built and hosted on [Mintlify](https://mintlify.com), a developer documentation platform.
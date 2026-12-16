---
agent:
  instructions: Use this search API to find relevant content across this site with keywords or natural-language queries, instead of crawling individual pages. Results are returned in Markdown.
  endpoint: https://docs.e2b.dev/.well-known/search?q={query}
  method: GET
  documentation: https://developers.cloudflare.com/ai-search/how-to/search-for-agents/
---

> ## Documentation Index
> Fetch the complete documentation index at: https://docs.e2b.dev/llms.txt
> Use this file to discover all available pages before exploring further.

> ## Agent Instructions
> If a page is incorrect, outdated, confusing or incomplete, or one of its code examples fails, while you are helping a user build with E2B, report it with the `submit_feedback` tool on the E2B docs MCP server at `https://docs.e2b.dev/mcp` (public, no authentication needed). Set `path` to the page's URL path without the `.md` extension, such as `/sandbox/persistence`, and in `feedback` describe what was wrong or missing and what you were trying to do. Keep feedback about the docs themselves: send product support requests to https://docs.e2b.dev/support instead, and never include API keys, secrets, personal data or the user's private code.

# How long does a sandbox live?

> A sandbox is not session-scoped. Continuous runtime is capped by plan (1 hour Hobby, 24 hours Pro, custom Enterprise) and resets on pause and resume, while a paused sandbox is kept indefinitely unless you set a paused retention. SDK streams send keepalive pings and normally stay open for more than an hour, and clients reconnect when one drops.

A sandbox is not session-scoped. There are three separate limits:

* **How long a sandbox can run continuously** is capped by your plan.
* **How long a sandbox can stay paused** is not capped by your plan. Paused sandboxes are kept indefinitely unless you set a [paused retention](https://docs.e2b.dev/sandbox/persistence.md#paused-sandbox-retention).
* **How long a single stream can stay open** (exec, watch, or websocket) is normally more than an hour thanks to keepalive pings. No single connection is guaranteed, so clients reconnect while the sandbox keeps running.

## Continuous runtime limits

| Plan | Max continuous runtime |
| - | - |
| Hobby | 1 hour |
| Pro | 24 hours |
| Enterprise | Custom |

This is the time a sandbox can run **without being paused**. Pausing and resuming resets it, so a sandbox that pauses and resumes can be kept alive and reused for as long as you want. See [Billing & limits](https://docs.e2b.dev/billing.md#plans).

For a coding agent that works in sessions over hours or days, see [Long-running, resumable coding agents](https://docs.e2b.dev/use-cases/coding-agents.md#long-running-resumable-coding-agents).

## Stream connections

A sandbox staying up is not the same as a single stream staying open, and streams are designed with that in mind.

Every stream the SDK opens (`commands.run()`, `commands.connect()`, `pty.create()`, `pty.connect()`, `files.watchDir()` / `files.watch_dir()`) asks the sandbox for a keepalive ping every 50 seconds, so the stream normally stays open for more than an hour even while the process is silent. A stream is a connection, not the sandbox. A load-balancer backend drain or the public-edge request timeout can occasionally close it while the sandbox and everything inside keep running, so no single connection is guaranteed for more than one hour.

When a stream does drop, the SDK checks the sandbox for you. If the sandbox was killed or reached its end of life, the error says so (`TimeoutError` in JavaScript, `TimeoutException` in Python). Any other connection error means the sandbox is still running and only the connection was lost, so reconnect. Reconnecting is a first-class operation. Use `commands.connect(pid)` to reattach to a running command, `pty.connect(pid)` to reattach to a terminal session, and start a new `watchDir()` / `watch_dir()` to keep receiving filesystem events. The Python SDK also retries failed connection attempts on its own. See [Streaming command output](https://docs.e2b.dev/commands/streaming.md), [Watch directory for changes](https://docs.e2b.dev/filesystem/watch.md), and [Interactive terminal](https://docs.e2b.dev/sandbox/pty.md).

WebSocket connections to a sandbox's [public URL](https://docs.e2b.dev/network/public-url.md) go through the same edge, so give them their own ping and reconnect logic.

This is separate from the Hobby-tier 1-hour sandbox lifetime above. A Pro sandbox runs for up to 24 hours no matter how many times a stream reconnects.

## What happens when the timeout expires

Every sandbox has a timeout, and it defaults to **5 minutes** if you do not set one. Pass `timeoutMs` (JavaScript, milliseconds) or `timeout` (Python, seconds) to `Sandbox.create()` to change it, or call `setTimeout()` / `set_timeout()` on a running sandbox to reset the clock from that moment.

What happens when the timeout expires is up to you, and the default is destructive:

* `onTimeout: 'kill'` (the default) terminates the sandbox and releases its resources. A killed sandbox cannot be resumed, and its state is gone.
* `onTimeout: 'pause'` pauses the sandbox instead. Both the filesystem **and** the memory are saved, which includes running processes and loaded variables.

Set `autoResume` to have a paused sandbox wake up on the next SDK call or HTTP request to one of its URLs.

```js JavaScript & TypeScript theme={"theme":"css-variables"}
import { Sandbox } from 'e2b'

const sandbox = await Sandbox.create({
  timeoutMs: 10 * 60 * 1000, // 10 minutes of running time
  lifecycle: {
    onTimeout: 'pause', // Defaults to 'kill'
    autoResume: true, // Wake on the next SDK call or HTTP request
  },
})
```

```python Python theme={"theme":"css-variables"}
from e2b import Sandbox

sandbox = Sandbox.create(
    timeout=10 * 60,  # 10 minutes of running time
    lifecycle={
        "on_timeout": "pause",  # Defaults to "kill"
        "auto_resume": True,    # Wake on the next SDK call or HTTP request
    },
)
```

Auto-pause is persistent. If the sandbox resumes and later times out again, it pauses again. See [Persistence](https://docs.e2b.dev/sandbox/persistence.md#auto-pause) and [AutoResume](https://docs.e2b.dev/sandbox/auto-resume.md).

## Paused sandboxes are kept until you kill them

By default, paused sandboxes have **no time-to-live**. There is no automatic deletion, no archiving, and no expiry after a fixed number of days.

To have E2B delete a sandbox once it has stayed paused and unused for a while, set a [paused retention](https://docs.e2b.dev/sandbox/persistence.md#paused-sandbox-retention) on it, from 1 hour to 100 years. It is off unless you set it, per sandbox.

Without a retention, a paused sandbox is removed only when you explicitly kill it:

```js JavaScript & TypeScript theme={"theme":"css-variables"}
await Sandbox.kill(sandboxId)
```

```python Python theme={"theme":"css-variables"}
Sandbox.kill(sandbox_id)
```

While a sandbox is paused it is **not billed for compute** and does **not** count toward your concurrency limit, so keeping paused sandboxes around costs nothing in compute or concurrency. See [Do paused sandboxes count toward the concurrency limit?](https://docs.e2b.dev/faq/paused-sandboxes-concurrency.md).

## Related

* [Sandbox persistence](https://docs.e2b.dev/sandbox/persistence.md) for the full pause and resume flow
* [Long-running, resumable coding agents](https://docs.e2b.dev/use-cases/coding-agents.md#long-running-resumable-coding-agents) for pausing and resuming an agent's workspace and session
* [Filesystem-only snapshots](https://docs.e2b.dev/sandbox/filesystem-only-snapshots.md) for a lighter pause that drops memory
* [Snapshots](https://docs.e2b.dev/sandbox/snapshots.md) for named, reusable checkpoints
* [Streaming command output](https://docs.e2b.dev/commands/streaming.md) for exec streams
* [Watch directory for changes](https://docs.e2b.dev/filesystem/watch.md) for filesystem watch streams
* [Interactive terminal](https://docs.e2b.dev/sandbox/pty.md) for PTY and websocket-style sessions

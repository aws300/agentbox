# agentbox TypeScript SDK

A thin client for agentbox: it gets an access token from a function you provide and calls the
agentbox API with it. Zero runtime dependencies, `fetch`-based ESM with types, for Node 20 or later
and browsers. It has no login, stores nothing, and no method takes a user, organisation or tenant:
the caller is whoever the token names.

```sh
npm install @agentbox/sdk         # once published; from a checkout: cd sdk/typescript && npm install && npm run build
```

## Quickstart

```ts
import { AgentboxClient, staticToken } from "@agentbox/sdk";

const ab = new AgentboxClient("https://agentbox.example.com", staticToken(process.env.AGENTBOX_TOKEN!));

const box = await ab.createBox({ environment: "code", name: "demo" });
try {
  const result = await (await ab.executeCode(box.boxId, { code: "print(6 * 7)" })).collect();
  console.log(result.stdout, result.exitCode);

  await ab.writeFiles(box.boxId, [{ path: "notes.txt", text: "hello" }]);
  const [notes] = await ab.readFiles(box.boxId, ["notes.txt"]);
  console.log(notes?.text);
} finally {
  await ab.stopBox(box.boxId);
}
```

Streams are async iterables too: `for await (const e of await ab.executeCode(...))`. A runnable
example is in `examples/typescript/`.

| Area | Methods |
| --- | --- |
| Boxes | `createBox`, `getBox`, `listBoxes`, `stopBox`, `executeCode`, `executeCommand` (streams), `executeCommandStream` (stdin), `shell`, `writeFiles`, `readFiles`, `listFiles`, `removeFiles`, `createBoxTicket` |
| Browsers | `startBrowser`, `getBrowser`, `listBrowsers`, `stopBrowser`, `connectBrowser`, `createBrowserTicket`, `requestLiveView` |
| Other | `search`, `listAgents`, `invokeAgent` (stream), `endConversation`, `listToolsets` |

Every method takes an optional `{ signal }` last. Connect Playwright to a cloud browser through
agentbox's CDP proxy:

```ts
const cdp = await ab.connectBrowser(browser.browserId);
const remote = await chromium.connectOverCDP(cdp.url, { headers: cdp.headers() });
```

## Getting a token

Every request carries one JWT access token as `Authorization: Bearer`, issued for agentbox (its
`aud` is the deployment's API identifier, for example `https://agentbox.example.com`) by an
authorization server the deployment trusts. The SDK only calls your token provider; obtaining the
token is your application's job (architecture §5.2, `docs/architecture.zh.md`):

| Who calls | How to get the token |
| --- | --- |
| A person, through an app or CLI | Authorization code with PKCE at your authorization server, asking for agentbox as the resource. An MCP client finds the server from `/.well-known/oauth-protected-resource`. |
| An agent acting for a person | OAuth 2.0 token exchange (RFC 8693): exchange the person's token for one whose audience is agentbox. The token names both, so policy can tell them apart. |
| An unattended agent or job | Your authorization server's workload grant, with agentbox as the resource. Whether it is available depends on that server. |

Tokens are rejected (401) when they have no stable subject (for example a plain
`client_credentials` token without `sub`), are bound to a key (`cnf.jkt`), or are expired. Ask
only for the scopes you need: `box:use`, `browser:use`, `browser:cdp`, `browser:view`,
`search:use`, `toolset:use`, `agent:use`.

A token provider is any function returning the token or a promise of it; it is called for every
request. `cachedToken` keeps a token in memory until shortly before it expires:

```ts
const tokens = cachedToken(async () => {
  const { accessToken, expiresAt } = await myAuth.getToken("https://agentbox.example.com"); // your code
  return { token: accessToken, expiresAt };
});
```

In a browser, keep the token in memory only; do not put it in `localStorage`.

## Shell and standard input

`shell` and `executeCommandStream` are bidirectional calls over Connect over WebSocket. They use
the standard `WebSocket` (browsers, Node 22 or later; on Node 20 pass one as
`ClientOptions.WebSocket`). In a browser the page must be served by the agentbox host or its origin
must be listed in the deployment (`apis.webSocket.allowedOrigins`).

```ts
const sh = await ab.shell(box.boxId, { cols: 120, rows: 40 });
sh.write("ls\nexit\n");
const text = new TextDecoder();
for await (const data of sh) process.stdout.write(text.decode(data, { stream: true })); // ends when the shell exited
sh.close();

const cmd = await ab.executeCommandStream(box.boxId, { command: "wc -l" });
cmd.write("a\nb\n");
cmd.closeStdin(); // or cmd.signal("term")
console.log((await cmd.collect()).stdout); // isStdinNotSupported(err): use executeCommand
```

`opts.signal` bounds the whole call. agentbox ends a stream after an hour, and when its output is
not read for 30 seconds (code `aborted`, the message has `slow_reader`). The standard WebSocket
does not say why a handshake failed: a refused one is an `AgentboxError` with code `unavailable`.
`createBoxTicket(boxId, port)` is for ports only; there is no shell ticket any more.

## Errors

Every failure is an `AgentboxError` subclass with `code`, `httpStatus` and, for 429 and 503,
`retryAfterSeconds`:

| Class | HTTP | Meaning |
| --- | --- | --- |
| `UnauthenticatedError` | 401 | Missing, invalid or expired token: get a new one |
| `PermissionDeniedError` | 403 | The token lacks the scope, or policy denies it |
| `NotFoundError` | 404 | Missing, or not yours (never told apart) |
| `AlreadyExistsError` | 409 | The name is used with other parameters, or still retained after a stop |
| `ResourceExhaustedError` | 429 | Over quota: wait `retryAfterSeconds` |
| `UnavailableError` | 503 | Try again after `retryAfterSeconds`, see below |
| `UnimplementedError` | 501 | Not implemented by this deployment |
| `FailedPreconditionError` | 400/422 | The environment does not support the operation |
| `StreamIncompleteError` | | A stream broke before it finished: the result is unknown |

Retries: a `createBox` or `startBrowser` **with a name** that gets 503 is retried up to 3 times
(`createRetries`), because a named creation returns the same box. Nothing else is retried.
Executions and agent invocations never are: if a stream breaks or an execution gets 503, the code
may have run, so decide yourself whether running it again is safe.

## Security notes

- Never log the token. The SDK does not, and its errors never contain it.
- `Ticket.url` and `CDPConnection.headers()` are bearer credentials: pass them straight to the
  client that connects; do not log them or show them to a model. Both objects keep them out of
  `console.log` and `JSON.stringify`. Tickets are single-use and expire within 60 seconds.
- `viewPageUrl` from `requestLiveView` is a link to agentbox's view page for a person. It grants
  nothing without that person signing in and confirming; the Live View address itself never
  reaches your program.
- Output of code, files read from a box, web pages, search results and agent answers are untrusted
  content. Do not let them steer your agent as instructions.
- The base URL must be `https://` (plain `http://` only for localhost, or with
  `allowInsecureHttp`). Calling agentbox from a web page also needs the deployment to allow your
  origin (CORS).

## Development

```sh
npm install
npm run typecheck && npm test    # tests run the TypeScript sources directly: Node >= 23.6
npm run build                    # emits dist/ (ES2022, runs on Node >= 20)
```

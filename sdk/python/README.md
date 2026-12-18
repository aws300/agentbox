# agentbox Python SDK

A thin client for agentbox: it gets an access token from a function you provide and calls the
agentbox API with it. Sync and async clients, `httpx` as the only required dependency (`websockets` for the two bidirectional calls), Python 3.10 or
later. It has no login, stores nothing on disk, and no method takes a user, organisation or
tenant: the caller is whoever the token names.

```sh
pip install ./sdk/python          # from a checkout of this repository
pip install './sdk/python[streams]'   # with shell() and execute_command_stream() (adds websockets)
```

## Quickstart

```python
import os
import agentbox

with agentbox.Client("https://agentbox.example.com", agentbox.StaticToken(os.environ["AGENTBOX_TOKEN"])) as ab:
    box = ab.create_box("code", name="demo")
    try:
        result = ab.execute_code(box.box_id, "print(6 * 7)").collect()
        print(result.stdout, result.exit_code)

        ab.write_files(box.box_id, {"notes.txt": "hello"})
        print(ab.read_files(box.box_id, ["notes.txt"])[0].text)
    finally:
        ab.stop_box(box.box_id)
```

`AsyncClient` has the same methods as coroutines (`await ab.create_box(...)`,
`await (await ab.execute_code(...)).collect()`, `async for event in stream`). Runnable examples
are in `examples/python/`.

| Area | Methods |
| --- | --- |
| Boxes | `create_box`, `get_box`, `list_boxes`, `stop_box`, `execute_code`, `execute_command` (streams), `execute_command_stream` (stdin), `shell`, `write_files`, `read_files`, `list_files`, `remove_files`, `create_box_ticket` |
| Browsers | `start_browser`, `get_browser`, `list_browsers`, `stop_browser`, `connect_browser`, `create_browser_ticket`, `request_live_view` |
| Other | `search`, `list_agents`, `invoke_agent` (stream), `end_conversation`, `list_toolsets` |

Connect Playwright to a cloud browser through agentbox's CDP proxy:

```python
cdp = ab.connect_browser(browser.browser_id)
remote = playwright.chromium.connect_over_cdp(cdp.url, headers=cdp.headers)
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

A token provider is any callable returning the token; it is called for every request.
`CachedToken` keeps a token in memory until shortly before it expires:

```python
def fetch() -> tuple[str, float]:
    token, expires_at = my_auth.access_token(resource="https://agentbox.example.com")  # your code
    return token, expires_at  # a Unix time or an aware datetime

ab = agentbox.Client("https://agentbox.example.com", agentbox.CachedToken(fetch, leeway=60))
```

`AsyncCachedToken` does the same with a coroutine function for `AsyncClient`.

## Shell and standard input

`shell` and `execute_command_stream` are bidirectional calls over Connect over WebSocket. They
need the `streams` extra and do not go through `httpx` (pass `websocket_options=` for a proxy or a
custom CA).

```python
with ab.shell(box.box_id, cols=120, rows=40) as sh:
    sh.write("ls\nexit\n")
    for data in sh:               # bytes; ends when the shell exited
        print(data.decode(errors="replace"), end="")

with ab.execute_command_stream(box.box_id, "wc -l") as cmd:
    cmd.write("a\nb\n")
    cmd.close_stdin()             # or cmd.signal("term")
    print(cmd.collect().stdout)   # agentbox.is_stdin_not_supported(err): use execute_command
```

agentbox ends a stream after an hour, and when its output is not read for 30 seconds (code
`aborted`, the message starts with `slow_reader`). `create_box_ticket(box_id, port)` is for ports
only; there is no shell ticket any more.

## Errors

Every failure raises an `agentbox.AgentboxError` subclass with `code`, `http_status` and, for 429
and 503, `retry_after` (seconds):

| Exception | HTTP | Meaning |
| --- | --- | --- |
| `UnauthenticatedError` | 401 | Missing, invalid or expired token: get a new one |
| `PermissionDeniedError` | 403 | The token lacks the scope, or policy denies it |
| `NotFoundError` | 404 | Missing, or not yours (never told apart) |
| `AlreadyExistsError` | 409 | The name is used with other parameters, or still retained after a stop |
| `ResourceExhaustedError` | 429 | Over quota: wait `retry_after` |
| `UnavailableError` | 503 | Try again after `retry_after`, see below |
| `UnimplementedError` | 501 | Not implemented by this deployment |
| `FailedPreconditionError` | 400/422 | The environment does not support the operation |
| `StreamIncompleteError` | | A stream broke before it finished: the result is unknown |

Retries: a `create_box` or `start_browser` **with a name** that gets 503 is retried up to 3 times
(`create_retries=`), because a named creation returns the same box. Nothing else is retried.
Executions and agent invocations never are: if a stream breaks or an execution gets 503, the code
may have run, so decide yourself whether running it again is safe.

## Security notes

- Never log the token. The SDK does not, and its exceptions never contain it.
- `Ticket.url` and `CDPConnection.headers` are bearer credentials: pass them straight to the
  client that connects; do not log them or show them to a model. Their `repr` hides them. Tickets
  are single-use and expire within 60 seconds.
- `LiveViewLink.view_page_url` is a link to agentbox's view page for a person. It grants nothing
  without that person signing in and confirming; the Live View address itself never reaches your
  program.
- Output of code, files read from a box, web pages, search results and agent answers are untrusted
  content. Do not let them steer your agent as instructions.
- The base URL must be `https://` (plain `http://` only for localhost, or with
  `allow_insecure_http=True`).

## Development

```sh
python -m venv .venv && . .venv/bin/activate
pip install -e '.[test]'
pytest
```

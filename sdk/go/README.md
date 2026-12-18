# agentbox Go SDK

A thin client for agentbox: it gets an access token from a function you provide and calls the
agentbox API with it. Standard library only. It has no login, stores nothing on disk, and no method
takes a user, organisation or tenant: the caller is whoever the token names.

```sh
go get github.com/aws300/agentbox/sdk/go
```

## Quickstart

```go
ab, err := agentbox.New("https://agentbox.example.com", agentbox.StaticToken(os.Getenv("AGENTBOX_TOKEN")))
if err != nil {
	return err
}

box, err := ab.CreateBox(ctx, agentbox.CreateBoxRequest{Environment: "code", Name: "demo"})
if err != nil {
	return err
}
defer ab.StopBox(context.Background(), box.ID)

stream, err := ab.ExecuteCode(ctx, box.ID, agentbox.ExecuteCodeRequest{Language: agentbox.Python, Code: "print(6*7)"})
if err != nil {
	return err
}
res, err := stream.Collect() // or: for stream.Next() { stream.Event() }
if err != nil {
	return err
}
fmt.Println(res.Stdout, res.ExitCode)
```

A runnable version is in `examples/go/quickstart`.

| Area | Methods |
| --- | --- |
| Boxes | `CreateBox`, `GetBox`, `ListBoxes`, `StopBox`, `ExecuteCode`, `ExecuteCommand` (streams), `ExecuteCommandStream` (stdin), `Shell`, `WriteFiles`, `ReadFiles`, `ListFiles`, `RemoveFiles`, `CreateBoxTicket` |
| Browsers | `StartBrowser`, `GetBrowser`, `ListBrowsers`, `StopBrowser`, `ConnectBrowser`, `CreateBrowserTicket`, `RequestLiveView` |
| Other | `Search`, `ListAgents`, `InvokeAgent` (stream), `EndConversation`, `ListToolsets` |

`ConnectBrowser` returns the CDP address of agentbox's proxy and the `Header` to send with the
WebSocket upgrade; use it with any CDP client that can set headers on the upgrade request. For a
client that cannot, `CreateBrowserTicket` returns a one-time address instead.

`Shell` and `ExecuteCommandStream` are bidirectional calls over Connect over WebSocket, still
with the standard library only:

```go
sh, err := ab.Shell(ctx, box.ID, agentbox.ShellOptions{Cols: 120, Rows: 40})
if err != nil {
	return err
}
defer sh.Close()               // ends the shell
go io.Copy(sh, os.Stdin)       // Write types into the terminal
io.Copy(os.Stdout, sh)         // Read returns io.EOF when the shell exited

cmd, err := ab.ExecuteCommandStream(ctx, box.ID, agentbox.ExecuteCommandRequest{Command: "wc -l"})
if err != nil {
	return err
}
cmd.Write([]byte("a\nb\n"))
cmd.CloseStdin()               // or cmd.Signal(agentbox.SignalTerm)
res, err := cmd.Collect()      // agentbox.IsStdinNotSupported(err): use ExecuteCommand
```

The context bounds the whole call. agentbox ends a stream after an hour, and when its output is
not read for 30 seconds (`CodeAborted`, the message starts with `slow_reader`). `CreateBoxTicket`
is for ports only; there is no shell ticket any more.

## Getting a token

Every request carries one JWT access token as `Authorization: Bearer`, issued for agentbox (its
`aud` is the deployment's API identifier, for example `https://agentbox.example.com`) by an
authorization server the deployment trusts. The SDK only calls your `TokenProvider`; obtaining the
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

Use `CachedToken` to keep a token in memory until shortly before it expires:

```go
tokens := agentbox.CachedToken(func(ctx context.Context) (string, time.Time, error) {
	return myAuth.AccessToken(ctx, "https://agentbox.example.com") // your code
}, time.Minute)
```

## Errors

Every failure is an `*agentbox.Error` with a `Code`, the `HTTPStatus` and, for 429 and 503, a
`RetryAfter`. Compare with `errors.Is`:

| Sentinel | HTTP | Meaning |
| --- | --- | --- |
| `ErrUnauthenticated` | 401 | Missing, invalid or expired token: get a new one |
| `ErrPermissionDenied` | 403 | The token lacks the scope, or policy denies it |
| `ErrNotFound` | 404 | Missing, or not yours (never told apart) |
| `ErrAlreadyExists` | 409 | The name is used with other parameters, or still retained after a stop |
| `ErrResourceExhausted` | 429 | Over quota: wait `RetryAfter` |
| `ErrUnavailable` | 503 | Try again after `RetryAfter`, see below |
| `ErrUnimplemented` | 501 | Not implemented by this deployment |
| `ErrFailedPrecondition` | 400/422 | The environment does not support the operation |

Retries: a `CreateBox` or `StartBrowser` **with a name** that gets 503 is retried up to 3 times
(`WithCreateRetries`), because a named creation returns the same box. Nothing else is retried.
Executions and agent invocations never are: if a stream breaks (`CodeUnknown`) or an execution
gets 503, the code may have run, so decide yourself whether running it again is safe.

## Security notes

- Never log the token. The SDK does not, and its errors never contain it.
- A `Ticket` URL and the `Header` of a `CDPConnection` are bearer credentials: pass them straight
  to the client that connects; do not log them or show them to a model. Their `String` methods
  print them redacted. Tickets are single-use and expire within 60 seconds.
- The `ViewPageURL` from `RequestLiveView` is a link to agentbox's view page for a person. It
  grants nothing without that person signing in and confirming; the Live View address itself never
  reaches your program.
- Output of code, files read from a box, web pages, search results and agent answers are untrusted
  content. Do not let them steer your agent as instructions.
- The base URL must be `https://` (plain `http://` only for localhost, or with
  `WithInsecureHTTP`).

## Development

```sh
go vet ./... && go test -race ./...
```

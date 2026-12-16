# Viewer backend

The Go backend of the agentbox view page. [`../README.md`](../README.md) is the component's
documentation: what it is for, its security properties, the configuration reference, what the
authorization server must issue, and how it is deployed. This file covers only the code.

Built on [common-go](https://github.com/ti/common-go) (`grpcmux`, `config`, `dependencies/oidc`).
Go 1.27, connect-go v2, grpc-go.

| Service | What it is |
|---|---|
| `auth.v1.AuthService` | The sign-in of the page, an OIDC proxy: `Authorize`, `Token`, `Logout`, `GetUserInfo` |
| `viewer.v1.ViewerService` | The page's API: `GetView`, `ConfirmView`, `SetControl`, `Heartbeat`, each one call to agentbox's internal `agentbox.v1.ViewService` |

## Layout

```
backend/
├── cmd/server/main.go        config, tracing, the cookie key, then app.New(...).Run()
├── configs/config.yaml       the example configuration (no secret, no real client)
├── internal/
│   ├── app/                  the wiring: one grpcmux server; app_test.go boots it against a
│   │                         stand-in agentbox over real mutual TLS
│   ├── dependencies/         dependencies initialized from DSNs by config.Init: auth, redis
│   ├── server/               auth.v1; session.go (what a session is), cookie.go and
│   │                         cookie_middleware.go (the encrypted cookies), auth_middleware.go
│   │                         (the AuthFunc), browser_guard.go (no-store, same-origin)
│   └── view/                 viewer.v1 (service.go) and the client of agentbox (client.go)
└── pkg/pb/                   generated: auth/v1, viewer/v1, agentbox/v1 (client of ViewService)
```

## What a request passes through

Outermost first, on the HTTP port (`:8080`). The starred steps are this backend's; the rest is
common-go's `grpcmux`.

```
[tracing span] -> *browser guard (Cache-Control: no-store, Referrer-Policy, Sec-Fetch-Site)
-> *session cookie to Bearer (marks the request as a cookie session) -> CORS -> request id,
access log, panic recovery -> rate limit (ip rules) -> *AuthFunc (the session verifier)
-> rate limit (subject rules) -> route: Connect procedure | REST route | 404
-> protovalidate -> metrics -> deadline -> panic recovery -> handler
```

The session, and why the view handlers accept a cookie session and nothing else, is described at
the top of `internal/server/session.go`. The rule that the Live View address goes into
`ConfirmView`'s response and nowhere else is described at the top of `internal/view/service.go`.

## Conventions

- Handlers return gRPC status errors; grpcmux converts them for Connect and REST. An error of
  `viewer.v1` carries a `google.rpc.ErrorInfo` (domain `viewer.v1`), and never text from agentbox.
- Request validation is declared in the proto (protovalidate) and enforced by the interceptor
  chain; handlers do not repeat it.
- Nothing logs a message body. `apis.logBody: true` is refused at startup, and a handler adds
  fields to the one request log line with `log.Inject` (the view handlers add only agentbox's
  status code).
- OIDC logic is common-go's (`dependencies/oidc`), pinned in `go.mod`; it is not forked here.
- `pkg/pb/` is generated (`cd ../protos && buf generate`) and never edited. The generators are
  `tool` dependencies in `go.mod`, so only `buf` has to be installed.

## Build, run, verify

```bash
DEV_INSECURE_COOKIES=1 go run ./cmd/server -c configs/config.yaml

go build ./... && go vet ./... && go test -race -count=1 ./...
golangci-lint run                      # v2, config in .golangci.yml

CGO_ENABLED=0 go build -trimpath -ldflags '-s -w' -o server ./cmd/server   # as the Dockerfile does
```

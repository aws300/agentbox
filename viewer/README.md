# agentbox viewer

The **view page** of agentbox: the page a person opens to confirm, and then watch, the Live View of
a cloud browser that their agent is driving. It is a small web application of its own, a
single-page frontend and a Go backend, deployed next to agentbox.

```
agent ──browser_live_view──▶ agentbox ──▶ "https://viewer.example.com/view/<ref>"   (a link, no more)
                                                         │
person opens the link ─▶ signs in ─▶ presses "View browser"
                                                         │
viewer backend ──mutual TLS, the person's own access token──▶ agentbox internal listener
                                                         │
                 presigned AWS DCV address ─▶ the DCV client in the person's browser ─▶ AWS
```

Design: `docs/architecture.zh.md` §6.2 ("Live View 地址", "人接管"), §7.1, §8.1 and §12 item 6.
The internal API it calls is `protos/agentbox/v1/view.proto` (`agentbox.v1.ViewService`).

## Why it is a separate component

agentbox is a pure resource server. It verifies tokens and never issues them: it has no login
flow, no user store and no session (`AGENTS.md`, hard rules). A page that a person signs in to
needs all three, so it cannot live in agentbox. The viewer is an ordinary OIDC client of the
organisation's authorization server, the same one agentbox trusts, and talks to agentbox the way
any other caller does: with the user's access token.

It is also a separate trust boundary on purpose. The Live View address lets its holder see and
drive the browser, so it must reach a person and never a model. agentbox hands it out only on its
internal listener, to a caller that presents a client certificate, and the viewer is the one
component that holds such a certificate.

## Security properties

| Property | How it is kept |
| --- | --- |
| **The link is not a capability.** | `/view/<ref>` carries a random reference and nothing else. Opening the page, reloading it, or a chat application fetching it for a preview calls `GetView`, which consumes nothing and answers only to the signed-in person the view was requested for. |
| **Only the person can redeem, and only at the page.** | `ConfirmView` is sent by one thing, a press on "View browser". The backend forwards a call only for a session it created itself in a sign-in through the page (an encrypted `HttpOnly` cookie). A caller that presents the user's access token directly is refused, although the token is valid: an MCP client holds such a token too, and must not be able to confirm a view on the person's behalf. |
| **Single redemption.** | agentbox consumes the reference atomically (`RedeemLiveView`). The page does not offer a second attempt after one. |
| **The address reaches the person's browser only.** | It travels agentbox → viewer backend (mutual TLS) → the page (`Cache-Control: no-store`) → the DCV client. The backend copies it into the response and nowhere else: it is not logged (body logging is refused at startup), not put into an error, a trace or a store. The page hands it to the DCV client and keeps no copy: it is never drawn, never in the address bar, a storage or the console. |
| **No token in JavaScript.** | The session is two cookies, `HttpOnly`, `Secure`, `SameSite=Strict`, host-only, encrypted with AES-256-GCM. The page never sees an access token. |
| **No request from elsewhere.** | Besides `SameSite=Strict`, the backend refuses any state-changing request that a browser marks as coming from another origin (`Sec-Fetch-Site`). The page and its API are served from one origin. |
| **No referrer.** | `Referrer-Policy: no-referrer` on the page (header and `<meta>`) and on every API response, so the reference in the page's address is not sent to the identity provider, to AWS or anywhere else. |
| **No anonymous view.** | Without a configured sign-in every view method refuses (`AUTH_NOT_CONFIGURED`). There is no guest mode. |
| **agentbox decides.** | The viewer adds no authority. Whether this person may see this browser (same issuer, partition and subject as the principal that requested the view, a user and not a workload or a delegated agent, scope, policy, the browser still owned as it was) is checked by agentbox on every call. |

What agentbox says in an error is never passed on: the backend answers with agentbox's status code
and a sentence of its own.

## What the authorization server must issue

**Verified on 2026-12-16** against a real authorization server and a real agentbox, in a browser:
sign-in with `resource`, the confirmation, the DCV stream of a real AgentCore browser session
(SDK 1.15.5, Chromium), "Take control" and "Return control to agent", and the refusals (no
session, a second confirmation, a delegated token). A refresh of the session token and other
browsers than Chromium were not tested.

The viewer signs a person in with the authorization-code flow and PKCE, as its own OIDC client
(`dependencies.auth`). Every authorization request carries
`resource=<agentbox.resource>` ([RFC 8707](https://www.rfc-editor.org/rfc/rfc8707)), which is how
the authorization server learns that the access token is meant for agentbox. The **access token**
that comes back is the viewer's session and is what the backend forwards to agentbox, unchanged.
It must be:

1. a signed JWT (RS256, with a `kid` found in the issuer's JWKS; `typ` absent, `JWT` or `at+jwt`).
   An opaque access token cannot be used: the sign-in fails and says so;
2. from the issuer agentbox has registered (`issuers[].issuer` in agentbox's configuration);
3. for agentbox: `aud` contains `agentbox.resource`, the value agentbox's issuer entry expects as
   `audience` (by default agentbox's `server.public_url`);
4. about the person: the same `sub`, and the same partition claims, as the token with which that
   person's agent or MCP client asked agentbox for the view, and classified by agentbox as a
   **user**: no `act` claim (a delegated agent) and no workload claim. A token obtained by token
   exchange on behalf of the user is a delegated token and is refused;
5. granted the scope `browser:view` (architecture §5.6), which the viewer must therefore request
   in the `scope` of its auth DSN and the authorization server must allow for the viewer's client;
6. within agentbox's limits for the issuer (`max_token_ttl`, the access-token markers).

A refresh token is used when the authorization server issues one (typically with an `offline` or
`offline_access` scope); a refreshed access token must keep the same audience. The ID token is not
used.

An authorization server that ignores `resource` can still work if it is configured to put
agentbox's identifier into the audience of the access tokens of the viewer's client. The viewer
checks the result either way: a sign-in whose access token is not a JWT for `agentbox.resource`
fails at once with a message that names the problem, instead of a session whose every view agentbox
would refuse.

To require more of a session token, add claim rules to the auth DSN (every query parameter other
than `scope` and `oidc_logout` is one): for example `&azp=<viewer client id>` on an authorization
server that names the client in `azp`.

## Configuration

### Backend: `backend/configs/config.yaml`

The file is named by `-c`, else by `CONFIG_PATH`, else `configs/config.yaml`.

| Key | Meaning |
| --- | --- |
| `apis.httpAddr` | HTTP port, default `[::]:8080`: Connect, gRPC-Web and REST (`/v1/...`), `/healthz`, `/readyz` |
| `apis.grpcAddr` | Native gRPC, default `[::]:8081`. It carries no cookie, so the view methods refuse there; do not route it |
| `apis.metricsAddr` | Prometheus `/metrics`, default `[::]:9090` |
| `apis.rateLimit`, `apis.timeouts` | Rate limits and the deadline of a call. Behind a gateway set `apis.rateLimit.trustedProxies` |
| `apis.logBody` | Must stay off. The backend refuses to start with it: the access log would record the Live View address |
| `log.level` | `debug`, `info` (default), `warn`, `error` |
| `agentbox.url` | Address of agentbox's **internal** listener (`server.internal.addr` in agentbox), `https://` only. Empty: every view method answers `UNAVAILABLE` |
| `agentbox.resource` | agentbox's API identifier, the audience of its access tokens. Required when `dependencies.auth` is set |
| `agentbox.protocol` | `grpc` (default) or `connect` |
| `agentbox.tls.certFile`, `agentbox.tls.keyFile` | The viewer's client certificate and key (PEM). Read again for every new connection, so a rotated certificate needs no restart. It must be signed by the CA in agentbox's `server.internal.client_ca_file`, and its name listed in `server.internal.allowed_client_names` when that is set |
| `agentbox.tls.caFile` | The CA of the internal listener's server certificate (PEM). Read at startup. The system roots are not used |
| `agentbox.tls.serverName` | Only when the server certificate's name differs from the host of `agentbox.url` |
| `dependencies.auth` | The viewer's OIDC client: `oidc://<client id>:<client secret, may be empty>@<issuer host>[/<path>]?scope=openid%20profile%20browser:view`. Empty: nobody can sign in and every view is refused. An issuer that cannot be reached stops the process |
| `dependencies.redis` | `redis://host:6379`: rate-limit buckets shared by all replicas. Empty: per replica |

| Environment variable | Meaning |
| --- | --- |
| `CONFIG_PATH` | The config file, when `-c` is not given |
| `COOKIE_KEY` | base64 of 32 random bytes: the key the session cookies are encrypted with. **Set it, from a Secret, whenever there is more than one replica or sessions should survive a restart**; without it each process generates its own |
| `COOKIE_KEY_PREVIOUS` | The previous key, used for decryption only, to rotate `COOKIE_KEY` without signing everyone out |
| `DEV_INSECURE_COOKIES` | `1` drops the `Secure` attribute, for plain-HTTP local development only |
| `OTEL_EXPORTER_OTLP_ENDPOINT` and the other `OTEL_*` | Trace export, with `apis.tracing: true` |
| `PRE_STOP`, `GRACEFUL_TIMEOUT` | Shutdown: how long to keep serving after SIGTERM, and the upper bound of the whole shutdown |

Register the redirect URIs `https://<viewer host>/auth/oidc/callback` (sign-in) and
`https://<viewer host>/auth/oidc/logout` (post-logout) for the viewer's client at the authorization
server. In agentbox, set `server.view_page_url` to `https://<viewer host>` and turn on
`server.internal`.

### Frontend: environment of the image

| Variable | Meaning |
| --- | --- |
| `DCV_SDK_PATH` | URL path (or absolute URL) of the directory that holds the DCV Web Client SDK's ES module build. Unset: `/dcv` |
| `ROOT_PATH` | The sub-path the gateway serves the app under. Unset: `/` |
| `BACKEND_URL` | Leave unset. The page and its API must share an origin |

### The DCV Web Client SDK

AgentCore's Live View is an [AWS DCV](https://docs.aws.amazon.com/dcv/) stream, and a browser
connects to it with the
[AWS DCV Web Client SDK](https://docs.aws.amazon.com/dcv/latest/websdkguide/what-is.html). The SDK
is distributed under its own licence (the archive's `EULA.txt`) and is **not part of this
repository or of the image**. The operator provides it:

1. Download the Web Client SDK archive from the Amazon DCV website, as
   ["Getting started with the Amazon DCV Web Client SDK"](https://docs.aws.amazon.com/dcv/latest/websdkguide/getting-started.html)
   describes (that page links the download and the signature check), and accept its licence.
2. Serve the **contents of the archive's `dcvjs-esm` directory**, with its folder structure
   intact, at `DCV_SDK_PATH` on the viewer's own origin, so that `<DCV_SDK_PATH>/dcv.js` is the
   SDK's ES module and its `dcv/` and `lib/` folders are beside it. With the default path, mount
   that directory into the frontend container at `/public/dcv`.

The page loads `dcv.js` when "View browser" is pressed, before it redeems the link. When the SDK is
not there the page says that the live view component is not installed and that an administrator has
to add it, and the link is left unspent.

How the page uses the SDK (authenticate with the presigned address, pass its signature as extra
search parameters, connect, lock the display to the session's viewport) follows AWS's own
component, `BrowserLiveView` in
[bedrock-agentcore-sdk-typescript](https://github.com/aws/bedrock-agentcore-sdk-typescript/tree/main/src/tools/browser/live-view);
see `frontend/src/view/liveView.ts`.

## API

`protos/viewer/v1/viewer.proto`, served as Connect (`/viewer.v1.ViewerService/<Method>`) and REST:

| Method | REST | Calls on agentbox |
| --- | --- | --- |
| `GetView(ref)` → browser name, environment, expiry | `GET /v1/views/{ref}` | `GetLiveViewRequest` |
| `ConfirmView(ref)` → `live_view_url`, expiry, viewport, control handle | `POST /v1/views/{ref}:confirm` | `RedeemLiveView` |
| `SetControl(control_handle, CONTROL_HUMAN \| CONTROL_AGENT)` → control | `POST /v1/views:setControl` | `SetBrowserControl` |
| `Heartbeat(control_handle)` → control, ended, the browser's expiry | `POST /v1/views:heartbeat` | `Heartbeat` |

**The heartbeat.** What a person does in the live picture goes straight to AWS, so agentbox
cannot see whether anyone is still there. The page therefore sends `Heartbeat` every 25 seconds
while the picture is on screen (and afterwards for as long as the person holds the browser). It
stops when the page is closed (`pagehide`) or has been hidden for two minutes, and sends again
at once when the page is shown. agentbox counts a heartbeat as use of the browser, never beyond
its lifetime, and keeps a browser under human control with the person only while heartbeats
arrive: after 90 seconds without one it returns control to the agent. The answer says who
drives now and whether the browser still runs; the page shows that ("Control was returned to
the agent because this page was inactive", with "Take control" again; "This browser has
ended"). The control handle stays valid for ten minutes after its last heartbeat. `Heartbeat`
is forwarded under the same rules as the other methods (a cookie session of the page, same
origin) and falls under the same rate limit (`/viewer.v1.ViewerService/*`, 120 a minute per
user: a page uses 2.4).

Errors carry a `google.rpc.ErrorInfo` with domain `viewer.v1` and one of the reasons
`AUTH_NOT_CONFIGURED`, `SESSION_REQUIRED`, `AGENTBOX_NOT_CONFIGURED`, `AGENTBOX_UNAVAILABLE`,
`TOKEN_NOT_ACCEPTED`, `VIEW_NOT_FOUND`, `VIEW_REFUSED`, `CONTROL_UNAVAILABLE`.

The sign-in is `auth.v1.AuthService` (`Authorize`, `Token`, `Logout`, `GetUserInfo`).

### Generated code

`backend/pkg/pb` is generated and committed; never edit it. `protos/buf.gen.yaml` has two inputs:
this directory's own packages, and **one file read in place from the repository's public protos**,
`../../protos/agentbox/v1/view.proto`, from which the client of `agentbox.v1.ViewService` is
generated into the viewer's own module. The file is not copied, so the stubs cannot drift from the
source of truth, and the viewer does not import the agentbox backend's Go module.

```bash
cd protos && buf lint && buf generate     # after changing a proto here, or protos/agentbox/v1/view.proto
```

## Layout

```
viewer/
├── protos/      auth/v1 (sign-in), viewer/v1 (the page's API), buf.yaml, buf.gen.yaml
├── backend/     Go, on github.com/ti/common-go
│   ├── cmd/server            main
│   ├── configs/config.yaml   the example configuration
│   ├── internal/app          the wiring; the integration tests
│   ├── internal/server       auth.v1, the session cookies, the session verifier, the browser guard
│   ├── internal/view         viewer.v1 and the mutual-TLS client of agentbox
│   └── pkg/pb                generated
└── frontend/    SolidJS 2 (frontend/README.md)
    ├── src/routes/view/[ref].tsx   the page
    └── src/view/liveView.ts        the DCV client
```

## Run locally

```bash
# backend: needs an OIDC client and, for views, agentbox's internal listener and a client certificate
cd backend
DEV_INSECURE_COOKIES=1 go run ./cmd/server -c configs/config.yaml     # :8080

# frontend: vite on :3000, the RPC paths proxied to :8080
cd frontend
npm ci && npm run dev
```

Put the DCV SDK's `dcvjs-esm` contents into `frontend/public/dcv/` for local work; the directory is
git-ignored. With `dependencies.auth` empty the page loads and every view answers that no sign-in
is configured, which is enough to work on the page's states.

## Verify

```bash
cd backend  && go build ./... && go vet ./... && go test -race -count=1 ./...
cd frontend && npm ci && npx tsc --noEmit && npx vitest run && npx vite build && \
  node scripts/check-classes.mjs && node scripts/check-css.mjs
cd protos   && buf lint
```

`backend/internal/app` starts the real server against a stand-in for agentbox's internal listener
over real mutual TLS, and a stand-in authorization server: the forwarded token and certificate, the
refusal of everything that is not a cookie session, the refusal without a sign-in, and that
agentbox's error text never leaves the backend.

## Deploy

Two images, one hostname:

| Image | Build context | Listens | Serves |
| --- | --- | --- | --- |
| frontend | `viewer/frontend` | `80` | the page: `/`, `/view/*`, `/auth/*`, `/assets/*`, `/healthz`; and `/dcv/*` when the SDK is mounted at `/public/dcv` |
| backend | `viewer/backend` | `8080` (HTTP), `8081` (gRPC, not routed), `9090` (metrics) | `/auth.v1.AuthService/*`, `/viewer.v1.ViewerService/*`, `/v1/views*`, `/healthz`, `/readyz` |

The gateway routes the three backend path prefixes to the backend's port 8080 and everything else to
the frontend, on the viewer's hostname, over HTTPS. The viewer's backend is the only workload that
needs network access to agentbox's internal listener.

## Open points

- Two things the SDK does that the page depends on (`frontend/src/view/liveView.ts`): it reports
  the close of its authentication socket through the `error` callback after `success`, and it
  joins a relative `baseUrl` to the page's address, so the page gives it an absolute one.
- **UNVERIFIED** (architecture §12 item 6): what happens to a connected stream when the presigned
  address expires (the page shows
  "The live view has ended" when the stream closes); whether the stream can be made view-only on
  the AWS side. While the agent drives, the page makes its picture inert so that a stray click
  does not land in the agent's page; that is a courtesy of the page, not a control.
- The page assumes a view starts with the agent driving: `RedeemLiveView` does not say who drives.
- A person who closes the page while holding control does not leave the agent paused: the
  heartbeat stops, and agentbox returns control after 90 seconds (see "The heartbeat"). The
  page says so while the person is driving.

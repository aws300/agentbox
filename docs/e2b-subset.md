# agentbox E2B subset

Generated from `backend/internal/entry/e2b/routes.go` by its tests (`AGENTBOX_UPDATE_DOCS=1 go test ./internal/entry/e2b/`); do not edit by hand.

The E2B compatibility layer is a declared subset of the E2B control plane (`https://api.<sandbox domain>`), off by default (`e2b.enabled`). It is not agentbox's primary protocol. Every route not implemented below answers `501` with `{"code": 501, "message": "... is outside the agentbox E2B subset"}`. Design: `docs/e2b-compat-evaluation.zh.md`. Paths are those of the E2B OpenAPI document saved in `reference/sources/e2b/spec/openapi.yml`.

Authentication is an agentbox access token (a JWT) in `Authorization: Bearer`, set through the SDK's API headers. A JWT placed in the SDK's API key (`X-API-Key`) is accepted and verified the same way; an E2B API key is not. Sandboxes are agentbox boxes: another principal's sandbox is `404`.

| Route | Status | Note |
|---|---|---|
| `POST /v2/sandboxes` | 201 (implemented) | Create. `templateID` selects an environment through `e2b.templates`; `timeout` is the idle limit (activity extends it); `envVars` are the environment of every process in the sandbox (names `[A-Za-z_][A-Za-z0-9_]*`, at most 64 and 32 KiB in all); `metadata` is kept; `Idempotency-Key` becomes the box name. Any other field that is set answers 501, including `cpuCount`, `memoryMB`, `network`, `autoPause`. |
| `POST /sandboxes` | 201 (implemented) | Create (deprecated form), as `POST /v2/sandboxes`. |
| `GET /v2/sandboxes` | 200 (implemented) | List the caller's running sandboxes. Filters `metadata`, `state`, `template`, `startedAfter`; `order`, `limit`, `nextToken`. |
| `GET /sandboxes` | 200 (implemented) | List (deprecated form), filter `metadata`. |
| `GET /sandboxes/{sandboxID}` | 200 (implemented) | Details. Another principal's sandbox is 404. No access token is returned. |
| `DELETE /sandboxes/{sandboxID}` | 204 (implemented) | Kill: stops the box. |
| `POST /v2/sandboxes/{sandboxID}/connect` | 200 (implemented) | Connect to a running sandbox: issues new data-plane tokens; `timeout` only extends. Never 201: nothing is ever paused. |
| `POST /sandboxes/{sandboxID}/connect` | 200 (implemented) | Connect (deprecated form). |
| `POST /sandboxes/{sandboxID}/timeout` | 204 (implemented) | Set the idle limit to `timeout` seconds from now, shorter or longer. A value above the environment's maximum is lowered to it; the absolute lifetime of the sandbox does not change. |
| `POST /sandboxes/{sandboxID}/refreshes` | 204 (implemented) | Keep alive: records activity, and extends the idle limit to `duration` when that is longer. |
| `POST /sandboxes/{sandboxID}/pause` | 501 | No pause: Runtime keeps no memory. |
| `POST /sandboxes/{sandboxID}/resume` | 501 | No pause, so no resume. |
| `POST /sandboxes/{sandboxID}/fork` | 501 | No fork. |
| `POST /sandboxes/{sandboxID}/snapshots` | 501 | No snapshots. |
| `GET /snapshots` | 501 | No snapshots. |
| `PUT /sandboxes/{sandboxID}/paused-retention` | 501 | No pause. |
| `PUT /sandboxes/{sandboxID}/network` | 501 | The network is a property of the environment. |
| `GET /sandboxes/{sandboxID}/metrics` | 501 | No metrics. |
| `GET /sandboxes/metrics` | 501 | No metrics. |
| `GET /sandboxes/{sandboxID}/logs` | 501 | No sandbox logs. |
| `GET /v2/sandboxes/{sandboxID}/logs` | 501 | No sandbox logs. |
| `* /templates/**` | 501 | Templates are admin-defined environments; no template API or build. |
| `* /v2/templates/**` | 501 | As `/templates`. |
| `* /v3/templates/**` | 501 | As `/templates`. |
| `* /default-templates/**` | 501 | As `/templates`. |
| `* /volumes/**` | 501 | No volumes. |
| `* /secrets/**` | 501 | No secrets. |
| `* /api-keys/**` | 501 | agentbox issues no API keys; identity is a JWT. |
| `* /events/**` | 501 | No events or webhooks. |
| `* /teams/**` | 501 | No teams; ownership comes from the token. |
| `* /health/**` | 501 | Not served on the E2B host; use agentbox's own health checks. |
| `* /unstable/**` | 501 | Unstable E2B APIs are not followed. |
| `* /admin/**` | 501 | E2B operator API. |
| `* /nodes/**` | 501 | E2B operator API. |
| `* /clusters/**` | 501 | E2B operator API. |
| `* /**` | 501 | Anything else, including routes newer than the saved OpenAPI document. |

## Data plane

The data plane is envd's interface at `https://49983-<sandbox id>.<sandbox domain>`, served by agentbox and forwarded to the daemon (`boxd`) of the sandbox's box. Create and connect return the `envdAccessToken` the SDK sends in `X-Access-Token` and, for environments that declare ports, a `trafficAccessToken` for the header `e2b-traffic-access-token` on `https://<port>-<sandbox id>.<sandbox domain>`. Both are bearer capabilities bound to one sandbox, valid until the sandbox ends or the access token that obtained them expires, whichever is first; reconnect for new ones. A request for a sandbox that has ended answers `502` with the message `The sandbox ... was not found`, which the SDKs read as "not running".

| Request | Status | Note |
|---|---|---|
| `GET /health` | implemented | 204 while the sandbox runs. |
| `POST /process.Process/Start` | implemented | Run a command and stream its output (`commands.run`, also in the background). Needs `box:exec`. With `pty` it runs on a terminal, which also needs `box:shell`. |
| `POST /process.Process/{List,SendInput,SendSignal,CloseStdin,Update}` | implemented | `commands.list`, `send_stdin`, `kill`, `close_stdin`, terminal resize. Needs `box:exec`. |
| `POST /process.Process/{Connect,StreamInput}` | not implemented | Answered by the daemon as Connect `unimplemented`: a command cannot be re-attached to (see below for how long it runs). |
| `GET /files, POST /files` | implemented | `files.read`, `files.write` (octet-stream and multipart). Needs `box:files`. Not with `signature`: signed file URLs are 501, because agentbox keeps no token to check one against. |
| `POST /filesystem.Filesystem/{Stat,ListDir,MakeDir,Move,Remove}` | implemented | `files.exists`, `get_info`, `list`, `make_dir`, `rename`, `remove`. Needs `box:files`. |
| `POST /filesystem.Filesystem/{WatchDir,CreateWatcher,GetWatcherEvents,RemoveWatcher}` | not implemented | Answered by the daemon as Connect `unimplemented`: no directory watchers. |
| `POST /init, GET /envs, GET /metrics, anything else` | not implemented | envd's `/init` is the orchestrator's call in E2B and agentbox's own here; it is never forwarded. |

File paths are confined to the workspace of the box (`/workspace` in the base image): a relative path is taken from it, an absolute path outside it is refused. An image may name extra directories (`BOXD_EXTRA_FILE_ROOTS`; the desktop image names `/tmp`) in which a regular file can be read and removed, and nothing else. Every process runs as the one user of the image; the SDK's `user` option is ignored. Set `e2b.envd_version` to `0.5.7` for images built from `images/base` 0.3.0 or later: the SDKs then use what the daemon serves (the `stdin` flag, closing stdin, octet-stream uploads) and nothing newer.

A command started through this entrance has envd's lifetime (boxd 0.4.0 and later): it runs on when the SDK disconnects from it (a background command), without its output, and ends at the command's `timeout`, by `kill`, or with the sandbox. It cannot be re-attached to. A command on a terminal, and every command with an older image, ends when its call does.

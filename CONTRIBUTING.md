# Contributing to agentbox

Thank you for helping. agentbox is one service that exposes Amazon Bedrock AgentCore
capabilities to any agent over MCP, HTTP, A2A and WebSocket. This document explains how the
repository is laid out, how to check a change the way CI does, and the rules for changing the
API and adding a capability.

Before you change anything, read [`AGENTS.md`](AGENTS.md). Its
[Hard rules](AGENTS.md#hard-rules) (identity, scope, exposure, engineering) are design
invariants: a pull request that breaks one will not be merged, and changing one needs a
discussion first. The design itself is in [`docs/architecture.zh.md`](docs/architecture.zh.md);
its §12 lists the assumptions that are not yet verified.

## Repository layout

| Path | What it is |
| --- | --- |
| `backend/` | The agentbox service (Go): entry points, identity, policy, state and the capabilities |
| `protos/` | The protobuf API definitions; the source of truth for the API |
| `viewer/` | The view page for a browser's Live View: a Go backend, a SolidJS frontend and its own protos |
| `playground/` | The demo app: a SolidJS page and a Python backend running an agent that works through agentbox |
| `images/base/` | The base image for custom Runtime environments and its in-box daemon (Go) |
| `sdk/` | Thin client libraries: `go/`, `python/`, `typescript/` |
| `charts/` | The Helm chart, its example values and dashboards |
| `deploy/` | Deployment assets (a CloudFormation template) |
| `scripts/` | Deploy and CI helper scripts |
| `examples/` | Usage examples: curl, Go, Python, TypeScript, MCP clients, policies |
| `docs/` | Design documents and the usage guide |
| `reference/` | Research notes and saved third-party sources (untrusted data; do not edit `reference/sources/`) |
| `.github/workflows/` | CI: `validate.yml` (the gates below), `release.yml`, `deploy.yml` |

### Inside `backend/`

`cmd/server` is the binary and `internal/app` the wiring. The contracts every package is written
against are in `internal/core`.

| Path | What it is |
| --- | --- |
| `backend/internal/{identity,authz,audit,relay,awscreds,state}` | Token verification, scope table and Cedar, audit, KMS re-signing, per-principal AWS sessions, the Redis and memory stores |
| `backend/internal/tools/{box,browser,search,toolset,agent}` | One directory per capability. `box/codeinterpreter` and `box/runtime` are the two box backends |
| `backend/internal/entry/{mcp,a2a,ports,e2b}` | One directory per entrance that is not generated from the protos |
| `backend/configs/` | `config.yaml` (listeners, Redis), `agentbox.yaml` (issuers, policy, environments, quotas), `policies/*.cedar` |

## Prerequisites

- **Go 1.27** (the version in each `go.mod`).
- **buf** for the protos. The protoc plugins are not installed separately: each `buf.gen.yaml`
  runs them with `go tool`, pinned in `backend/go.mod`.
- **Node.js** for `viewer/frontend` (CI uses Node 24) and `sdk/typescript` (see its README for
  the minimum version its tests need).
- **Python 3.10 or newer** for `sdk/python`.
- **helm** for the chart.
- Optional: `golangci-lint` (CI pins the version in `validate.yml`), a local Redis for the
  store tests, `shellcheck` and `cfn-lint` for the deploy assets.

## Verifying a change

Run the checks for every component you touched. These are the commands CI runs in
[`.github/workflows/validate.yml`](.github/workflows/validate.yml); a pull request must pass all
of them.

**Go modules** (`backend/`, `viewer/backend/`, `images/base/`), from the module directory:

```bash
go build ./...
go vet ./...
go test -race -count=1 ./...
golangci-lint run        # only backend/ has a .golangci.yml; CI runs it there
```

`golangci-lint` is not installed on every workstation, so a local green run without it does not
prove the lint gate.

Tests that need a real Redis read `TEST_REDIS_URI` and skip without it. CI starts Redis 7 and
sets `TEST_REDIS_URI=redis://127.0.0.1:6379`; set it locally when you touch the stores:
`TEST_REDIS_URI=redis://localhost:6379 go test ./internal/state/`.

**Protos**, from the repository root:

```bash
buf lint protos
buf lint viewer/protos
buf breaking protos --against '.git#branch=origin/main,subdir=protos'   # on pull requests to main
make -C protos gen-go
(cd viewer/protos && buf generate)
make -C images/base gen
git status --short -- backend/pkg/pb viewer/backend/pkg/pb images/base/gen   # must be empty
```

`images/base/spec/envd` is E2B's published envd interface, kept as published, so it is not
linted; its generated code is still checked.

**Viewer frontend**, from `viewer/frontend/`:

```bash
npm ci
npx tsc --noEmit
npx vitest run
npx vite build
node scripts/check-classes.mjs
node scripts/check-css.mjs
```

**Helm chart**, from the repository root:

```bash
helm lint charts/
for f in charts/examples/values-*.yaml; do helm lint charts/ -f "$f"; done
helm template agentbox charts/ > /dev/null
for f in charts/examples/values-*.yaml; do
  helm template agentbox charts/ --namespace agentbox -f "$f" > /dev/null
done
scripts/check-chart-config.sh      # the rendered config must load in the backend's own loader
```

CI also checks that rendering refuses unsafe values (for example more than one replica, or a
sandbox domain under the main domain) and that `scripts/render-values.sh` produces values that
render. If you add a guard to the chart, add a matching `expect_fail` case to `validate.yml`.

**Deploy assets**, from the repository root:

```bash
cfn-lint deploy/cloudformation/agentbox.yaml
shellcheck scripts/*.sh
```

**SDKs** are not yet gated by CI. Run their own checks (see each README): `go vet ./...` and
`go test -race ./...` in `sdk/go`; `pip install -e '.[test]'` and `pytest` in `sdk/python`;
`npm run typecheck` and `npm test` in `sdk/typescript`.

## Changing the API

- `protos/` is the source of truth. Change the `.proto` files first, then the code.
- Regenerate with `make -C protos` (it runs `gen-go`). The output goes to `backend/pkg/pb/`.
- Generated code is committed and never edited by hand. CI regenerates it and fails if the
  result differs from what is committed. The same holds for `viewer/backend/pkg/pb` and
  `images/base/gen`.
- `buf lint` must pass, and a pull request to `main` must not break `buf breaking` unless the
  break is intended and agreed in the pull request.
- No message, field or tool schema carries an identity (a user, organisation, tenant, owner and
  so on). Identity comes only from the verified token; see
  [AGENTS.md, Identity](AGENTS.md#hard-rules).
- When the API changes, update the SDKs and the examples that use it in the same pull request.

## Adding a capability or a tool

1. Create a package under `backend/internal/tools/<name>/`. It depends on the contracts in
   `backend/internal/core` (and on `backend/internal/config` for its settings), never on another
   capability, an entry point or a concrete store. `core.Store`, `core.Authorizer`, the audit
   sink and the downstream sessions are passed in.
2. To expose tools over MCP, implement `core.ToolProvider`: `Tools` returns only the tools the
   principal may see on that binding, already filtered by scope, policy and binding.
3. Register the service in `backend/internal/app` (`app.go`): construct it next to the other
   capabilities, add it to the providers passed to the MCP handler, and register its RPC
   handlers. `app` validates the tool set at start-up.
4. Use the fakes in `backend/internal/coretest` in its unit tests, and add a case to
   `backend/internal/app/app_test.go` if the wiring changes.
5. Any new downstream call follows the identity and exposure rules in `AGENTS.md`; read
   `docs/architecture.zh.md` §5 and §8 first.

## Testing rules

- Unit tests never touch the network. Use the fakes in `backend/internal/coretest`, `httptest`
  servers and in-process stores. The only exception is the Redis store tests, which use
  `TEST_REDIS_URI` when it is set and skip otherwise.
- Tests against real AWS are named `TestLive*` or are gated by `AGENTBOX_LIVE=1`, and skip
  without it. CI never sets it. They use the process credentials, and create and stop a real
  Code Interpreter session. To run them, from `backend/`:
  `AGENTBOX_LIVE=1 AWS_REGION=us-west-2 go test ./internal/app/ ./internal/tools/box/`
  (add `-run TestLive -v` for the `TestLive*` ones only).
- Every implementation of `core.Store` runs the conformance suite in
  `backend/internal/state/statetest` (`statetest.Run`). A new store, or a change to an existing
  one, must pass it.
- A bug fix comes with a test that fails without the fix.
- Do not state behaviour of AgentCore, E2B or another external service in code comments or docs
  without a source; mark what has not been tested as unverified.

## Commits and pull requests

- Keep each pull request focused on one change. Split unrelated changes.
- Write commit messages in the imperative, with a component prefix where it helps
  (for example `backend: reap expired boxes in batches`).
- Write code, comments and contributor documentation in English. Design documents under `docs/`
  are written in Chinese (`*.zh.md`).
- When behaviour, configuration or chart values change, update the relevant README, the chart's
  `values.schema.json` and, for design decisions, `docs/architecture.zh.md` (including its
  §12 and §14) in the same pull request.
- Never commit secrets, credentials or account-specific values. AWS access comes from the
  workload's role at run time.
- A pull request must pass every Validate job before it is merged.

## Reporting a security issue

Do **not** open a public issue, pull request or discussion for a suspected vulnerability.
Report it privately to the maintainers instead.

> **TODO (maintainers):** add the private reporting contact here (a security email address or
> GitHub private vulnerability reporting) before the first public release.

Include what you found, how to reproduce it and which version or commit it affects. You will
receive an acknowledgement, and we will agree a disclosure date with you.

## Getting help

Open a GitHub issue for bugs, proposals and questions. For design context, start with
the verification status in [`README.md`](README.md#verification-status) and
[`docs/architecture.zh.md`](docs/architecture.zh.md).

# agentbox playground: backend

Python 3.13. It signs a user in (OIDC, cookie session), and runs a Claude Agent SDK agent
that works through agentbox on that user's behalf. What the playground is and how to
configure it: [`../README.md`](../README.md). This file is about the code.

It is Python because the Claude Agent SDK exists for Python and TypeScript only. The server
underneath (`src/app/server`, `src/infra`) is a general-purpose platform layer (sign-in, cookie
sessions, REST routing, rate limits, shutdown) whose behaviour is written down in
[`../contracts`](../contracts); the playground itself is `src/app/playground` and one service.

## Where things are

```
backend/
├── configs/config.yaml          the example configuration (every key, with comments)
├── src/app/playground/          THE PLAYGROUND. Start with its __init__.py
│   ├── delegation.py            ensure_delegation + exchange_token: a token to act for the user
│   ├── agentbox.py              the few agentbox HTTP calls the playground makes itself
│   ├── scenarios.py             the seven scenarios (Boxes): prompt, tools, starter prompts (data)
│   ├── tools.py                 the agent's own tools: show_file, browser_*, watch_link
│   ├── browser.py               Playwright on a cloud browser through agentbox's CDP proxy
│   ├── agent.py                 the Claude Agent SDK run: options, tool restriction, events
│   ├── boxes.py                 what a conversation opened in agentbox, and closing it
│   ├── conversations.py         per-user conversations (in memory)
│   └── artifacts.py             files the agent showed (in memory)
├── src/app/services/
│   ├── playground_service.py    playground.v1.PlaygroundService; build_playground (wiring)
│   └── auth_service.py          auth.v1.AuthService: the sign-in
├── src/app/server/              the platform: Connect + gRPC + REST from the descriptors,
│                                authentication, cookie sessions, rate limits, shutdown
├── src/infra/                   configuration, OIDC, logging, metrics, tracing
├── scripts/live_smoke.py        one real turn per scenario, without the web stack
└── tests/                       no network: see below
```

## Ports

| Port | Serves |
|---|---|
| `:8080` (`apis.httpAddr`) | Connect, gRPC-Web, gRPC over h2c and REST (`/v1/...`) for `auth.v1.AuthService` and `playground.v1.PlaygroundService`; `GET /healthz`, `GET /readyz` |
| `:8081` (`apis.grpcAddr`) | native gRPC, Bearer only (no cookie session). Not routed from outside |
| `:9090` (`apis.metricsAddr`) | `GET /metrics` |

A request passes: probes, access log, tracing, CORS, rate limit (ip rules), cookie session
(the cookie becomes an `Authorization` header), router, authentication, rate limit (subject
rules), validation (protovalidate, from the proto), deadline (unary calls only), handler.
A handler reads the caller with `current_subject()` and, for the token exchange only,
`current_token()` (`app/server/identity.py`).

## Build, run, check

```bash
python3.13 -m venv .venv && source .venv/bin/activate
pip install -r requirements.txt && pip install --group dev && pip install --no-deps -e .
make -C ../protos gen-python          # needs buf; the stubs are gitignored
DEV_INSECURE_COOKIES=1 app-server     # or: app-server -c path/to/config.yaml
```

With uv: `uv sync` replaces the three `pip install` commands. Never run
`playwright install`: the agent's browser is a cloud browser.

```bash
ruff check src/ tests/ scripts/ && ruff format --check src/ tests/ scripts/ && mypy --strict src/ && pytest
```

After changing dependencies in `pyproject.toml`:

```bash
uv lock
uv export --frozen --no-dev --no-emit-project --format requirements-txt -o requirements.txt
```

Docker (linux/arm64): `make -C ../protos gen-python && docker buildx build --platform linux/arm64 -t agentbox-playground-backend .`

## Tests

`pytest` uses no network and no AWS.

| File | What it pins |
|---|---|
| `test_delegation.py` | the two requests at the authorization server, exactly; the per-user cache; that no token or secret reaches an error, a log line or a `repr` |
| `test_agent_tools.py` | the scenarios are the Boxes in order, each with exactly the tools it needs; each scenario's agent has only tools of agentbox, of its toolset and of the playground; agentbox is attached with the delegated token only; the SDK's process gets no secret; and, by starting the bundled `claude` CLI with those options against closed loopback ports, that the tool list the CLI itself reports holds no local tool |
| `test_playground_service.py` | the Chat stream over the real server stack with a scripted agent: event order, follow-up turns, one turn per user, cancel on disconnect, another user's conversation and artifact are NOT_FOUND, the agent's own tools against a stand-in agentbox |
| `test_lifecycle.py` | what a conversation opens is tracked, listed and closed, against a stand-in agentbox that keeps boxes per caller, asserting the exact calls: the box is created by the backend before the agent runs; `CloseBoxes` (all, one, a failure, 404 as success, never an id the conversation did not open); each automatic close (sign-out, expiry, eviction, shutdown within its bound, with and without a usable token); the end of a turn closes nothing; a box or browser agentbox ended first is not listed and is opened again |
| `test_artifacts.py` | ownership, caps, expiry, media types |
| the rest | the platform layer's tests: sign-in RPCs, cookie sessions, token validation, access rules, client IP, rate-limit configuration and bucket, registration, CORS, the access log |

Against real services, `scripts/live_smoke.py` runs one turn of each scenario with a real
model on Bedrock and a real agentbox (its docstring lists the variables).

## Adding an RPC

Declare it in `../protos/playground/v1/playground.proto` (with `buf.validate` rules and a
`google.api.http` route under `/v1/`), run `make -C ../protos gen-python`, and implement
one method on `PlaygroundService` named in snake_case; a server-streaming RPC is an async
generator. Raise `rpc_error(code, message, reason=..., domain="playground.v1")`. Nothing
else is edited: the Connect endpoint, the gRPC handler, the REST route, authentication,
validation and metrics come from the descriptor. An RPC that is declared but not
implemented stops the process at startup. To make an RPC callable without a session, add
its path to `PUBLIC_METHODS` in `app/server/admission.py`.

## Contribution Requirements

### Strong Typing Rules

All Python code in this project must follow strict typing discipline:

1. **Explicit annotations required** - Every function must have explicit parameter type
   annotations and a return type annotation. No untyped functions.

2. **No bare `object` types** - Never use `object` as a type annotation for parameters
   or return values. Use the specific type, a Protocol, or a properly constrained
   generic.

3. **Import generated messages directly** - `from playground.v1 import playground_pb2` at module top
   level. The stubs are required: a missing one must stop the process at import time, not
   surface later as a pod that passes its probes and serves nothing. The generated `.pyi`
   files give mypy the real field types.

4. **PEP 695 `type` statement for aliases** - Use the Python 3.12+ `type` statement for
   type aliases:
   ```python
   type ASGIReceive = Callable[[], Awaitable[dict[str, Any]]]
   type ASGISend = Callable[[dict[str, Any]], Awaitable[None]]
   ```

5. **`Self` return type for classmethods** - Use `typing.Self` for classmethods that
   return an instance of the class:
   ```python
   @classmethod
   async def from_dsn(cls, dsn: str) -> Self:
       ...
   ```

6. **`from __future__ import annotations`** - Use this import for forward reference
   support in all modules that need it.

7. **Union syntax** - Use `X | Y` instead of `Optional[X]` or `Union[X, Y]`:
   ```python
   def get_user(user_id: str) -> UserInfo | None:
       ...
   ```

8. **Minimize `# type: ignore`** - Only use when absolutely necessary (dynamic
   framework code, runtime-generated attributes). Always include a bracketed reason:
   ```python
   result = dynamic_call()  # type: ignore[no-untyped-call]
   ```

9. **Minimize `Any` usage** - Avoid `typing.Any` except where truly unavoidable:
   - ASGI scope/message dicts (`dict[str, Any]`) are acceptable per the ASGI spec.
   - YAML/JSON deserialized data (`dict[str, Any]`) is acceptable for unstructured input.
   - For ConnectRPC service methods, use the concrete `RequestContext[ReqT, RespT]`
     from `connectrpc.request` instead of `ctx: Any`.
   - For gRPC service methods, use `grpc.aio.ServicerContext[ReqT, RespT]` with the
     specific protobuf request/response types for the method.
   - For generic interceptors that handle all RPC types, use
     `google.protobuf.message.Message` for request/response parameters and
     `RequestContext[Any, Any]` or `ServicerContext[Any, Any]` only for the context.
   ```python
   # Good: specific types in service methods
   async def get_user_info(
       self, request: auth_pb2.GetUserInfoRequest,
       ctx: RequestContext[auth_pb2.GetUserInfoRequest, auth_pb2.UserInfo],
   ) -> auth_pb2.UserInfo: ...

   # Good: Message type in generic interceptors
   async def intercept_unary(
       self,
       call_next: Callable[[Message, RequestContext[Any, Any]], Awaitable[Message]],
       request: Message,
       ctx: RequestContext[Any, Any],
   ) -> Message: ...
   ```

10. **API-first design via gRPC/Protobuf** - All service APIs must be declared in
    `.proto` files first. The generated protobuf stubs provide compile-time type safety
    for request and response messages. This ensures:
    - All RPC method signatures are strongly typed end-to-end.
    - Service implementations reference concrete proto message types (e.g.,
      `auth_pb2.TokenRequest`) rather than generic `Any` or `object`.
    - Type checkers can validate that handlers return the correct response type for
      each method.
    - Registration is derived from the generated descriptors (`app/server/rpc.py`), so
      the proto file is also the single source of the endpoint table.

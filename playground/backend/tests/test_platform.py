"""Config, shutdown timing, probes, CORS, health and access logging."""

from __future__ import annotations

import asyncio
import base64
from pathlib import Path

import grpc
import pytest
import structlog
from grpc_health.v1 import health_pb2, health_pb2_grpc

from app.server.grpc_server import build_grpc_server
from infra.config import CorsConfig, bind_address, load_config
from infra.shutdown import ShutdownTimings, parse_go_duration
from playground.v1 import playground_pb2, playground_pb2_grpc
from support import call, make_stack, request, test_provider, token_for

# ── Config ────────────────────────────────────────────────────────────────────

_CONFIGMAP = """
dependencies:
  auth: ""
apis:
  httpAddr: ":18080"
  grpcAddr: ":18081"
  metricsAddr: ":19090"
  tracing: true
  cors:
    AllowedOrigins: ["https://a.example.com"]
log:
  level: debug
"""


def test_config_path_from_flag_then_environment(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    by_flag, by_env = tmp_path / "flag.yaml", tmp_path / "env.yaml"
    by_flag.write_text('apis:\n  httpAddr: ":1111"\n')
    by_env.write_text('apis:\n  httpAddr: ":2222"\n')
    monkeypatch.setenv("CONFIG_PATH", str(by_env))
    assert load_config([]).apis.http_port == 2222
    assert load_config(["-c", str(by_flag)]).apis.http_port == 1111
    assert load_config(["--config", str(by_flag)]).apis.http_port == 1111
    monkeypatch.setenv("CONFIG_PATH", str(tmp_path / "missing.yaml"))
    with pytest.raises(FileNotFoundError):
        load_config([])


def test_config_reads_the_shared_configmap_shape(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    path = tmp_path / "config.yaml"
    path.write_text(_CONFIGMAP)
    monkeypatch.delenv("CONFIG_PATH", raising=False)
    settings = load_config(["-c", str(path)])
    assert (settings.apis.http_port, settings.apis.grpc_port) == (18080, 18081)
    assert settings.apis.tracing is True
    assert settings.apis.cors.allowed_origins == ["https://a.example.com"]
    assert settings.log.level == "debug"
    assert CorsConfig.model_validate({"allowedorigins": ["x"], "ExposeHeaders": ["y"]}) == CorsConfig(
        allowed_origins=["x"], expose_headers=["y"]
    )


def test_bind_address() -> None:
    assert bind_address(":8080") == "[::]:8080"
    assert bind_address("[::]:8080") == "[::]:8080"
    assert bind_address("127.0.0.1:8080") == "127.0.0.1:8080"
    assert bind_address("[::1]:8080") == "[::1]:8080"


# ── Shutdown timing ───────────────────────────────────────────────────────────


@pytest.mark.parametrize(
    ("text", "seconds"),
    [("0", 0.0), ("10s", 10.0), ("1m30s", 90.0), ("1.5s", 1.5), ("300ms", 0.3), ("1h", 3600.0), ("-5s", -5.0)],
)
def test_go_durations(text: str, seconds: float) -> None:
    assert parse_go_duration(text) == pytest.approx(seconds)


@pytest.mark.parametrize("text", ["", "10", "s", "10x", "1m 30s", "abc"])
def test_invalid_go_durations(text: str) -> None:
    assert parse_go_duration(text) is None


@pytest.mark.parametrize(
    ("env", "pre_stop", "drain"),
    [
        ({}, 0.0, 30.0),
        ({"PRE_STOP": "0"}, 0.0, 30.0),
        ({"PRE_STOP": "15s", "SHUTDOWN_TIMEOUT": "45s"}, 15.0, 45.0),
        ({"PRE_STOP": "junk"}, 60.0, 30.0),  # unparsable: one minute, as in common-go
        ({"PRE_STOP": "10m"}, 300.0, 30.0),  # capped at five minutes
        ({"PRE_STOP": "50s", "GRACEFUL_TIMEOUT": "60s"}, 50.0, 10.0),  # the whole shutdown is bounded
    ],
)
def test_shutdown_timings(env: dict[str, str], pre_stop: float, drain: float, monkeypatch: pytest.MonkeyPatch) -> None:
    for name in ("PRE_STOP", "SHUTDOWN_TIMEOUT", "GRACEFUL_TIMEOUT"):
        monkeypatch.delenv(name, raising=False)
    for name, value in env.items():
        monkeypatch.setenv(name, value)
    timings = ShutdownTimings.from_env()
    assert (timings.pre_stop, timings.drain) == (pre_stop, drain)
    assert timings.graceful == (60.0 if "GRACEFUL_TIMEOUT" in env else 360.0)


# ── Probes and health ─────────────────────────────────────────────────────────


def test_liveness_stays_up_and_readiness_follows_the_serving_state() -> None:
    async def run() -> None:
        stack = make_stack()
        try:
            statuses = []
            for transition in (None, stack.health.set_serving, stack.health.set_draining):
                if transition is not None:
                    await transition()
                live = await request(stack.app, "/healthz", method="GET")
                ready = await request(stack.app, "/readyz", method="GET")
                statuses.append((live.status, ready.status, ready.body))
            assert statuses == [(200, 503, b"NOT_SERVING"), (200, 200, b"SERVING"), (200, 503, b"NOT_SERVING")]
        finally:
            await stack.close()

    asyncio.run(run())


def test_grpc_health_service_needs_no_credentials_and_reports_draining() -> None:
    async def run() -> None:
        stack = make_stack()
        server = build_grpc_server(stack.rpcs, stack.provider, stack.health)
        port = server.add_insecure_port("127.0.0.1:0")
        await server.start()
        try:
            async with grpc.aio.insecure_channel(f"127.0.0.1:{port}") as channel:
                health = health_pb2_grpc.HealthStub(channel)

                async def status(service: str) -> int:
                    response = await health.Check(health_pb2.HealthCheckRequest(service=service))
                    return int(response.status)

                serving, not_serving = (
                    health_pb2.HealthCheckResponse.SERVING,
                    health_pb2.HealthCheckResponse.NOT_SERVING,
                )
                await stack.health.set_serving()
                assert [await status(name) for name in ("", "playground.v1.PlaygroundService")] == [serving, serving]
                await stack.health.set_draining()
                assert [await status(name) for name in ("", "auth.v1.AuthService")] == [not_serving, not_serving]
        finally:
            await server.stop(grace=None)
            await stack.close()

    asyncio.run(run())


# ── CORS ──────────────────────────────────────────────────────────────────────


def _cors_headers(origin: str) -> dict[str, str]:
    return {"content-type": "application/json", "host": "api.example.com", "origin": origin}


def test_cors_allow_list_is_enforced_and_default_mirrors_any_origin() -> None:
    async def run() -> None:
        restricted = make_stack(auth=False, cors=CorsConfig(allowed_origins=["https://app.example.com"]))
        default = make_stack(auth=False)
        disabled = make_stack(auth=False, cors=CorsConfig(disabled=True))
        path = "/playground.v1.PlaygroundService/ListScenarios"
        try:
            allowed = await request(restricted.app, path, b"{}", headers=_cors_headers("https://app.example.com"))
            assert allowed.headers["access-control-allow-origin"] == "https://app.example.com"
            assert allowed.headers["access-control-allow-credentials"] == "true"

            denied = await request(restricted.app, path, b"{}", headers=_cors_headers("https://evil.example.com"))
            assert denied.status == 200 and "access-control-allow-origin" not in denied.headers
            preflight = await request(
                restricted.app, path, method="OPTIONS", headers=_cors_headers("https://evil.example.com")
            )
            assert preflight.status == 200 and "access-control-allow-origin" not in preflight.headers

            # What the SPA sends cross-origin: Connect headers and a connect+json stream.
            spa = await request(
                default.app,
                "/playground.v1.PlaygroundService/Chat",
                method="OPTIONS",
                headers={
                    "host": "api.example.com",
                    "origin": "https://playground.example.com",
                    "access-control-request-method": "POST",
                    "access-control-request-headers": "connect-protocol-version,connect-timeout-ms,content-type",
                },
            )
            allowed_headers = {name.strip().lower() for name in spa.headers["access-control-allow-headers"].split(",")}
            assert {
                "connect-protocol-version",
                "connect-timeout-ms",
                "content-type",
                "authorization",
            } <= allowed_headers
            assert "POST" in spa.headers["access-control-allow-methods"]

            mirrored = await request(default.app, path, b"{}", headers=_cors_headers("https://anything.example.com"))
            assert mirrored.headers["access-control-allow-origin"] == "https://anything.example.com"
            no_origin = await request(default.app, path, b"{}", headers={"content-type": "application/json"})
            assert "access-control-allow-origin" not in no_origin.headers

            off = await request(disabled.app, path, b"{}", headers=_cors_headers("https://app.example.com"))
            assert "access-control-allow-origin" not in off.headers
        finally:
            for stack in (restricted, default, disabled):
                await stack.close()

    asyncio.run(run())


# ── Access log ────────────────────────────────────────────────────────────────


def test_one_access_log_line_per_call_with_identity_on_both_transports() -> None:
    async def run() -> list[dict[str, object]]:
        stack = make_stack()
        server = build_grpc_server(stack.rpcs, stack.provider, stack.health)
        port = server.add_insecure_port("127.0.0.1:0")
        await server.start()
        try:
            with structlog.testing.capture_logs(processors=[structlog.contextvars.merge_contextvars]) as logs:
                await call(stack.app, "/playground.v1.PlaygroundService/ListScenarios", {}, token=token_for("alice"))
                await call(stack.app, "/playground.v1.PlaygroundService/ListScenarios", {})
                async with grpc.aio.insecure_channel(f"127.0.0.1:{port}") as channel:
                    playground = playground_pb2_grpc.PlaygroundServiceStub(channel)
                    metadata = (("authorization", f"Bearer {token_for('bob')}"), ("x-request-id", "req-1"))
                    await playground.ListScenarios(playground_pb2.ListScenariosRequest(), metadata=metadata)
                    with pytest.raises(grpc.aio.AioRpcError):
                        await playground.GetArtifact(
                            playground_pb2.GetArtifactRequest(artifact_id="missing"), metadata=metadata
                        )
                # The server writes its line after the client has its status; let it finish.
                for _ in range(100):
                    if sum(entry.get("event") == "POST" for entry in logs) == 4:
                        break
                    await asyncio.sleep(0.01)
            return [dict(entry) for entry in logs if entry.get("event") == "POST"]
        finally:
            await server.stop(grace=None)
            await stack.close()

    lines = asyncio.run(run())
    summary = [
        (line["protocol"], line["action"], line["status"], line.get("user_id"), line["log_level"]) for line in lines
    ]
    assert summary == [
        ("connect", "/playground.v1.PlaygroundService/ListScenarios", 200, "alice", "info"),
        ("connect", "/playground.v1.PlaygroundService/ListScenarios", 401, None, "warning"),
        ("grpc", "/playground.v1.PlaygroundService/ListScenarios", 200, "bob", "info"),
        ("grpc", "/playground.v1.PlaygroundService/GetArtifact", 404, "bob", "warning"),
    ]
    assert [line.get("grpc_code") for line in lines[2:]] == ["OK", "NotFound"]
    assert lines[2]["request_id"] == "req-1"


# ── JWKS refresh ──────────────────────────────────────────────────────────────


def test_unknown_key_ids_cannot_force_a_jwks_refetch_per_request() -> None:
    async def run() -> int:
        provider = test_provider()
        fetches = 0

        async def fetch() -> None:
            nonlocal fetches
            fetches += 1

        provider._fetch_jwks = fetch  # type: ignore[method-assign]
        header = base64.urlsafe_b64encode(b'{"alg":"RS256","kid":"rotated-or-forged"}').rstrip(b"=").decode()
        try:
            for _ in range(5):
                with pytest.raises(ValueError, match="unknown key id"):
                    await provider.validate_token(f"{header}.e30.c2ln")
        finally:
            await provider.close()
        return fetches

    assert asyncio.run(run()) == 1


# ── Connect JSON codec ────────────────────────────────────────────────────────


def test_json_responses_are_one_line() -> None:
    async def run() -> bytes:
        stack = make_stack(auth=False)
        try:
            response = await call(stack.app, "/playground.v1.PlaygroundService/ListScenarios", {})
        finally:
            await stack.close()
        assert response.status == 200
        return response.body

    assert b"\n" not in asyncio.run(run())


# ── HTTP/2: request data that arrives after the response ──────────────────────


def test_request_data_after_an_early_response_does_not_end_the_connection() -> None:
    """A call refused before its body is read must not take down the HTTP/2 connection.

    Admission answers from the headers alone. The client's DATA frames for that stream can
    still be on their way; for a response without trailers (REST, Connect unary) Hypercorn
    0.18.0 raises KeyError for them and drops the whole connection, with every other call
    multiplexed on it. `connect_server` guards against that; without the guard this test
    fails at the second request ("the server closed the connection").
    """
    import h2.config
    import h2.connection
    import h2.events

    from live import LiveServer

    async def run() -> None:
        async with LiveServer.start(auth=True) as server:
            reader, writer = await asyncio.open_connection("127.0.0.1", server.http_port)
            connection = h2.connection.H2Connection(h2.config.H2Configuration(header_encoding="utf-8"))
            connection.initiate_connection()

            async def flush() -> None:
                writer.write(connection.data_to_send())
                await writer.drain()

            async def response_of(stream_id: int) -> dict[str, str]:
                """Headers and trailers of a stream's response, read to its end."""
                received: dict[str, str] = {}
                while True:
                    data = await asyncio.wait_for(reader.read(65536), 5)
                    assert data, "the server closed the connection"
                    for event in connection.receive_data(data):
                        if isinstance(event, h2.events.ResponseReceived | h2.events.TrailersReceived):
                            if event.stream_id == stream_id:
                                received.update(dict(event.headers))  # type: ignore[arg-type]
                        elif isinstance(event, h2.events.StreamEnded) and event.stream_id == stream_id:
                            await flush()
                            return received
                        elif isinstance(event, h2.events.ConnectionTerminated):
                            raise AssertionError("the server terminated the connection")
                    await flush()

            common = [(":scheme", "http"), (":authority", "localhost")]
            # An unauthenticated REST call: refused from its headers, the body not yet sent.
            connection.send_headers(
                1, [(":method", "POST"), (":path", "/v1/scenarios"), *common, ("content-type", "application/json")]
            )
            await flush()
            assert (await response_of(1))[":status"] == "401"

            # The request body arrives after the response has ended.
            connection.send_data(1, b'{"title":', end_stream=False)
            connection.send_data(1, b'"late"}', end_stream=True)
            await flush()

            # The connection is still usable.
            connection.send_headers(3, [(":method", "GET"), (":path", "/healthz"), *common], end_stream=True)
            await flush()
            assert (await response_of(3))[":status"] == "200"
            writer.close()

    asyncio.run(run())

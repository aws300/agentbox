"""Settings model and config loader.

The file is the ConfigMap all three backends read (see charts/templates/backend.yaml):

  apis:
    httpAddr: "[::]:8080"
    grpcAddr: "[::]:8081"
    metricsAddr: "[::]:9090"
    tracing: false            # export spans (OTEL_* env names the collector)
    reflection: false         # gRPC server reflection (contracts/reflection.md)
    rateLimit: {...}          # contracts/rate-limiting.md; absent: nothing is limited
    timeouts: {...}           # contracts/rate-limiting.md; absent: no server-side deadline
    cors:                     # optional; keys are read case-insensitively, like Go/Rust
      allowedOrigins: ["https://app.example.com"]
  dependencies:
    auth: "oidc://clientID:clientSecret@issuer?scope=...&oidc_logout=false"
    redis: "redis://host:6379"                                # empty: buckets in memory
  playground: {...}           # agentbox, delegation, agent, scenarios, limits: see PlaygroundConfig
  log:
    level: info

A key this backend does not know is ignored, so a newer chart can be rolled out before a
newer image. A value it knows but cannot use (``apis.rateLimit``, ``apis.timeouts``, a
``playground`` duration) is an error: ``load_config`` raises and the process exits before
it serves.

Location: ``-c <path>`` / ``--config <path>``, then ``$CONFIG_PATH``, then
``configs/config.yaml``. Environment overrides use the ``APP_`` prefix, for example
``APP_APIS_HTTPADDR=":9000"`` or ``APP_DEPENDENCIES_AUTH="oidc://..."``. The two secrets of
the playground are read from the environment only: ``PLAYGROUND_AGENT_SECRET`` and, for
local work without an authorization server, ``PLAYGROUND_AGENTBOX_TOKEN``.
"""

from __future__ import annotations

import argparse
import os
from collections.abc import Sequence
from typing import Any

import yaml
from pydantic import BaseModel, ConfigDict, Field, model_validator

from infra.ratelimit import Limiter, Store, TrustedProxies
from infra.shutdown import parse_go_duration
from infra.timeouts import Timeouts

DEFAULT_PATH = "configs/config.yaml"


class ConfigError(ValueError):
    """A configuration value that cannot be used; the process must not start."""


class CorsConfig(BaseModel):
    """Same meaning as common-go ``mux.CORSConfig``."""

    disabled: bool = False
    # Empty or ["*"] mirrors any Origin (the Go default); otherwise only the listed origins.
    allowed_origins: list[str] = Field(default_factory=list)
    allowed_headers: list[str] = Field(default_factory=list)
    expose_headers: list[str] = Field(default_factory=list)

    @model_validator(mode="before")
    @classmethod
    def _fold_keys(cls, data: Any) -> Any:
        # The Go struct has no yaml tags, so ConfigMaps in the wild spell these keys
        # AllowedOrigins, allowedOrigins or allowedorigins.
        if not isinstance(data, dict):
            return data
        names = {name.replace("_", ""): name for name in cls.model_fields}
        return {names.get(str(key).replace("_", "").lower(), key): value for key, value in data.items()}


class ApisConfig(BaseModel):
    model_config = ConfigDict(populate_by_name=True)

    httpAddr: str = "[::]:8080"
    grpcAddr: str = "[::]:8081"
    metricsAddr: str = "[::]:9090"
    tracing: bool = False
    reflection: bool = False
    # Kept as written; parsed (and refused when invalid) by rate_limiter() and
    # parsed_timeouts(), which load_config calls once so that a bad value is fatal.
    rateLimit: Any = None
    timeouts: Any = None
    cors: CorsConfig = Field(default_factory=CorsConfig)

    def rate_limiter(self, store: Store | None = None) -> Limiter | None:
        """The limiter of ``apis.rateLimit``; None when nothing is limited."""
        return Limiter.parse(self.rateLimit, store)

    def trusted_proxies(self) -> TrustedProxies:
        """``apis.rateLimit.trustedProxies``: who may name the client in X-Forwarded-For.

        Read whether or not the limiter limits anything: the access log's ``ip`` is the
        same client IP.
        """
        return TrustedProxies.parse_block(self.rateLimit)

    def parsed_timeouts(self) -> Timeouts:
        return Timeouts.parse(self.timeouts)

    @property
    def http_port(self) -> int:
        return split_addr(self.httpAddr)[1]

    @property
    def grpc_port(self) -> int:
        return split_addr(self.grpcAddr)[1]


class DependenciesConfig(BaseModel):
    auth: str = ""
    redis: str = ""


def _seconds(key: str, value: object) -> float:
    """Seconds of a duration such as ``10m`` or ``900s``; anything else is a ConfigError."""
    seconds = parse_go_duration(value) if isinstance(value, str) else None
    if seconds is None or seconds <= 0:
        raise ConfigError(f"{key}: {value!r} is not a positive duration")
    return seconds


class AgentboxConfig(BaseModel):
    """Where agentbox is, and what the agent may do there for a user."""

    # Base URL of agentbox's public API. MCP is <url>/mcp, HTTP is <url>/agentbox.v1.<Service>/<Method>.
    url: str = ""
    # agentbox's API identifier at the authorization server: the `resource` of the
    # delegation and of the token exchange, and the `aud` of the delegated token. Empty: `url`.
    audience: str = ""
    # The scopes asked for, space-separated. The agent's allowed scopes at the authorization
    # server and the user's delegation cap them.
    scopes: str = "box:use browser:use browser:cdp browser:view search:use toolset:use agent:use"

    @property
    def resource(self) -> str:
        return self.audience or self.url.rstrip("/")


class DelegationConfig(BaseModel):
    """The playground as an agent of the authorization server (app/playground/delegation.py)."""

    # Empty: the issuer of dependencies.auth.
    issuer: str = ""
    # Empty: <issuer>/auth/v1/user/delegations and <issuer>/auth/v1/token.
    delegationEndpoint: str = ""
    tokenEndpoint: str = ""
    agentId: str = ""
    # Lifetime of a delegated token (the delegation's ttl_sec). It must outlast one turn.
    tokenTtl: str = "15m"

    @property
    def token_ttl_seconds(self) -> int:
        return int(_seconds("playground.delegation.tokenTtl", self.tokenTtl))


class AgentConfig(BaseModel):
    """The Claude Agent SDK agent. The model runs on Amazon Bedrock with the pod's IAM role."""

    # A Bedrock model id or inference-profile id that the pod's role may invoke.
    model: str = "us.anthropic.claude-sonnet-5"
    # Empty: AWS_REGION of the process.
    awsRegion: str = ""
    # A turn that runs longer is stopped and answers TIMEOUT.
    turnTimeout: str = "10m"
    # Model round trips per turn.
    maxTurns: int = 60
    # Where the SDK keeps conversation transcripts. Empty: a private temporary directory.
    stateDir: str = ""

    @property
    def turn_timeout_seconds(self) -> float:
        return _seconds("playground.agent.turnTimeout", self.turnTimeout)


class ScenarioConfig(BaseModel):
    """Names of what the scenarios use in agentbox (all admin-defined there)."""

    desktopEnvironment: str = "desktop"
    codeEnvironment: str = "code"
    browserEnvironment: str = "browser"
    # The Tool Box: a toolset of agentbox (`/mcp/toolsets/<name>`) with the tools `echo` and
    # `add`, and the gateway target they belong to. A gateway lists a tool as
    # `<target>___<tool>`; leave the target empty for a toolset that lists plain names.
    toolset: str = "demo"
    toolsetTarget: str = "agentbox-demo-tools"
    # The Sub Agent Box: the managed agent it delegates to.
    managedAgent: str = "assistant"


class LimitsConfig(BaseModel):
    """Bounds of the in-memory state. All of it is per process: run one replica."""

    conversationsPerUser: int = 8
    conversationTtl: str = "2h"
    artifactMaxBytes: int = 8 * 1024 * 1024
    artifactsPerUserBytes: int = 64 * 1024 * 1024
    artifactTtl: str = "2h"
    browserIdleTimeout: str = "5m"

    @property
    def conversation_ttl_seconds(self) -> float:
        return _seconds("playground.limits.conversationTtl", self.conversationTtl)

    @property
    def artifact_ttl_seconds(self) -> float:
        return _seconds("playground.limits.artifactTtl", self.artifactTtl)

    @property
    def browser_idle_seconds(self) -> float:
        return _seconds("playground.limits.browserIdleTimeout", self.browserIdleTimeout)


class PlaygroundConfig(BaseModel):
    agentbox: AgentboxConfig = Field(default_factory=AgentboxConfig)
    delegation: DelegationConfig = Field(default_factory=DelegationConfig)
    agent: AgentConfig = Field(default_factory=AgentConfig)
    scenarios: ScenarioConfig = Field(default_factory=ScenarioConfig)
    limits: LimitsConfig = Field(default_factory=LimitsConfig)
    # Secrets, from the environment only (never from the file, never logged).
    agent_secret: str = Field(default="", exclude=True, repr=False)
    agentbox_token: str = Field(default="", exclude=True, repr=False)

    def check(self) -> None:
        """Parse every duration once, so that a bad value stops the process at startup."""
        _ = self.delegation.token_ttl_seconds, self.agent.turn_timeout_seconds
        _ = self.limits.conversation_ttl_seconds, self.limits.artifact_ttl_seconds, self.limits.browser_idle_seconds
        if self.agentbox.url and not self.agentbox.url.startswith(("https://", "http://")):
            raise ConfigError(f"playground.agentbox.url: {self.agentbox.url!r} is not an http(s) URL")
        if self.delegation.token_ttl_seconds < self.agent.turn_timeout_seconds + 60:
            raise ConfigError(
                "playground.delegation.tokenTtl must be at least one minute longer than agent.turnTimeout"
            )


class LogConfig(BaseModel):
    level: str = "info"


class Settings(BaseModel):
    apis: ApisConfig = Field(default_factory=ApisConfig)
    dependencies: DependenciesConfig = Field(default_factory=DependenciesConfig)
    playground: PlaygroundConfig = Field(default_factory=PlaygroundConfig)
    log: LogConfig = Field(default_factory=LogConfig)
    log_format: str = "json"


def split_addr(addr: str) -> tuple[str, int]:
    """Split a Go-style listen address; an empty host means every interface."""
    host, _, port = addr.rpartition(":")
    return host.strip("[]"), int(port)


def bind_address(addr: str) -> str:
    """``host:port`` for Hypercorn and grpc; a wildcard host binds dual-stack ``[::]``."""
    host, port = split_addr(addr)
    if host in {"", "::"}:
        return f"[::]:{port}"
    return f"[{host}]:{port}" if ":" in host else f"{host}:{port}"


def config_path(argv: Sequence[str] | None = None) -> str:
    parser = argparse.ArgumentParser(prog="app-server", description="ConnectRPC + gRPC backend")
    parser.add_argument("-c", "--config", default=os.environ.get("CONFIG_PATH") or DEFAULT_PATH)
    path: str = parser.parse_args(argv).config
    return path


def load_config(argv: Sequence[str] | None = None) -> Settings:
    """Load the YAML config; a missing or malformed file is a startup error."""
    with open(config_path(argv)) as f:
        data: dict[str, Any] = yaml.safe_load(f) or {}

    # A section that is present but empty (`playground:`) means its defaults.
    settings = Settings(**{key: value for key, value in data.items() if value is not None})
    _apply_env_overrides(settings)
    # Parsed here once, for the errors: an invalid value must stop the process before it
    # connects to anything or serves a request.
    settings.apis.rate_limiter()
    settings.apis.parsed_timeouts()
    settings.playground.agent_secret = os.environ.get("PLAYGROUND_AGENT_SECRET", "")
    settings.playground.agentbox_token = os.environ.get("PLAYGROUND_AGENTBOX_TOKEN", "")
    settings.playground.check()
    return settings


def _apply_env_overrides(settings: Settings) -> None:
    prefix = "APP_"
    for key, value in os.environ.items():
        if not key.startswith(prefix):
            continue
        rest = key[len(prefix) :].lower()
        if rest == "apis_httpaddr":
            settings.apis.httpAddr = value
        elif rest == "apis_grpcaddr":
            settings.apis.grpcAddr = value
        elif rest == "apis_metricsaddr":
            settings.apis.metricsAddr = value
        elif rest == "dependencies_auth":
            settings.dependencies.auth = value
        elif rest == "playground_agentbox_url":
            settings.playground.agentbox.url = value
        elif rest == "playground_agent_model":
            settings.playground.agent.model = value
        elif rest == "dependencies_redis":
            settings.dependencies.redis = value
        elif rest == "log_level":
            settings.log.level = value
        elif rest == "log_format":
            settings.log_format = value

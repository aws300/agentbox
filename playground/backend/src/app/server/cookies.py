"""Encrypted HttpOnly cookie sessions for Connect HTTP requests."""

from __future__ import annotations

import asyncio
import base64
import os
import re
from dataclasses import dataclass
from http.cookies import CookieError as HTTPCookieError
from http.cookies import SimpleCookie
from typing import Any, Self, cast

import httpx
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

from app.server.auth_interceptors import PUBLIC_METHODS
from app.server.identity import remember_validated
from app.server.types import ASGIApp, ASGIReceive, ASGISend
from infra.logging import get_logger, inject
from infra.oidc import OIDCProvider

log = get_logger(__name__)

COOKIE_REFRESH_NAME = "credentials_refresh"
COOKIE_TOKEN_NAME = "credentials_token"
COOKIE_MODE_DISABLED = ""
COOKIE_MODE_HOST_ONLY = "true"
COOKIE_MODE_DOMAIN = "*"

_CLOCK_SKEW_SLACK = 60
_DEFAULT_REFRESH_MAX_AGE = 30 * 24 * 60 * 60
_DEFAULT_TOKEN_MAX_AGE = 60 * 60
_AES_KEY_SIZE = 32
_REFRESH_TIMEOUT_SECONDS = 10.0
_JWT_FORMAT = re.compile(r"^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$")


class CookieError(ValueError):
    """Cookie configuration, encryption, or refresh failure."""


@dataclass(frozen=True, slots=True)
class RefreshResponse:
    access_token: str = ""
    refresh_token: str = ""
    id_token: str = ""
    expires_in: int = 0
    refresh_expires_in: int = 0

    @classmethod
    def from_json(cls, raw: object) -> Self:
        if not isinstance(raw, dict):
            raise CookieError("decode token response: expected JSON object")
        data = cast(dict[str, Any], raw)
        try:
            return cls(
                access_token=_string_value(data, "access_token"),
                refresh_token=_string_value(data, "refresh_token"),
                id_token=_string_value(data, "id_token"),
                expires_in=_integer_value(data, "expires_in"),
                refresh_expires_in=_integer_value(data, "refresh_expires_in"),
            )
        except (TypeError, ValueError) as exc:
            raise CookieError(f"decode token response: {exc}") from exc


def _string_value(data: dict[str, Any], key: str) -> str:
    value = data.get(key, "")
    if not isinstance(value, str):
        raise TypeError(f"{key} must be a string")
    return value


def _integer_value(data: dict[str, Any], key: str) -> int:
    value = data.get(key, 0)
    if isinstance(value, bool) or not isinstance(value, int):
        raise TypeError(f"{key} must be an integer")
    return value


def is_jwt_format(value: str) -> bool:
    return _JWT_FORMAT.fullmatch(value) is not None


def is_native_grpc_content_type(content_type: str) -> bool:
    """Return true for native gRPC, while preserving gRPC-Web Cookie support."""
    normalized = content_type.split(";", 1)[0].strip().lower()
    return normalized.startswith("application/grpc") and not normalized.startswith("application/grpc-web")


class CookieManager:
    """AES-256-GCM cookie encryption with decrypt-only previous-key fallback."""

    def __init__(self, mode: str, primary_key: bytes, previous_key: bytes | None = None) -> None:
        if mode not in {COOKIE_MODE_HOST_ONLY, COOKIE_MODE_DOMAIN}:
            raise CookieError("invalid cookie mode (expected 'true' or '*')")
        if len(primary_key) != _AES_KEY_SIZE:
            raise CookieError(f"cookie key must be 32 bytes, got {len(primary_key)}")
        if previous_key is not None and len(previous_key) != _AES_KEY_SIZE:
            raise CookieError(f"previous cookie key must be 32 bytes, got {len(previous_key)}")
        self.mode = mode
        self._primary = AESGCM(primary_key)
        self._previous = AESGCM(previous_key) if previous_key is not None else None

    @classmethod
    def from_env(cls) -> Self | None:
        mode = os.environ.get("CREDENTIALS_COOKIE", COOKIE_MODE_DISABLED)
        if mode == COOKIE_MODE_DISABLED:
            return None
        if mode not in {COOKIE_MODE_HOST_ONLY, COOKIE_MODE_DOMAIN}:
            raise CookieError("invalid CREDENTIALS_COOKIE value (expected '', 'true', or '*')")

        primary_encoded = os.environ.get("COOKIE_KEY", "")
        if primary_encoded:
            primary = _decode_key(primary_encoded, "COOKIE_KEY")
        else:
            primary = os.urandom(_AES_KEY_SIZE)
            log.warning(
                "cookie.key_ephemeral",
                msg="COOKIE_KEY not set; sessions will be invalidated on process restart",
            )

        previous_encoded = os.environ.get("COOKIE_KEY_PREVIOUS", "")
        previous = _decode_key(previous_encoded, "COOKIE_KEY_PREVIOUS") if previous_encoded else None
        return cls(mode, primary, previous)

    def encrypt(self, plaintext: str) -> str:
        nonce = os.urandom(12)
        sealed = nonce + self._primary.encrypt(nonce, plaintext.encode(), None)
        return base64.urlsafe_b64encode(sealed).rstrip(b"=").decode()

    def decrypt(self, encoded: str) -> str:
        try:
            raw = _decode_base64(encoded)
        except ValueError as exc:
            raise CookieError(f"base64 decode: {exc}") from exc
        if len(raw) < 12:
            raise CookieError("ciphertext too short")
        nonce, ciphertext = raw[:12], raw[12:]
        try:
            return self._primary.decrypt(nonce, ciphertext, None).decode()
        except Exception as primary_error:
            if self._previous is None:
                raise CookieError("decrypt cookie with primary key") from primary_error
            try:
                return self._previous.decrypt(nonce, ciphertext, None).decode()
            except Exception as previous_error:
                raise CookieError("decrypt cookie with primary and previous keys") from previous_error

    def build_refresh_cookie(
        self,
        refresh_token: str,
        host: str,
        refresh_expires_in: int,
        secure: bool,
    ) -> str:
        max_age = _max_age(refresh_expires_in, _DEFAULT_REFRESH_MAX_AGE)
        return self._build_cookie(COOKIE_REFRESH_NAME, refresh_token, host, max_age, secure)

    def build_token_cookie(
        self,
        id_token: str,
        access_token: str,
        host: str,
        expires_in: int,
        secure: bool,
    ) -> str | None:
        # The session is the ACCESS token (the template prefers the ID token): the playground
        # exchanges it for a token to act for the user, and an ID token is not accepted as
        # the subject of that exchange.
        payload = _select_bearer(id_token, access_token)
        if payload is None:
            return None
        max_age = _max_age(expires_in, _DEFAULT_TOKEN_MAX_AGE)
        return self._build_cookie(COOKIE_TOKEN_NAME, payload, host, max_age, secure)

    def clear_cookies(self, host: str, secure: bool) -> tuple[str, str]:
        return (
            self._serialize_cookie(COOKIE_REFRESH_NAME, "", host, 0, secure),
            self._serialize_cookie(COOKIE_TOKEN_NAME, "", host, 0, secure),
        )

    def _build_cookie(self, name: str, plaintext: str, host: str, max_age: int, secure: bool) -> str:
        return self._serialize_cookie(name, self.encrypt(plaintext), host, max_age, secure)

    def _serialize_cookie(self, name: str, value: str, host: str, max_age: int, secure: bool) -> str:
        parts = [f"{name}={value}", "Path=/"]
        if self.mode == COOKIE_MODE_DOMAIN:
            parts.append(f"Domain={_apex_domain(host)}")
        parts.extend((f"Max-Age={max_age}", "HttpOnly"))
        if secure:
            parts.append("Secure")
        parts.append("SameSite=Lax")
        return "; ".join(parts)


class CookieAuthMiddleware:
    """Inject cookie credentials before Connect authentication runs."""

    def __init__(self, app: ASGIApp, manager: CookieManager, provider: OIDCProvider) -> None:
        self._app = app
        self._manager = manager
        self._provider = provider
        self._http = httpx.AsyncClient(timeout=_REFRESH_TIMEOUT_SECONDS)
        self._refresh_lock = asyncio.Lock()
        self._refresh_tasks: dict[str, asyncio.Task[RefreshResponse]] = {}

    async def close(self) -> None:
        async with self._refresh_lock:
            tasks = tuple(self._refresh_tasks.values())
            self._refresh_tasks.clear()
        for task in tasks:
            task.cancel()
        if tasks:
            await asyncio.gather(*tasks, return_exceptions=True)
        await self._http.aclose()

    async def __call__(self, scope: dict[str, Any], receive: ASGIReceive, send: ASGISend) -> None:
        if scope.get("type") != "http":
            await self._app(scope, receive, send)
            return

        headers = _headers(scope)
        # Public RPCs need no credentials, so there is nothing to inject or refresh for them.
        if scope.get("path") in PUBLIC_METHODS or is_native_grpc_content_type(headers.get("content-type", "")):
            await self._app(scope, receive, send)
            return

        if headers.get("authorization"):
            await self._app(scope, receive, send)
            return

        response_cookies: list[str] = []
        bearer = await self._token_from_cookie(headers)
        if bearer is None:
            refresh_token = self._refresh_from_cookie(headers)
            if refresh_token:
                host = _request_host(scope, headers)
                secure = _request_is_https(scope, headers)
                try:
                    refreshed = await self._refresh_singleflight(refresh_token)
                    bearer = _select_bearer(refreshed.id_token, refreshed.access_token)
                    if bearer is None:
                        raise CookieError("refresh response does not contain a JWT suitable for authentication")
                except Exception as exc:
                    inject(cookie_refresh="failed", error=str(exc))
                    response_cookies.extend(self._manager.clear_cookies(host, secure))
                else:
                    rotated_refresh = refreshed.refresh_token or refresh_token
                    response_cookies.append(
                        self._manager.build_refresh_cookie(
                            rotated_refresh,
                            host,
                            refreshed.refresh_expires_in,
                            secure,
                        )
                    )
                    token_cookie = self._manager.build_token_cookie(
                        refreshed.id_token,
                        refreshed.access_token,
                        host,
                        refreshed.expires_in,
                        secure,
                    )
                    if token_cookie is not None:
                        response_cookies.append(token_cookie)

        next_scope = scope
        if bearer:
            next_scope = {**scope, "headers": _with_authorization(scope, bearer)}

        async def _send(message: dict[str, Any]) -> None:
            if message["type"] == "http.response.start" and response_cookies:
                raw_headers = list(message.get("headers", []))
                raw_headers.extend((b"set-cookie", value.encode()) for value in response_cookies)
                message = {**message, "headers": raw_headers}
            await send(message)

        await self._app(next_scope, receive, _send)

    async def _token_from_cookie(self, headers: dict[str, str]) -> str | None:
        value = _cookie_value(headers, COOKIE_TOKEN_NAME)
        if not value:
            return None
        try:
            token = self._manager.decrypt(value)
            claims = await self._provider.validate_token(token)
        except (CookieError, ValueError):
            return None
        # The auth interceptor is about to check this same token; spare it the work.
        remember_validated(token, claims)
        return token or None

    def _refresh_from_cookie(self, headers: dict[str, str]) -> str | None:
        value = _cookie_value(headers, COOKIE_REFRESH_NAME)
        if not value:
            return None
        try:
            token = self._manager.decrypt(value)
        except CookieError:
            return None
        return token or None

    async def _refresh_singleflight(self, refresh_token: str) -> RefreshResponse:
        async with self._refresh_lock:
            task = self._refresh_tasks.get(refresh_token)
            if task is None:
                task = asyncio.create_task(self._refresh_and_remove(refresh_token))
                task.add_done_callback(_consume_task_exception)
                self._refresh_tasks[refresh_token] = task
        return await asyncio.shield(task)

    async def _refresh_and_remove(self, refresh_token: str) -> RefreshResponse:
        try:
            return await self._refresh(refresh_token)
        finally:
            async with self._refresh_lock:
                current = self._refresh_tasks.get(refresh_token)
                if current is asyncio.current_task():
                    del self._refresh_tasks[refresh_token]

    async def _refresh(self, refresh_token: str) -> RefreshResponse:
        discovery = self._provider.get_discovery()
        if not discovery.token_endpoint:
            raise CookieError("token endpoint not discovered")
        form = {
            "grant_type": "refresh_token",
            "client_id": self._provider.client_id,
            "refresh_token": refresh_token,
        }
        if self._provider.client_secret:
            form["client_secret"] = self._provider.client_secret
        try:
            response = await self._http.post(
                discovery.token_endpoint,
                data=form,
                headers={"Content-Type": "application/x-www-form-urlencoded"},
            )
        except httpx.HTTPError as exc:
            raise CookieError(f"do refresh request: {exc}") from exc
        if response.status_code != 200:
            raise CookieError(f"token endpoint {response.status_code}: {response.text}")
        try:
            payload: object = response.json()
        except ValueError as exc:
            raise CookieError(f"decode token response: {exc}") from exc
        return RefreshResponse.from_json(payload)


def _consume_task_exception(task: asyncio.Task[RefreshResponse]) -> None:
    if not task.cancelled():
        task.exception()


def _decode_key(encoded: str, name: str) -> bytes:
    try:
        key = _decode_base64(encoded)
    except ValueError as exc:
        raise CookieError(f"parse {name}: {exc}") from exc
    if len(key) != _AES_KEY_SIZE:
        raise CookieError(f"{name} must decode to 32 bytes, got {len(key)}")
    return key


def _decode_base64(encoded: str) -> bytes:
    padding = "=" * (-len(encoded) % 4)
    return base64.b64decode(encoded + padding, altchars=b"-_", validate=True)


def _max_age(expires_in: int, fallback: int) -> int:
    if expires_in <= 0:
        return fallback - _CLOCK_SKEW_SLACK
    adjusted = expires_in - _CLOCK_SKEW_SLACK
    return adjusted if adjusted > 0 else _CLOCK_SKEW_SLACK


def _apex_domain(host: str) -> str:
    hostname = host.split(":", 1)[0]
    labels = hostname.split(".")
    return hostname if len(labels) <= 2 else ".".join(labels[-2:])


def _headers(scope: dict[str, Any]) -> dict[str, str]:
    raw_headers = cast(list[tuple[bytes, bytes]], scope.get("headers", []))
    return {key.decode().lower(): value.decode() for key, value in raw_headers}


def _cookie_value(headers: dict[str, str], name: str) -> str:
    raw = headers.get("cookie", "")
    if not raw:
        return ""
    parsed = SimpleCookie()
    try:
        parsed.load(raw)
    except HTTPCookieError:
        return ""
    morsel = parsed.get(name)
    return morsel.value if morsel is not None else ""


def _request_host(scope: dict[str, Any], headers: dict[str, str]) -> str:
    host = headers.get("host") or headers.get("x-forwarded-host")
    if host:
        return host
    server = scope.get("server")
    if isinstance(server, tuple) and len(server) == 2:
        return f"{server[0]}:{server[1]}"
    return ""


def _request_is_https(scope: dict[str, Any], headers: dict[str, str]) -> bool:
    if scope.get("scheme") == "https":
        return True
    if headers.get("x-forwarded-proto", "").lower() == "https":
        return True
    if headers.get("x-forwarded-scheme", "").lower() == "https":
        return True
    if "proto=https" in headers.get("forwarded", "").lower():
        return True
    return os.environ.get("DEV_INSECURE_COOKIES") != "1"


def _with_authorization(scope: dict[str, Any], token: str) -> list[tuple[bytes, bytes]]:
    raw_headers = cast(list[tuple[bytes, bytes]], scope.get("headers", []))
    return [*raw_headers, (b"authorization", f"Bearer {token}".encode())]


def _select_bearer(id_token: str, access_token: str) -> str | None:
    if access_token and is_jwt_format(access_token):
        return access_token
    if id_token and is_jwt_format(id_token):
        return id_token
    return None

"""OIDC discovery, JWKS fetching, and JWT validation."""

from __future__ import annotations

import asyncio
import base64
import json
import time
from dataclasses import dataclass, field
from typing import Any, Self, cast
from urllib.parse import parse_qs, parse_qsl, unquote, urlparse

import httpx
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import padding
from cryptography.hazmat.primitives.asymmetric.rsa import RSAPublicKey, RSAPublicNumbers

from infra.logging import get_logger
from infra.oidc.access import (
    AccessDeniedError,
    AccessPolicy,
    ClaimRule,
    EmptyAccessRuleError,
)

__all__ = [
    "AccessDeniedError",
    "AccessPolicy",
    "ClaimRule",
    "Claims",
    "Discovery",
    "EmptyAccessRuleError",
    "OIDCProvider",
]

log = get_logger(__name__)

_CLOCK_SKEW_SECONDS = 60
# An unknown `kid` triggers a JWKS refetch. Without a floor between refetches, anyone can
# make the backend hammer the issuer by sending tokens with random key ids.
_JWKS_REFRESH_COOLDOWN_SECONDS = 10.0
_ALLOWED_TYPES = frozenset({"JWT", "at+jwt"})
_ALLOWED_TOKEN_USES = frozenset({"id", "access"})


@dataclass(slots=True)
class Discovery:
    issuer: str = ""
    authorization_endpoint: str = ""
    token_endpoint: str = ""
    userinfo_endpoint: str = ""
    jwks_uri: str = ""
    end_session_endpoint: str = ""


def _parse_groups(raw: object) -> list[str]:
    """Parse supported group forms and reject malformed authorization claims."""
    if raw is None:
        return []
    if isinstance(raw, list):
        if not all(isinstance(group, str) for group in raw):
            raise ValueError("invalid groups claim")
        return cast(list[str], raw)
    if isinstance(raw, str):
        return [part.strip() for part in raw.replace(",", " ").split() if part.strip()]
    raise ValueError("invalid groups claim")


def _parse_audience(raw: object) -> list[str]:
    """Return every aud value without discarding array entries."""
    if isinstance(raw, str):
        return [raw]
    if isinstance(raw, list) and all(isinstance(value, str) for value in raw):
        return cast(list[str], raw)
    raise ValueError("invalid audience claim")


def _normalize_issuer(issuer: str) -> str:
    return issuer.strip().rstrip("/")


def _decode_json_object(segment: str, label: str) -> dict[str, Any]:
    try:
        decoded: object = json.loads(_b64url_decode(segment))
    except Exception as exc:
        raise ValueError(f"invalid {label}: {exc}") from exc
    if not isinstance(decoded, dict) or not all(isinstance(key, str) for key in decoded):
        raise ValueError(f"invalid {label}: expected JSON object")
    return cast(dict[str, Any], decoded)


def _string_claim(data: dict[str, Any], name: str) -> str:
    raw: object = data.get(name, "")
    if not isinstance(raw, str):
        raise ValueError(f"invalid {name} claim")
    return raw


def _integer_claim(data: dict[str, Any], name: str, *, required: bool = False) -> int:
    raw: object = data.get(name)
    if raw is None and not required:
        return 0
    if isinstance(raw, bool) or not isinstance(raw, int):
        qualifier = "missing" if raw is None else "invalid"
        raise ValueError(f"{qualifier} {name} claim")
    return raw


@dataclass(slots=True)
class Claims:
    iss: str = ""
    sub: str = ""
    aud: list[str] = field(default_factory=list)
    exp: int = 0
    nbf: int = 0
    iat: int = 0
    token_use: str = ""
    project_id: str = ""
    name: str = ""
    email: str = ""
    picture: str = ""
    groups: list[str] = field(default_factory=list)
    # Every claim of the token, for the DSN access rules (AccessPolicy).
    raw: dict[str, Any] = field(default_factory=dict)


def _b64url_decode(value: str) -> bytes:
    """Decode base64url with optional omitted padding."""
    padding_size = (-len(value)) % 4
    return base64.b64decode(value + "=" * padding_size, altchars=b"-_", validate=True)


def _parse_jwk_rsa_public_key(n_b64: str, e_b64: str) -> RSAPublicKey:
    n = int.from_bytes(_b64url_decode(n_b64), "big")
    e = int.from_bytes(_b64url_decode(e_b64), "big")
    return RSAPublicNumbers(e=e, n=n).public_key()


class OIDCProvider:
    """Manage OIDC discovery, JWKS caching, and strict JWT validation."""

    def __init__(
        self,
        client_id: str,
        client_secret: str,
        issuer: str,
        scopes: str,
        oidc_logout: bool = True,
        access: AccessPolicy | None = None,
    ) -> None:
        self.client_id = client_id
        self.client_secret = client_secret
        self.issuer = issuer
        self.scopes = scopes
        self.oidc_logout = oidc_logout
        # Claim rules from the DSN query (e.g. groups=labs%20admin); empty allows every valid token.
        self.access = access or AccessPolicy()

        self._discovery: Discovery | None = None
        self._keys: dict[str, RSAPublicKey] = {}
        self._lock = asyncio.Lock()
        self._refresh_task: asyncio.Task[None] | None = None
        self._last_refresh = float("-inf")
        self._http = httpx.AsyncClient(timeout=10.0)

    @classmethod
    def from_dsn(cls, dsn: str) -> Self:
        """Parse oidc://clientID:clientSecret@issuer_host[/path]?scope=...&<claim>=<v1 v2>.

        Any query parameter other than scope / oidc_logout is a claim access
        rule (see ``AccessPolicy``); an empty rule raises ``EmptyAccessRuleError``.
        """
        parsed = urlparse(dsn)
        client_id = parsed.username or ""
        client_secret = parsed.password or ""

        host = parsed.hostname or ""
        path = parsed.path or ""
        if parsed.port:
            issuer = f"https://{host}:{parsed.port}{path}"
        else:
            issuer = f"https://{host}{path}"

        query = parse_qs(parsed.query, keep_blank_values=True)
        scopes_raw = query.get("scope", ["openid profile email"])[0]
        scopes = unquote(scopes_raw)
        oidc_logout = query.get("oidc_logout", ["true"])[0] != "false"

        access = AccessPolicy.parse(parse_qsl(parsed.query, keep_blank_values=True))

        return cls(client_id, client_secret, issuer, scopes, oidc_logout, access)

    async def initialize(self) -> None:
        await self._fetch_discovery()
        await self._fetch_jwks()

    def get_discovery(self) -> Discovery:
        if self._discovery is None:
            raise RuntimeError("OIDC provider not initialized")
        return self._discovery

    async def _fetch_discovery(self) -> None:
        url = self.issuer.rstrip("/") + "/.well-known/openid-configuration"
        response = await self._http.get(url)
        response.raise_for_status()
        data = response.json()
        discovery = Discovery(
            issuer=data.get("issuer", ""),
            authorization_endpoint=data.get("authorization_endpoint", ""),
            token_endpoint=data.get("token_endpoint", ""),
            userinfo_endpoint=data.get("userinfo_endpoint", ""),
            jwks_uri=data.get("jwks_uri", ""),
            end_session_endpoint=data.get("end_session_endpoint", ""),
        )
        if not _normalize_issuer(discovery.issuer) or _normalize_issuer(discovery.issuer) != _normalize_issuer(
            self.issuer
        ):
            raise ValueError(f"issuer mismatch: configured {self.issuer!r}, discovered {discovery.issuer!r}")
        self._discovery = discovery
        log.info("oidc.discovery_fetched", issuer=discovery.issuer)

    async def _fetch_jwks(self) -> None:
        if self._discovery is None:
            raise RuntimeError("OIDC provider not initialized")
        response = await self._http.get(self._discovery.jwks_uri)
        response.raise_for_status()
        data = response.json()

        keys: dict[str, RSAPublicKey] = {}
        for key_data in data.get("keys", []):
            if key_data.get("kty") != "RSA" or not key_data.get("kid"):
                continue
            try:
                keys[key_data["kid"]] = _parse_jwk_rsa_public_key(key_data["n"], key_data["e"])
            except Exception as exc:
                log.warning("oidc.jwks_parse_failed", kid=key_data.get("kid"), error=str(exc))

        async with self._lock:
            self._keys = keys
        log.info("oidc.jwks_fetched", key_count=len(keys))

    async def validate_token(self, token_str: str) -> Claims:
        """Validate an RS256 JWT and return claims; raise ValueError on rejection."""
        parts = token_str.split(".")
        if len(parts) != 3:
            raise ValueError("invalid jwt format")

        header = _decode_json_object(parts[0], "jwt header")
        algorithm: object = header.get("alg")
        if algorithm != "RS256":
            raise ValueError(f"unsupported alg: {algorithm}")

        kid: object = header.get("kid")
        if not isinstance(kid, str) or not kid:
            raise ValueError("missing key id")

        token_type: object = header.get("typ")
        if token_type is not None and (not isinstance(token_type, str) or token_type not in _ALLOWED_TYPES):
            raise ValueError(f"unsupported typ: {token_type}")

        async with self._lock:
            key = self._keys.get(kid)

        if key is None:
            async with self._lock:
                if self._refresh_task is None or self._refresh_task.done():
                    if time.monotonic() - self._last_refresh < _JWKS_REFRESH_COOLDOWN_SECONDS:
                        raise ValueError(f"unknown key id: {kid}")
                    self._last_refresh = time.monotonic()
                    self._refresh_task = asyncio.ensure_future(self._fetch_jwks())
                refresh_task = self._refresh_task

            try:
                await refresh_task
            except Exception as exc:
                raise ValueError(f"refresh jwks: {exc}") from exc

            async with self._lock:
                key = self._keys.get(kid)
            if key is None:
                raise ValueError(f"unknown key id: {kid}")

        signing_input = f"{parts[0]}.{parts[1]}".encode()
        try:
            signature = _b64url_decode(parts[2])
            key.verify(signature, signing_input, padding.PKCS1v15(), hashes.SHA256())
        except Exception as exc:
            raise ValueError(f"invalid signature: {exc}") from exc

        claims_data = _decode_json_object(parts[1], "jwt claims")
        issuer = _string_claim(claims_data, "iss")
        audience = _parse_audience(claims_data.get("aud"))
        expires_at = _integer_claim(claims_data, "exp", required=True)
        not_before = _integer_claim(claims_data, "nbf")
        issued_at = _integer_claim(claims_data, "iat")
        token_use = _string_claim(claims_data, "token_use")

        discovery = self.get_discovery()
        now = time.time()
        if now >= expires_at:
            raise ValueError("token expired")
        if not _normalize_issuer(issuer) or _normalize_issuer(issuer) != _normalize_issuer(discovery.issuer):
            raise ValueError(f"issuer mismatch: got {issuer!r}")
        if not self.client_id or self.client_id not in audience:
            raise ValueError(f"audience mismatch: expected {self.client_id!r}")
        if not_before and not_before > now + _CLOCK_SKEW_SECONDS:
            raise ValueError("token not yet valid")
        if issued_at and issued_at > now + _CLOCK_SKEW_SECONDS:
            raise ValueError("token issued in the future")
        if token_use and token_use not in _ALLOWED_TOKEN_USES:
            raise ValueError(f"invalid token_use: {token_use}")

        return Claims(
            iss=issuer,
            sub=_string_claim(claims_data, "sub"),
            aud=audience,
            exp=expires_at,
            nbf=not_before,
            iat=issued_at,
            token_use=token_use,
            project_id=_string_claim(claims_data, "project_id"),
            name=_string_claim(claims_data, "name"),
            email=_string_claim(claims_data, "email"),
            picture=_string_claim(claims_data, "picture"),
            groups=_parse_groups(claims_data.get("groups")),
            raw=claims_data,
        )

    def authorize(self, claims: Claims) -> None:
        """Check validated claims against the DSN access rules; raise ``AccessDeniedError``.

        Separate from ``validate_token`` so callers can tell 401 (bad token)
        from 403 (valid token, not allowed), and so the cookie refresh path,
        which only cares about validity, is unaffected.
        """
        self.access.allow(claims.raw)

    async def close(self) -> None:
        await self._http.aclose()

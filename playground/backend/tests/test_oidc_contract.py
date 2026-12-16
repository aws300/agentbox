from __future__ import annotations

import asyncio
import base64
import json
import time
from pathlib import Path
from typing import Any, cast

import pytest
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import padding, rsa

from infra.oidc import Discovery, OIDCProvider

_CONTRACT_PATH = Path(__file__).parents[2] / "contracts" / "oidc-jwt-validation-cases.json"


def _encode_json(value: object) -> str:
    encoded = json.dumps(value, separators=(",", ":")).encode()
    return base64.urlsafe_b64encode(encoded).rstrip(b"=").decode()


def _sign_token(
    private_key: rsa.RSAPrivateKey,
    header: dict[str, str],
    claims: dict[str, object],
) -> str:
    signing_input = f"{_encode_json(header)}.{_encode_json(claims)}"
    signature = private_key.sign(signing_input.encode(), padding.PKCS1v15(), hashes.SHA256())
    return f"{signing_input}.{base64.urlsafe_b64encode(signature).rstrip(b'=').decode()}"


async def _run_contract() -> None:
    contract = cast(dict[str, Any], json.loads(_CONTRACT_PATH.read_text()))
    issuer = cast(str, contract["issuer"])
    client_id = cast(str, contract["client_id"])
    private_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    kid = "shared-contract-key"

    provider = OIDCProvider(client_id, "", issuer, "openid")
    provider._discovery = Discovery(issuer=issuer)
    provider._keys = {kid: private_key.public_key()}

    try:
        for raw_case in cast(list[dict[str, Any]], contract["cases"]):
            now = int(time.time())
            header = {"alg": "RS256", "kid": kid, **cast(dict[str, str], raw_case["header"])}
            definition = cast(dict[str, Any], raw_case["claims"])
            claims: dict[str, object] = {
                "iss": cast(str, definition["issuer"]),
                "sub": "shared-contract-user",
                "aud": definition["audience"],
                "exp": now + cast(int, definition["expires_in_seconds"]),
                "iat": now + cast(int, definition["issued_at_offset_seconds"]),
            }
            if "not_before_offset_seconds" in definition:
                claims["nbf"] = now + cast(int, definition["not_before_offset_seconds"])
            if "token_use" in definition:
                claims["token_use"] = cast(str, definition["token_use"])
            if "groups" in definition:
                claims["groups"] = definition["groups"]

            token = _sign_token(private_key, header, claims)
            if raw_case["valid"]:
                result = await provider.validate_token(token)
                assert client_id in result.aud, raw_case["name"]
            else:
                with pytest.raises(ValueError, match=cast(str, raw_case["error_contains"])):
                    await provider.validate_token(token)
    finally:
        await provider.close()


def test_validate_token_shared_contract() -> None:
    asyncio.run(_run_contract())

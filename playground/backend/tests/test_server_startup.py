from __future__ import annotations

import asyncio
from unittest.mock import AsyncMock, patch

import pytest

from app.server.main import _initialize_oidc_provider
from infra.oidc import OIDCProvider


def test_empty_auth_dsn_enables_guest_mode() -> None:
    with patch.object(OIDCProvider, "from_dsn") as from_dsn:
        assert asyncio.run(_initialize_oidc_provider("")) is None
    from_dsn.assert_not_called()


def test_configured_auth_initialization_failure_closes_and_reraises() -> None:
    provider = OIDCProvider("client", "secret", "https://issuer.example.com", "openid")
    provider.initialize = AsyncMock(side_effect=RuntimeError("discovery unavailable"))
    provider.close = AsyncMock()

    with (
        patch.object(OIDCProvider, "from_dsn", return_value=provider),
        pytest.raises(RuntimeError, match="discovery unavailable"),
    ):
        asyncio.run(_initialize_oidc_provider("oidc://client:secret@issuer.example.com"))

    provider.close.assert_awaited_once_with()

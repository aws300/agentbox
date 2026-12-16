"""Where the shared contract files are, and the optional real engines to run them against."""

from __future__ import annotations

import json
import os
from pathlib import Path
from typing import Any

CONTRACTS = Path(__file__).parents[2] / "contracts"

# Throwaway instances; the PostgreSQL and Redis cases are skipped without them.
POSTGRES_URI = os.environ.get("TEST_POSTGRES_URI", "")
REDIS_URI = os.environ.get("TEST_REDIS_URI", "")


def load(name: str) -> dict[str, Any]:
    loaded: dict[str, Any] = json.loads((CONTRACTS / name).read_text(encoding="utf-8"))
    return loaded


def by_name(case: dict[str, Any]) -> str:
    name: str = case["name"]
    return name

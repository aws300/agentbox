"""Claim access rules from the auth DSN query (Go ``oidc.AccessPolicy``).

Shared contract: ``contracts/oidc-access-rule-cases.json``.

    &groups=labs%20admin                    groups contains labs OR admin
    &data.email=i%40example.com             {"data":{"email":...}} is i@example.com
    &groups=labs%20admin&sub=uid1%20uid2    groups contains labs or admin AND sub is uid1 or uid2

Every query parameter other than ``scope`` / ``oidc_logout`` is a rule. Values
of one parameter are alternatives (OR; split on spaces and commas; repeated
parameters add alternatives); different parameters must all match (AND). No
rules: every valid token is allowed. No claim name is special: a rule reads
exactly the claim path it names (``groups`` does not read ``group``).
"""

from __future__ import annotations

import re
from dataclasses import dataclass, field
from typing import Any, cast

_PROVIDER_OPTIONS = frozenset({"scope", "oidc_logout"})
_SEPARATORS = re.compile(r"[, ]")


class EmptyAccessRuleError(ValueError):
    """A rule with no name or no values (``groups=``): fatal at startup."""


class AccessDeniedError(Exception):
    """A valid token that does not satisfy the rules (403, never 401).

    Deliberately not a ``ValueError``: callers map ``ValueError`` from
    ``validate_token`` to UNAUTHENTICATED.
    """


@dataclass(frozen=True, slots=True)
class ClaimRule:
    path: str
    values: tuple[str, ...]


@dataclass(frozen=True, slots=True)
class AccessPolicy:
    rules: tuple[ClaimRule, ...] = field(default_factory=tuple)

    @classmethod
    def parse(cls, pairs: list[tuple[str, str]]) -> AccessPolicy:
        """Build the policy from form-decoded query pairs (``parse_qsl(..., keep_blank_values=True)``)."""
        merged: dict[str, list[str]] = {}
        for key, raw in pairs:
            if key in _PROVIDER_OPTIONS:
                continue
            values = merged.setdefault(key, [])
            for value in _split_values(raw):
                if value not in values:
                    values.append(value)
        rules: list[ClaimRule] = []
        for path in sorted(merged):
            values = merged[path]
            if not path.strip() or not values:
                raise EmptyAccessRuleError(f"auth uri: access rule has no values: {path!r}")
            rules.append(ClaimRule(path, tuple(values)))
        return cls(tuple(rules))

    def allow(self, raw: dict[str, Any]) -> None:
        """Return when the raw claims satisfy every rule; raise ``AccessDeniedError`` otherwise."""
        for rule in self.rules:
            actual = claim_values(_lookup_claim(raw, rule.path))
            if not any(want in actual for want in rule.values):
                raise AccessDeniedError(
                    f"access denied: claim {rule.path!r} must contain one of [{' '.join(rule.values)}]"
                )


def _split_values(raw: str) -> list[str]:
    return [part for part in _SEPARATORS.split(raw) if part]


def _lookup_claim(raw: dict[str, Any], path: str) -> object:
    """Exact top-level key first, otherwise dots descend into nested objects."""
    if path in raw:
        return raw[path]
    current: object = raw
    for part in path.split("."):
        if not isinstance(current, dict) or part not in current:
            return None
        current = cast(dict[str, Any], current)[part]
    return current


def claim_values(value: object) -> list[str]:
    """Strings split like DSN values; arrays flatten; numbers/booleans use their JSON text."""
    if isinstance(value, bool):  # before int: bool is an int subclass
        return ["true" if value else "false"]
    if isinstance(value, str):
        return _split_values(value)
    if isinstance(value, list):
        return [item for element in cast(list[object], value) for item in claim_values(element)]
    if isinstance(value, int | float):
        return [str(value)]
    return []

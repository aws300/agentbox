"""Server-side deadlines from ``apis.timeouts`` (contracts/rate-limiting.md, section 7).

    apis:
      timeouts:
        default: 10s
        rules:
          - {match: "/note.v1.NoteService/StartNoteExport", timeout: 30s}
          - {match: "/irsa.v1.IRSAService/*", timeout: none}

Only unary calls get a deadline; the interceptors of both transports ask ``timeout_for``.
"""

from __future__ import annotations

from collections.abc import Mapping
from dataclasses import dataclass
from typing import Any

from infra.shutdown import parse_go_duration


class TimeoutConfigError(ValueError):
    """``apis.timeouts`` cannot be used; the process must not start."""


def parse_timeout(value: object, where: str) -> float | None:
    """Seconds, or None for "no deadline" (``0``, ``none``, empty, absent)."""
    if value is None:
        return None
    if isinstance(value, bool) or not isinstance(value, str | int | float):
        raise TimeoutConfigError(f"apis.timeouts: {where}: {value!r} is not a duration")
    text = str(value).strip()
    if text.lower() in {"", "0", "none"}:
        return None
    seconds = parse_go_duration(text)
    if seconds is None:
        raise TimeoutConfigError(f"apis.timeouts: {where}: {text!r} is not a duration")
    if seconds < 0:
        raise TimeoutConfigError(f"apis.timeouts: {where}: {text!r} is negative")
    return seconds or None


def match_parts(match: object, where: str, error: type[ValueError]) -> tuple[str, str]:
    """``(exact, tree)`` of a rule's ``match``: one of them is empty.

    ``/pkg.Service/Method`` is exact; ``/pkg.Service/*`` is the tree below ``/pkg.Service/``.
    Shared with the rate-limit rules, which match the same way.
    """
    if not isinstance(match, str) or not match:
        raise error(f"{where} has no match")
    if match.endswith("*"):
        tree = match[:-1]
        if not tree.endswith("/"):
            raise error(f'{where}: match {match!r}: "*" must follow a "/" (for example /pkg.Service/*)')
        return "", tree
    return match, ""


def specificity(exact: str, tree: str, method: str) -> int:
    """How closely a rule matches ``method``; -1 when it does not. Exact beats any tree."""
    if exact:
        return 2 * len(exact) + 1 if exact == method else -1
    if len(method) > len(tree) and method.startswith(tree):
        return 2 * len(tree)
    return -1


@dataclass(frozen=True, slots=True)
class _Rule:
    exact: str
    tree: str
    seconds: float | None


@dataclass(frozen=True, slots=True)
class Timeouts:
    default: float | None = None
    rules: tuple[_Rule, ...] = ()

    @classmethod
    def parse(cls, raw: object) -> Timeouts:
        """Build from the YAML value of ``apis.timeouts``; raises TimeoutConfigError."""
        if raw is None:
            return cls()
        if not isinstance(raw, Mapping):
            raise TimeoutConfigError("apis.timeouts must be a mapping")
        config: Mapping[str, Any] = raw
        rules: list[_Rule] = []
        raw_rules = config.get("rules") or []
        if not isinstance(raw_rules, list):
            raise TimeoutConfigError("apis.timeouts: rules must be a list")
        for index, rule in enumerate(raw_rules):
            where = f"rules[{index}]"
            if not isinstance(rule, Mapping):
                raise TimeoutConfigError(f"apis.timeouts: {where} must be a mapping")
            exact, tree = match_parts(rule.get("match"), f"apis.timeouts: {where}", TimeoutConfigError)
            rules.append(_Rule(exact, tree, parse_timeout(rule.get("timeout"), where)))
        return cls(default=parse_timeout(config.get("default"), "default"), rules=tuple(rules))

    def timeout_for(self, method: str) -> float | None:
        """The deadline of a unary call of ``method`` in seconds; None means none."""
        best, best_score = self.default, -1
        for rule in self.rules:
            score = specificity(rule.exact, rule.tree, method)
            if score > best_score:
                best, best_score = rule.seconds, score
        return best

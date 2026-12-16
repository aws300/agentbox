"""Stable console entry point for the dual-protocol backend."""

from app.server.lifecycle import initialize_oidc_provider as _initialize_oidc_provider
from app.server.lifecycle import run

__all__ = ["_initialize_oidc_provider", "run"]

if __name__ == "__main__":
    run()

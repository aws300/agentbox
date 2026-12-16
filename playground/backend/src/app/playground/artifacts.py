"""Files the agent showed to the user: renders, charts, screenshots.

Kept in process memory, per user, with a size cap and a time to live. That is enough for a
demonstration and means the playground runs as ONE replica: another replica would not have
the artifact. A product would put the bytes into object storage under the same owner key.
"""

from __future__ import annotations

import mimetypes
import posixpath
import secrets
import time
from collections.abc import Callable
from dataclasses import dataclass, field

_SIGNATURES = (
    (b"\x89PNG\r\n\x1a\n", "image/png"),
    (b"\xff\xd8\xff", "image/jpeg"),
    (b"GIF8", "image/gif"),
    (b"%PDF-", "application/pdf"),
)
# Shown inline by the page. SVG is left out on purpose: it is a document that can carry
# script, and what comes out of a box is untrusted.
INLINE_MEDIA_TYPES = frozenset({"image/png", "image/jpeg", "image/gif", "image/webp"})


class ArtifactTooLargeError(ValueError):
    """The file is larger than one artifact may be."""


@dataclass(frozen=True, slots=True)
class Artifact:
    artifact_id: str
    owner: str
    conversation_id: str
    name: str
    media_type: str
    data: bytes = field(repr=False)
    created: float = 0.0


def media_type_of(name: str, data: bytes) -> str:
    """By content for the types the page shows inline, else by file name."""
    for signature, media_type in _SIGNATURES:
        if data.startswith(signature):
            return media_type
    if data[:4] == b"RIFF" and data[8:12] == b"WEBP":
        return "image/webp"
    guessed, _ = mimetypes.guess_type(name)
    if guessed in INLINE_MEDIA_TYPES or guessed is None or guessed == "image/svg+xml":
        # The name claims an image the content is not, or says nothing useful.
        return "application/octet-stream"
    return guessed


class ArtifactStore:
    """Artifacts by id, readable by their owner only."""

    def __init__(
        self,
        *,
        max_bytes: int,
        max_bytes_per_owner: int,
        ttl_seconds: float,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self._max_bytes = max_bytes
        self._max_bytes_per_owner = max_bytes_per_owner
        self._ttl = ttl_seconds
        self._clock = clock
        self._artifacts: dict[str, Artifact] = {}

    @property
    def max_bytes(self) -> int:
        return self._max_bytes

    def add(self, owner: str, conversation_id: str, name: str, data: bytes) -> Artifact:
        """Store a file for ``owner``; the oldest of the same owner make room for it."""
        if len(data) > self._max_bytes:
            raise ArtifactTooLargeError(f"{len(data)} bytes is more than the {self._max_bytes} an artifact may have")
        self._expire()
        mine = sorted((a for a in self._artifacts.values() if a.owner == owner), key=lambda a: a.created)
        used = sum(len(a.data) for a in mine)
        while mine and used + len(data) > self._max_bytes_per_owner:
            oldest = mine.pop(0)
            used -= len(oldest.data)
            del self._artifacts[oldest.artifact_id]
        artifact = Artifact(
            artifact_id=secrets.token_urlsafe(16),
            owner=owner,
            conversation_id=conversation_id,
            name=posixpath.basename(name.replace("\\", "/")) or "file",
            media_type=media_type_of(name, data),
            data=data,
            created=self._clock(),
        )
        self._artifacts[artifact.artifact_id] = artifact
        return artifact

    def get(self, owner: str, artifact_id: str) -> Artifact | None:
        """The artifact, or None when there is none with that id FOR THIS OWNER."""
        self._expire()
        artifact = self._artifacts.get(artifact_id)
        if artifact is None or artifact.owner != owner:
            return None
        return artifact

    def _expire(self) -> None:
        deadline = self._clock() - self._ttl
        for artifact_id in [key for key, a in self._artifacts.items() if a.created < deadline]:
            del self._artifacts[artifact_id]

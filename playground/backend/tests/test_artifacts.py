"""Artifacts: owned by a user, capped, and gone after a while."""

from __future__ import annotations

import pytest

from app.playground.artifacts import ArtifactStore, ArtifactTooLargeError, media_type_of

PNG = b"\x89PNG\r\n\x1a\n" + b"\x00" * 32


class Clock:
    def __init__(self) -> None:
        self.now = 1000.0

    def __call__(self) -> float:
        return self.now


def _store(clock: Clock | None = None) -> ArtifactStore:
    return ArtifactStore(max_bytes=100, max_bytes_per_owner=250, ttl_seconds=60, clock=clock or Clock())


def test_an_artifact_is_readable_by_its_owner_only() -> None:
    store = _store()
    artifact = store.add("alice", "c1", "out/render.png", PNG)
    assert store.get("alice", artifact.artifact_id) is artifact
    # Another user asking for the same id gets what a missing id gets.
    assert store.get("bob", artifact.artifact_id) is None
    assert store.get("alice", "no-such-id") is None
    assert (artifact.name, artifact.media_type) == ("render.png", "image/png")
    assert len(artifact.artifact_id) >= 16


def test_a_file_over_the_cap_is_refused() -> None:
    with pytest.raises(ArtifactTooLargeError):
        _store().add("alice", "c1", "big.bin", b"x" * 101)


def test_the_oldest_artifacts_of_the_same_owner_make_room() -> None:
    clock = Clock()
    store = _store(clock)
    ids = []
    for index in range(3):
        clock.now += 1
        ids.append(store.add("alice", "c1", f"{index}.bin", b"x" * 100).artifact_id)
    other = store.add("bob", "c9", "b.bin", b"y" * 100).artifact_id
    # 300 bytes of alice's do not fit into 250: her oldest went, bob's was not touched.
    assert [store.get("alice", artifact_id) is not None for artifact_id in ids] == [False, True, True]
    assert store.get("bob", other) is not None


def test_artifacts_expire() -> None:
    clock = Clock()
    store = _store(clock)
    artifact = store.add("alice", "c1", "a.txt", b"hello")
    clock.now += 61
    assert store.get("alice", artifact.artifact_id) is None


@pytest.mark.parametrize(
    ("name", "data", "media_type"),
    [
        ("render.png", PNG, "image/png"),
        ("misnamed.txt", PNG, "image/png"),
        ("photo.jpg", b"\xff\xd8\xff\xe0rest", "image/jpeg"),
        ("report.csv", b"a,b\n1,2\n", "text/csv"),
        # A name that claims an image the content is not, and SVG (a document with script).
        ("fake.png", b"<html>", "application/octet-stream"),
        ("drawing.svg", b"<svg onload='x'/>", "application/octet-stream"),
        ("noext", b"\x00\x01", "application/octet-stream"),
    ],
)
def test_media_type_follows_the_content_for_what_is_shown_inline(name: str, data: bytes, media_type: str) -> None:
    assert media_type_of(name, data) == media_type

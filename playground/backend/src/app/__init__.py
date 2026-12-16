"""app — the backend application package."""

import sys
from pathlib import Path

# Generated protobuf modules import each other by proto package path (`from note.v1 import
# note_pb2`, `from buf.validate import validate_pb2`), so the directory they are generated
# into has to be an import root. Doing it once here means a new proto package needs no
# hand-written bridge package, and a missing stub is an ImportError at startup.
_GENERATED = str(Path(__file__).parent / "generated")
if _GENERATED not in sys.path:
    sys.path.append(_GENERATED)

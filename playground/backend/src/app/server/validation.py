"""Request validation from the rules declared in the .proto files (protovalidate)."""

from __future__ import annotations

import protovalidate
from connectrpc.code import Code
from connectrpc.errors import ConnectError
from google.protobuf.message import Message

# One instance: it caches the compiled rules of every message type it has seen.
_validator = protovalidate.Validator()


def validate_request(request: Message) -> None:
    """Raise INVALID_ARGUMENT, with the violations as an error detail, for an invalid request.

    Called by the Connect and the gRPC interceptor, so a handler never sees a message that
    breaks its schema. A message type without rules passes.
    """
    try:
        _validator.validate(request)
    except protovalidate.ValidationError as exc:
        raise ConnectError(Code.INVALID_ARGUMENT, str(exc), details=[exc.to_proto()]) from exc

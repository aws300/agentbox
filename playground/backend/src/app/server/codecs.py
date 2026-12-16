"""connectrpc codecs for google.protobuf messages.

connectrpc's built-in codecs serialize ``protobuf-py`` messages (``to_binary`` / ``to_json``),
the runtime its own code generator targets. This backend's messages are ``google.protobuf``
ones, because grpcio's generated stubs and the rest of the gRPC ecosystem use that runtime,
and one process should not carry two message classes per proto message. These two small
codecs are the whole bridge; they are passed to the Connect application in connect_app.py.
"""

from __future__ import annotations

from typing import Any

from google.protobuf import json_format
from google.protobuf.message import Message


class GoogleProtoBinaryCodec:
    """Connect "proto" codec backed by google.protobuf binary (de)serialization."""

    def name(self) -> str:
        return "proto"

    def encode(self, message: Message) -> bytes:
        data: bytes = message.SerializeToString()
        return data

    def decode(self, data: bytes | bytearray, message_class: type[Message]) -> Message:
        msg = message_class()
        msg.ParseFromString(bytes(data))
        return msg


class GoogleProtoJSONCodec:
    """Connect "json" codec backed by google.protobuf json_format."""

    def name(self) -> str:
        return "json"

    def encode(self, message: Message) -> bytes:
        # One line, not the indented default: a stream sends one of these per event.
        text: str = json_format.MessageToJson(message, indent=None)
        return text.encode()

    def decode(self, data: bytes | bytearray, message_class: type[Message]) -> Message:
        text = bytes(data).decode() or "{}"
        # Unknown members are ignored, as connect-go and connect-rust do: a client built
        # against a newer proto must not get INVALID_ARGUMENT from an older server.
        parsed: Message = json_format.Parse(text, message_class(), ignore_unknown_fields=True)
        return parsed


def default_codecs() -> list[Any]:
    """Codec set for ConnectASGIApplication: proto (binary) + json."""
    return [GoogleProtoBinaryCodec(), GoogleProtoJSONCodec()]

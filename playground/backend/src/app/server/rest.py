"""REST from the ``google.api.http`` annotations (contracts/rest.md), inside this process.

A REST call **is** the RPC. The router turns it into a Connect call of the same method and
hands it to the Connect application, so admission (rate limits, authentication),
validation, the deadline, metrics and the handler are the ones every other protocol uses;
then it renders the answer as JSON. Nothing here knows a service: the route table is read
from the descriptors, so a new annotated RPC gets its route without REST-specific code.

    GET /v1/notes/{id}            -> POST /note.v1.NoteService/GetNote     (application/proto)
    GET /v1/notes:watch           -> POST /note.v1.NoteService/WatchNotes  (application/connect+proto)
                                     and each envelope becomes one NDJSON line

The router is also where every other path of the HTTP port ends: an RPC path goes to the
Connect application unchanged, anything else is answered 404 (or 501 for a REST path
called with a method it is not bound to) after admission.
"""

from __future__ import annotations

import asyncio
import base64
import contextlib
import json
import re
from collections.abc import Iterable, Mapping, Sequence
from dataclasses import dataclass
from typing import Any
from urllib.parse import parse_qsl

from connectrpc.code import Code
from connectrpc.errors import ConnectError
from google.api import annotations_pb2, http_pb2
from google.protobuf import descriptor_pool, json_format
from google.protobuf.descriptor import Descriptor, FieldDescriptor
from google.protobuf.message import Message
from google.protobuf.message_factory import GetMessageClass

from app.server.admission import Admission, LimitedError, hand_off_admitted
from app.server.auth_interceptors import CONNECT_HTTP_STATUS
from app.server.rpc import GRPC_STATUS, Rpc, grpc_status
from app.server.types import ASGIApp, ASGIReceive, ASGISend

# Key under which the resolved route of a request is kept in its ASGI scope; the access
# log reads the RPC's full method from it.
ROUTE_KEY = "app.route"

_MAX_BODY_BYTES = 4 * 1024 * 1024
_VARIABLE = re.compile(r"\{([A-Za-z0-9_.]+)(?:=\*)?\}")
_INTEGER = re.compile(r"-?[0-9]+")
_CODES = {code.value: code for code in Code}
# Headers of the inner Connect response that describe its encoding, not the call.
_DROPPED_RESPONSE_HEADERS = frozenset(
    {b"content-type", b"content-length", b"content-encoding", b"connect-content-encoding", b"vary"}
)
# Request headers that belong to the transport of the REST request, or would change how
# the inner Connect call is read.
_DROPPED_REQUEST_HEADERS = frozenset(
    {
        b"content-type",
        b"content-length",
        b"content-encoding",
        b"accept-encoding",
        b"transfer-encoding",
        b"connect-protocol-version",
        b"connect-timeout-ms",
        b"connect-content-encoding",
        b"connect-accept-encoding",
    }
)
_INTEGER_TYPES = frozenset(
    {
        FieldDescriptor.TYPE_INT32,
        FieldDescriptor.TYPE_INT64,
        FieldDescriptor.TYPE_UINT32,
        FieldDescriptor.TYPE_UINT64,
        FieldDescriptor.TYPE_SINT32,
        FieldDescriptor.TYPE_SINT64,
        FieldDescriptor.TYPE_FIXED32,
        FieldDescriptor.TYPE_FIXED64,
        FieldDescriptor.TYPE_SFIXED32,
        FieldDescriptor.TYPE_SFIXED64,
    }
)


class _BadRequest(Exception):
    """The REST request cannot be turned into the RPC's request message."""


# ── Route table ───────────────────────────────────────────────────────────────


@dataclass(frozen=True, slots=True)
class _Segment:
    literal: str = ""
    # Dotted field path of a ``{variable}``; empty for a literal segment.
    variable: str = ""
    # ``:verb`` suffix of the template's last segment, with its colon.
    verb: str = ""


@dataclass(frozen=True, slots=True)
class Route:
    http_method: str
    segments: tuple[_Segment, ...]
    # "" (no body), "*" (the whole request) or the name of the request field the body is.
    body: str
    rpc: Rpc
    request_type: Descriptor

    def match(self, parts: Sequence[str]) -> dict[str, str] | None:
        """The path variables when ``parts`` (the decoded path segments) match the template."""
        if len(parts) != len(self.segments):
            return None
        variables: dict[str, str] = {}
        for segment, part in zip(self.segments, parts, strict=True):
            if segment.verb:
                if not part.endswith(segment.verb):
                    return None
                part = part[: -len(segment.verb)]
            if segment.variable:
                if not part:
                    return None
                variables[segment.variable] = part
            elif part != segment.literal:
                return None
        return variables


def _parse_template(template: str, where: str) -> tuple[_Segment, ...]:
    if not template.startswith("/"):
        raise NotImplementedError(f"{where}: path template {template!r} must start with '/'")
    segments: list[_Segment] = []
    parts = template[1:].split("/")
    for index, part in enumerate(parts):
        verb = ""
        if index == len(parts) - 1 and ":" in part:
            part, _, suffix = part.partition(":")
            verb = f":{suffix}"
        if variable := _VARIABLE.fullmatch(part):
            segments.append(_Segment(variable=variable.group(1), verb=verb))
        elif "{" in part or "*" in part:
            # Multi-segment variables ({name=projects/*}) and wildcards are not part of
            # the contract; refusing at startup beats routing them wrongly.
            raise NotImplementedError(f"{where}: path template {template!r} uses a pattern that is not supported")
        else:
            segments.append(_Segment(literal=part, verb=verb))
    return tuple(segments)


def build_routes(rpcs: Iterable[Rpc]) -> list[Route]:
    """One route per ``google.api.http`` binding of the registered RPCs."""
    routes: list[Route] = []
    for rpc in rpcs:
        descriptor = rpc.descriptor
        if descriptor is None or not descriptor.GetOptions().HasExtension(annotations_pb2.http):
            continue
        if rpc.bidi_streaming:
            raise NotImplementedError(f"{descriptor.full_name}: only unary and server-streaming RPCs can have a route")
        rule: http_pb2.HttpRule = descriptor.GetOptions().Extensions[annotations_pb2.http]
        for binding in (rule, *rule.additional_bindings):
            kind = binding.WhichOneof("pattern")
            if kind is None:
                continue
            if kind == "custom":
                http_method, template = binding.custom.kind.upper(), binding.custom.path
            else:
                http_method, template = kind.upper(), getattr(binding, kind)
            if binding.body not in ("", "*") and binding.body not in descriptor.input_type.fields_by_name:
                raise NotImplementedError(f"{descriptor.full_name}: body {binding.body!r} is not a request field")
            routes.append(
                Route(
                    http_method,
                    _parse_template(template, descriptor.full_name),
                    binding.body,
                    rpc,
                    descriptor.input_type,
                )
            )
    # A template with a verb is the more specific one: /v1/noteExports/{id}:watch must win
    # over /v1/noteExports/{id} for the path /v1/noteExports/abc:watch.
    routes.sort(key=lambda route: not route.segments[-1].verb)
    return routes


@dataclass(frozen=True, slots=True)
class Resolved:
    """What a request of the HTTP port is."""

    # The identity rate limits, deadlines and the access log use: the RPC's full method,
    # or the URL path for a request that is no RPC.
    method: str
    route: Route | None = None
    variables: Mapping[str, str] | None = None
    # A REST path called with an HTTP method it is not bound to.
    wrong_method: bool = False
    # The path of a registered RPC: served by the Connect application as it is.
    rpc: bool = False


# ── Request building ──────────────────────────────────────────────────────────


def _field(descriptor: Descriptor, name: str) -> FieldDescriptor | None:
    """A field by its proto name or its JSON name."""
    return descriptor.fields_by_name.get(name) or descriptor.fields_by_camelcase_name.get(name)


def _resolve_path(descriptor: Descriptor, dotted: str) -> list[FieldDescriptor] | None:
    """The fields a dotted parameter name walks through; None when it names no field."""
    fields: list[FieldDescriptor] = []
    current: Descriptor | None = descriptor
    for name in dotted.split("."):
        if current is None:
            return None
        found = _field(current, name)
        if found is None:
            return None
        fields.append(found)
        current = found.message_type if found.type == FieldDescriptor.TYPE_MESSAGE and not found.is_repeated else None
    return fields


def _scalar(field: FieldDescriptor, text: str) -> Any:
    kind = field.type
    if kind == FieldDescriptor.TYPE_STRING:
        return text
    if kind in _INTEGER_TYPES:
        if _INTEGER.fullmatch(text) is None:
            raise _BadRequest(f"{field.name}: {text!r} is not an integer")
        return int(text)
    if kind == FieldDescriptor.TYPE_BOOL:
        if text not in ("true", "false"):
            raise _BadRequest(f"{field.name}: {text!r} is not a boolean")
        return text == "true"
    if kind in (FieldDescriptor.TYPE_DOUBLE, FieldDescriptor.TYPE_FLOAT):
        try:
            return float(text)
        except ValueError as exc:
            raise _BadRequest(f"{field.name}: {text!r} is not a number") from exc
    if kind == FieldDescriptor.TYPE_ENUM and field.enum_type is not None:
        value = field.enum_type.values_by_name.get(text)
        if value is not None:
            return value.number
        if _INTEGER.fullmatch(text) is None:
            raise _BadRequest(f"{field.name}: {text!r} is not a value of {field.enum_type.full_name}")
        return int(text)
    if kind == FieldDescriptor.TYPE_BYTES:
        try:
            return base64.urlsafe_b64decode(text + "=" * (-len(text) % 4))
        except ValueError as exc:
            raise _BadRequest(f"{field.name}: not base64") from exc
    raise _BadRequest(f"{field.name}: cannot be set from a parameter")


def _set(request: Message, fields: Sequence[FieldDescriptor], values: Sequence[str]) -> None:
    """Set the field at the end of ``fields`` from the text of a path variable or parameter."""
    target = request
    for parent in fields[:-1]:
        target = getattr(target, parent.name)
    leaf = fields[-1]
    try:
        if leaf.type == FieldDescriptor.TYPE_MESSAGE:
            if leaf.is_repeated or len(values) != 1:
                raise _BadRequest(f"{leaf.name}: cannot be set from a parameter")
            # Well-known types have a string form in proto3 JSON: a FieldMask is a
            # comma-separated list, a Timestamp is RFC 3339, a Duration is "3s".
            message = getattr(target, leaf.name)
            message.Clear()
            json_format.Parse(json.dumps(values[0]), message)
            message.SetInParent()
        elif leaf.is_repeated:
            repeated = getattr(target, leaf.name)
            del repeated[:]
            repeated.extend(_scalar(leaf, value) for value in values)
        else:
            if len(values) != 1:
                raise _BadRequest(f"{leaf.name} is given more than once")
            setattr(target, leaf.name, _scalar(leaf, values[0]))
    except (json_format.ParseError, ValueError, TypeError) as exc:
        raise _BadRequest(f"{leaf.name}: {exc}") from exc


def build_request(route: Route, variables: Mapping[str, str], query: Sequence[tuple[str, str]], body: bytes) -> Message:
    """Merge body, path variables and query parameters into the RPC's request message.

    In this order; a later step overwrites what an earlier one set (contracts/rest.md,
    section 3). Raises _BadRequest.
    """
    request: Message = route.rpc.info.input()
    descriptor = route.request_type
    body_members: list[str] | None = None

    # 1. The body.
    if route.body and body:
        try:
            parsed = json.loads(body)
        except (ValueError, RecursionError) as exc:
            raise _BadRequest("the request body is not valid JSON") from exc
        try:
            if route.body == "*":
                json_format.ParseDict(parsed, request, ignore_unknown_fields=True)
            else:
                field = descriptor.fields_by_name[route.body]
                json_format.ParseDict({field.json_name: parsed}, request, ignore_unknown_fields=True)
                if isinstance(parsed, dict) and field.message_type is not None:
                    # The members present in the body, by their proto field names: what
                    # a PATCH derives its update mask from.
                    body_members = [
                        member.name for key in parsed if (member := _field(field.message_type, key)) is not None
                    ]
        except (json_format.ParseError, ValueError, TypeError) as exc:
            raise _BadRequest(f"the request body does not match {descriptor.full_name}: {exc}") from exc
    elif route.body and route.body != "*":
        body_members = []

    # 2. Path variables: the path wins over what the body carried.
    bound: set[str] = set()
    for name, value in variables.items():
        fields = _resolve_path(descriptor, name)
        if fields is None:
            raise _BadRequest(f"path variable {name!r} names no field")
        _set(request, fields, [value])
        bound.add(".".join(field.name for field in fields))

    # 3. Query parameters set the remaining fields. With body "*" there are none.
    mask_given = False
    if route.body != "*":
        grouped: dict[str, tuple[list[FieldDescriptor], list[str]]] = {}
        for name, value in query:
            fields = _resolve_path(descriptor, name)
            if fields is None:
                continue  # names no field: ignored
            canonical = ".".join(field.name for field in fields)
            if canonical in bound or (route.body and (canonical + ".").startswith(route.body + ".")):
                continue  # already bound by the path or the body: ignored
            grouped.setdefault(canonical, (fields, []))[1].append(value)
        for canonical, (fields, values) in grouped.items():
            # The same field twice, also once under each of its two names, is an error
            # unless the field is repeated.
            _set(request, fields, values)
            mask_given = mask_given or canonical == "update_mask"

    # PATCH without an explicit mask: the mask is the set of members present in the body.
    mask = descriptor.fields_by_name.get("update_mask")
    if (
        route.http_method == "PATCH"
        and body_members is not None
        and not mask_given
        and mask is not None
        and mask.message_type is not None
        and mask.message_type.full_name == "google.protobuf.FieldMask"
    ):
        update_mask = getattr(request, "update_mask")  # noqa: B009 - the field is found by name on any request type
        del update_mask.paths[:]
        update_mask.paths.extend(body_members)
    return request


# ── Responses ─────────────────────────────────────────────────────────────────


def _json(value: object) -> bytes:
    return json.dumps(value, separators=(",", ":"), ensure_ascii=False).encode()


def _unpadded_base64(text: str) -> bytes:
    return base64.b64decode(text + "=" * (-len(text) % 4))


def _detail_json(type_name: str, value: bytes) -> dict[str, Any]:
    """A status detail as proto3 JSON plus "@type"."""
    type_url = f"type.googleapis.com/{type_name}"
    try:
        message = GetMessageClass(descriptor_pool.Default().FindMessageTypeByName(type_name))()
        message.ParseFromString(value)
        rendered: dict[str, Any] = json_format.MessageToDict(message)
    except Exception:
        # A detail of a type this process has no descriptor for: pass its bytes on.
        return {"@type": type_url, "value": base64.b64encode(value).decode()}
    return {"@type": type_url, **rendered}


def _details(error: ConnectError) -> list[dict[str, Any]]:
    return [_detail_json(detail.type_name, detail.message_bytes) for detail in error.details]


def rest_error_body(code: Code, message: str, details: Sequence[dict[str, Any]]) -> bytes:
    """``{"error", "error_code", "error_description"}`` and "details" when there are any.

    The three keys are snake_case: they are not a proto message.
    """
    body: dict[str, Any] = {
        "error": code.value,
        "error_code": GRPC_STATUS[code].value[0],
        "error_description": message,
    }
    if details:
        body["details"] = list(details)
    return _json(body)


def _stream_error_line(code: Code, message: str, details: Sequence[dict[str, Any]]) -> bytes:
    """The last line of a stream that fails after its first message."""
    error: dict[str, Any] = {"code": GRPC_STATUS[code].value[0], "message": message}
    if details:
        error["details"] = list(details)
    return _json({"error": error}) + b"\n"


def _parse_connect_error(payload: Mapping[str, Any]) -> tuple[Code, str, list[dict[str, Any]]]:
    """Code, message and REST-shaped details of a Connect error object."""
    code = _CODES.get(str(payload.get("code", "")), Code.UNKNOWN)
    details = [
        _detail_json(str(detail.get("type", "")), _unpadded_base64(str(detail.get("value", ""))))
        for detail in payload.get("details") or []
        if isinstance(detail, dict)
    ]
    return code, str(payload.get("message", "")), details


async def _respond(
    send: ASGISend, status: int, body: bytes, headers: Sequence[tuple[bytes, bytes]] = (), *, head: bool = False
) -> None:
    await send(
        {
            "type": "http.response.start",
            "status": status,
            "headers": [
                (b"content-type", b"application/json"),
                (b"content-length", str(len(body)).encode()),
                *headers,
            ],
        }
    )
    await send({"type": "http.response.body", "body": b"" if head else body})


def _retry_after(error: ConnectError) -> list[tuple[bytes, bytes]]:
    if isinstance(error, LimitedError):
        return [(b"retry-after", str(error.retry_after_seconds).encode())]
    return []


async def _read_body(receive: ASGIReceive) -> bytes:
    chunks: list[bytes] = []
    size = 0
    while True:
        message = await receive()
        if message["type"] != "http.request":
            raise ConnectError(Code.CANCELED, "client disconnected before the request was complete")
        chunk: bytes = message.get("body", b"")
        size += len(chunk)
        if size > _MAX_BODY_BYTES:
            raise ConnectError(Code.RESOURCE_EXHAUSTED, f"the request body is larger than {_MAX_BODY_BYTES} bytes")
        chunks.append(chunk)
        if not message.get("more_body", False):
            return b"".join(chunks)


def _header(scope: Mapping[str, Any], name: bytes) -> str:
    for key, value in scope.get("headers", []):
        if key.lower() == name:
            decoded: str = value.decode("latin-1")
            return decoded
    return ""


def _headers(scope: Mapping[str, Any], name: bytes) -> list[str]:
    return [value.decode("latin-1") for key, value in scope.get("headers", []) if key.lower() == name]


def peer_host(scope: Mapping[str, Any]) -> str:
    client = scope.get("client")
    return str(client[0]) if client else ""


class RestRouter:
    """Routes every request of the HTTP port: Connect RPC, REST route, or neither."""

    def __init__(self, connect_app: ASGIApp, rpcs: Sequence[Rpc], admission: Admission) -> None:
        self._connect_app = connect_app
        self._rpc_paths = frozenset(rpc.path for rpc in rpcs)
        self._routes = build_routes(rpcs)
        self._admission = admission

    @property
    def routes(self) -> Sequence[Route]:
        return self._routes

    def resolve(self, scope: dict[str, Any]) -> Resolved:
        """What the request is; computed once per request and kept in its scope."""
        resolved: Resolved | None = scope.get(ROUTE_KEY)
        if resolved is None:
            resolved = self._resolve(scope["method"], scope["path"])
            scope[ROUTE_KEY] = resolved
        return resolved

    def _resolve(self, http_method: str, path: str) -> Resolved:
        if path in self._rpc_paths:
            return Resolved(path, rpc=True)
        # HEAD is served as the GET it mirrors.
        wanted = "GET" if http_method == "HEAD" else http_method
        parts = path[1:].split("/") if path.startswith("/") else []
        wrong_method = False
        for route in self._routes:
            variables = route.match(parts)
            if variables is None:
                continue
            if route.http_method == wanted:
                return Resolved(route.rpc.path, route=route, variables=variables)
            wrong_method = True
        return Resolved(path, wrong_method=wrong_method)

    async def __call__(self, scope: dict[str, Any], receive: ASGIReceive, send: ASGISend) -> None:
        if scope["type"] != "http":
            await self._connect_app(scope, receive, send)
            return
        resolved = self.resolve(scope)
        if resolved.rpc:
            await self._connect_app(scope, receive, send)
        elif resolved.route is not None:
            await self._serve_route(resolved.route, resolved.variables or {}, scope, receive, send)
        else:
            await self._serve_unrouted(resolved, scope, send)

    # ── Neither an RPC nor a route ────────────────────────────────────────────

    async def _serve_unrouted(self, resolved: Resolved, scope: dict[str, Any], send: ASGISend) -> None:
        """404 or 501, after admission: an unrouted path answers 401 or 429 like any other."""
        if resolved.wrong_method:
            error = ConnectError(Code.UNIMPLEMENTED, "Method Not Allowed")
        else:
            error = ConnectError(Code.NOT_FOUND, "API NOT FOUND")
        try:
            await self._admission.admit(
                resolved.method, _header(scope, b"authorization"), peer_host(scope), _headers(scope, b"x-forwarded-for")
            )
        except ConnectError as rejected:
            error = rejected
        content_type = _header(scope, b"content-type")
        if content_type.startswith("application/grpc"):
            # A gRPC client reads the status from the trailers; an unknown method is
            # UNIMPLEMENTED, as on the gRPC port.
            if error.code is Code.NOT_FOUND:
                error = ConnectError(Code.UNIMPLEMENTED, f"unknown method {scope['path']}")
            await _respond_grpc(send, content_type, error)
            return
        await _respond(
            send,
            CONNECT_HTTP_STATUS[error.code],
            rest_error_body(error.code, error.message, _details(error)),
            _retry_after(error),
            head=scope["method"] == "HEAD",
        )

    # ── A REST route ──────────────────────────────────────────────────────────

    async def _serve_route(
        self, route: Route, variables: Mapping[str, str], scope: dict[str, Any], receive: ASGIReceive, send: ASGISend
    ) -> None:
        head = scope["method"] == "HEAD"
        try:
            # Admission comes first: an unauthenticated or limited request is answered
            # without its body or its parameters being looked at.
            await self._admission.admit(
                route.rpc.path, _header(scope, b"authorization"), peer_host(scope), _headers(scope, b"x-forwarded-for")
            )
            body = await _read_body(receive) if route.body else b""
            try:
                query = parse_qsl(scope.get("query_string", b"").decode("utf-8"), keep_blank_values=True)
                request = build_request(route, variables, query, body)
            except (_BadRequest, UnicodeDecodeError) as exc:
                raise ConnectError(Code.INVALID_ARGUMENT, str(exc)) from exc
        except ConnectError as error:
            await _respond(
                send,
                CONNECT_HTTP_STATUS[error.code],
                rest_error_body(error.code, error.message, _details(error)),
                _retry_after(error),
                head=head,
            )
            return

        payload = request.SerializeToString()
        streaming = route.rpc.server_streaming
        if streaming:
            payload = b"\x00" + len(payload).to_bytes(4, "big") + payload
        inner_scope = {
            **scope,
            "method": "POST",
            "path": route.rpc.path,
            "raw_path": route.rpc.path.encode(),
            "query_string": b"",
            "headers": [
                *(
                    (key, value)
                    for key, value in scope.get("headers", [])
                    if key.lower() not in _DROPPED_REQUEST_HEADERS
                ),
                (b"content-type", b"application/connect+proto" if streaming else b"application/proto"),
                (b"content-length", str(len(payload)).encode()),
            ],
        }
        # Set once the REST response is complete without the RPC having ended (HEAD on a
        # stream): the Connect call then sees its client go away.
        finished = asyncio.Event()
        delivered = False

        async def inner_receive() -> dict[str, Any]:
            nonlocal delivered
            if not delivered:
                delivered = True
                return {"type": "http.request", "body": payload, "more_body": False}
            # The request is complete; from here on only a disconnect matters. Body
            # chunks a route without a body was sent anyway are ignored.
            waiter = asyncio.ensure_future(finished.wait())
            try:
                while True:
                    receiving = asyncio.ensure_future(receive())
                    await asyncio.wait({receiving, waiter}, return_when=asyncio.FIRST_COMPLETED)
                    if not receiving.done():
                        receiving.cancel()
                        return {"type": "http.disconnect"}
                    message = receiving.result()
                    if message["type"] != "http.request":
                        return message
            finally:
                waiter.cancel()

        if streaming:
            relay: _UnaryRelay | _StreamRelay = _StreamRelay(send, route.rpc.info.output, head, finished)
        else:
            relay = _UnaryRelay(send, route.rpc.info.output, head)
        # The inner call's Gate takes this instead of admitting the request a second time.
        hand_off_admitted(True)
        try:
            await self._connect_app(inner_scope, inner_receive, relay)
        finally:
            hand_off_admitted(False)
            finished.set()
        await relay.finish()


async def _respond_grpc(send: ASGISend, content_type: str, error: ConnectError) -> None:
    """A gRPC response that carries only a status: for a path that is no RPC, or a refusal.

    gRPC reads the status from HTTP/2 trailers; gRPC-Web has no trailers and carries them
    as a last frame of the body, marked 0x80.
    """
    status: list[tuple[bytes, bytes]] = [
        (b"grpc-status", str(GRPC_STATUS[error.code].value[0]).encode()),
        (b"grpc-message", _percent_encode(error.message)),
    ]
    if error.details:
        status.append(
            (b"grpc-status-details-bin", base64.b64encode(grpc_status(error).SerializeToString()).rstrip(b"="))
        )
    headers = [(b"content-type", content_type.encode("latin-1")), *_retry_after(error)]
    if content_type.startswith("application/grpc-web"):
        block = b"".join(name + b": " + value + b"\r\n" for name, value in status)
        await send({"type": "http.response.start", "status": 200, "headers": headers})
        await send({"type": "http.response.body", "body": b"\x80" + len(block).to_bytes(4, "big") + block})
        return
    await send({"type": "http.response.start", "status": 200, "headers": headers, "trailers": True})
    await send({"type": "http.response.body", "body": b"", "more_body": False})
    await send({"type": "http.response.trailers", "headers": status, "more_trailers": False})


def _percent_encode(text: str) -> bytes:
    """``grpc-message`` encoding: printable ASCII except ``%`` as it is, the rest %XX."""
    return b"".join(
        bytes([byte]) if 0x20 <= byte <= 0x7E and byte != 0x25 else f"%{byte:02X}".encode() for byte in text.encode()
    )


def _passed_headers(message: Mapping[str, Any]) -> list[tuple[bytes, bytes]]:
    """Headers of the inner response that belong to the call (Retry-After, a handler's own)."""
    return [(key, value) for key, value in message.get("headers", []) if key.lower() not in _DROPPED_RESPONSE_HEADERS]


class _UnaryRelay:
    """Collects the Connect unary response and renders it as the REST response."""

    def __init__(self, send: ASGISend, output: type[Message], head: bool) -> None:
        self._send = send
        self._output = output
        self._head = head
        self._status = 0
        self._headers: list[tuple[bytes, bytes]] = []
        self._body = bytearray()

    async def __call__(self, message: dict[str, Any]) -> None:
        if message["type"] == "http.response.start":
            self._status = message["status"]
            self._headers = _passed_headers(message)
        elif message["type"] == "http.response.body":
            self._body += message.get("body", b"")

    async def finish(self) -> None:
        if self._status == 200:
            response = self._output()
            response.ParseFromString(bytes(self._body))
            body = json_format.MessageToJson(response, indent=None).encode()
            await _respond(self._send, 200, body, self._headers, head=self._head)
            return
        try:
            code, text, details = _parse_connect_error(json.loads(bytes(self._body)))
        except ValueError:
            code, text, details = Code.UNKNOWN, "the call failed without a status", []
        await _respond(
            self._send, CONNECT_HTTP_STATUS[code], rest_error_body(code, text, details), self._headers, head=self._head
        )


class _StreamRelay:
    """Turns the Connect stream into newline-delimited JSON, one line per message.

    A failure before the first message is an ordinary error response with its HTTP status;
    after it the status cannot change, so the stream ends with one last ``{"error": ...}``
    line.
    """

    def __init__(self, send: ASGISend, output: type[Message], head: bool, finished: asyncio.Event) -> None:
        self._send = send
        self._output = output
        self._head = head
        self._finished = finished
        self._headers: list[tuple[bytes, bytes]] = []
        self._buffer = bytearray()
        self._started = False
        self._ended = False

    async def _start(self) -> None:
        self._started = True
        await self._send(
            {
                "type": "http.response.start",
                "status": 200,
                "headers": [(b"content-type", b"application/json"), *self._headers],
            }
        )

    async def _end(self, last: bytes = b"") -> None:
        self._ended = True
        self._finished.set()
        await self._send({"type": "http.response.body", "body": last, "more_body": False})

    async def __call__(self, message: dict[str, Any]) -> None:
        if message["type"] == "http.response.start":
            self._headers = _passed_headers(message)
            return
        if message["type"] != "http.response.body" or self._ended:
            return
        self._buffer += message.get("body", b"")
        while len(self._buffer) >= 5 and not self._ended:
            size = int.from_bytes(self._buffer[1:5], "big")
            if len(self._buffer) < 5 + size:
                return
            flags, payload = self._buffer[0], bytes(self._buffer[5 : 5 + size])
            del self._buffer[: 5 + size]
            if flags & 0x02:
                await self._end_of_stream(payload)
            else:
                response = self._output()
                response.ParseFromString(payload)
                if not self._started:
                    await self._start()
                if self._head:
                    # Same status and headers as the GET, no body.
                    await self._end()
                    return
                line = b'{"result":' + json_format.MessageToJson(response, indent=None).encode() + b"}\n"
                await self._send({"type": "http.response.body", "body": line, "more_body": True})

    async def _end_of_stream(self, payload: bytes) -> None:
        try:
            end = json.loads(payload or b"{}")
        except ValueError:
            end = {}
        error = end.get("error") if isinstance(end, dict) else None
        if not isinstance(error, dict):
            if not self._started:
                await self._start()
            await self._end()
            return
        code, text, details = _parse_connect_error(error)
        if self._started:
            await self._end(_stream_error_line(code, text, details))
            return
        self._ended = True
        self._finished.set()
        await _respond(
            self._send, CONNECT_HTTP_STATUS[code], rest_error_body(code, text, details), self._headers, head=self._head
        )

    async def finish(self) -> None:
        if self._ended:
            return
        # The Connect call ended without an end-of-stream envelope (it was cut short).
        with contextlib.suppress(Exception):
            if not self._started:
                await self._start()
            await self._end()

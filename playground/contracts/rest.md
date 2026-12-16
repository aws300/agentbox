# REST

Normative for all three backends. Cases: `rest-cases.json` (not kept in this repository, see `README.md`).

Every RPC of `note.v1.NoteService` is also served as a REST route on the HTTP port, from
the `google.api.http` annotations in `protos/note/v1/note.proto`, **inside the backend
process** (not by a transcoder at the gateway). gRPC and Connect remain the primary
protocols; the browser client of this template uses Connect.

REST is always on; there is no configuration key for it.

## 1. Routes

| Method and path | RPC | Body |
|---|---|---|
| `POST /v1/notes` | `CreateNote` | the `note` field |
| `GET /v1/notes/{id}` | `GetNote` | none |
| `GET /v1/notes` | `ListNotes` | none |
| `PATCH /v1/notes/{note.id}` | `UpdateNote` | the `note` field |
| `DELETE /v1/notes/{id}` | `DeleteNote` | none |
| `GET /v1/notes:watch` | `WatchNotes` (server stream) | none |
| `POST /v1/notes:export` | `StartNoteExport` | the whole request (`*`) |
| `GET /v1/noteExports/{export_id}` | `GetNoteExport` | none |
| `GET /v1/noteExports/{export_id}:watch` | `WatchNoteExport` (server stream) | none |
| `POST /v1/noteExports/{export_id}:cancel` | `CancelNoteExport` | the whole request (`*`) |

A backend derives the table from the descriptors (the annotations), not from a hand-written
list: a new annotated RPC gets its route without REST-specific code. Only unary and
server-streaming methods can have a route. `auth.v1` and `irsa.v1` have no annotations and
no REST routes.

**Which templates may be used.** The three backends do not implement the same part of the
`google.api.http` syntax. What all three serve alike, and what a new annotation MUST stay
within:

- literal segments and `{field}` variables (a dotted field path such as `{note.id}`
  included; `{field=*}` is the same as `{field}`), each variable being one whole segment;
- at most one `:verb`, at the end of the last segment;
- `get`, `post`, `put`, `patch`, `delete`, `custom` (with its `kind` in upper case), and
  `additional_bindings`;
- `body: "*"`, `body: "<top-level field>"`, or no body.

Outside that subset the backends differ, so it is not portable:

| | Go | Python | Rust |
|---|---|---|---|
| `{name=projects/*}`, a bare `*` or `**` segment | served (grpc-gateway's template syntax) | refuses to start | the binding is skipped with a warning; the RPC has no such route |
| `response_body` | honoured for a top-level field | ignored: the whole response is returned | ignored: the whole response is returned |
| a template that cannot be parsed | refuses to start | refuses to start | the binding is skipped with a warning |

A REST call **is** the RPC: the same authentication, rate limit (matched by the RPC's full
method, e.g. `/note.v1.NoteService/GetNote`), deadline, validation, metrics, access log
(`action` is the full method, never the path) and handler as over Connect or gRPC.

## 2. Matching a request

- The path is matched on its URL-decoded form, segment by segment. A literal segment
  matches itself; a `{field}` variable matches exactly one non-empty segment; a `:verb`
  suffix is part of the template's last segment and must be present literally, so
  `/v1/notes:watch` is the watch route and never `GetNote` with the id `notes:watch`.
- **A colon in a variable.** A template with a verb matches a path whose last segment ends
  in `:verb`; the variable is what precedes that suffix and may itself contain colons:
  `POST /v1/noteExports/x:y:cancel` is `CancelNoteExport` of `x:y`. Where no template with
  that verb exists for the HTTP method, the whole segment is the variable:
  `GET /v1/notes/abc:def` and `GET /v1/notes/abc:watch` are `GetNote` of `abc:def` and
  `abc:watch`. Where both a plain and a verb template exist (`GET /v1/noteExports/{export_id}`
  and `...:watch`), the verb template wins, so an export whose id ends in `:watch` cannot be
  read on the plain route. That precedence is only specified for the routes of section 1:
  Python and Rust always try verb templates first, Go tries its routes in reverse
  registration order (server streams before unary methods), so do not add a plain and a
  verb template of two unary methods for the same HTTP method and position.
- Method and path must both match a route.
- A path no route matches: **404**, `{"error":"not_found","error_code":5,"error_description":"API NOT FOUND"}`.
  This holds for every unrouted path of the HTTP port, `/` included, when the request is
  not an RPC by its `Content-Type`; for a request that is one, see "A call to an RPC that
  is not served" below.
- A path that matches a REST route's template with an HTTP method it is not bound to:
  **501**, `{"error":"unimplemented","error_code":12,"error_description":"Method Not Allowed"}`.
- `HEAD` is served as the `GET` it mirrors: same status and headers, no body.
- `X-HTTP-Method-Override` is **not** honoured: a `POST` is a `POST`.
- `/healthz` and `/readyz` are unaffected and need no credentials.

Not specified, do not rely on it: a path with an encoded slash in a variable
(`/v1/notes/a%2Fb`), and a trailing slash (`/v1/notes/`: Go binds the empty id and answers
400, Python and Rust answer the 404 above).

**A call to an RPC that is not served** (a method the service does not have, a service
that is not registered, the reflection services while `apis.reflection` is off). What is
specified is what a client of the protocol observes: a gRPC, gRPC-Web or Connect client
gets `UNIMPLEMENTED`, on both ports. (Both an HTTP 404 and an HTTP 501 without a protocol
error read as `UNIMPLEMENTED` to those clients.) `reflection-cases.json` checks this with
a gRPC client. The bytes on the HTTP port are **not specified** and differ:

| Request (by `Content-Type`) | Go | Python | Rust |
|---|---|---|---|
| Connect unary (`application/json`, `application/proto`), unknown method of a served service | HTTP 501 with the Connect error `{"code":"unimplemented",...}` | the 404 REST body | the 404 REST body |
| Connect unary, unknown service | the 404 REST body | the 404 REST body | the 404 REST body |
| Connect stream (`application/connect+*`) | served service: HTTP 200, end-of-stream envelope with `unimplemented`; unknown service: the 404 REST body | the 404 REST body | HTTP 200, end-of-stream envelope with `unimplemented` |
| gRPC, gRPC-Web (`application/grpc*`) | served service: HTTP 200 with `grpc-status: 12`; unknown service: the 404 REST body | HTTP 200 with `grpc-status: 12` | HTTP 200 with `grpc-status: 12` |

In the Go backend the three streaming forms for an unknown method of a served service
need HTTP/2; over HTTP/1.1 it answers HTTP 505. With auth configured, authentication comes
first in all three: without a valid credential the answer is `UNAUTHENTICATED`.

## 3. Building the request message

In this order; a later step overwrites what an earlier one set:

1. **Body.** With `body: "note"` the JSON body is the `note` field; with `body: "*"` it is
   the whole request message; a route without a body ignores any body sent. The body is
   proto3 JSON: lowerCamelCase or proto field names, unknown members ignored. An empty
   body (zero bytes) leaves the field unset (for `body: "*"`: an empty request). The
   `Content-Type` of the request is not checked. Malformed JSON, or a member of the wrong
   JSON type, is `400 invalid_argument`.
2. **Path variables**, URL-unescaped, set the named field (`{note.id}` sets `note.id`), also
   when the body carried a value for it: the path wins.
3. **Query parameters** set the remaining fields: those bound neither by the path nor by
   the body. With `body: "*"` there are none. A parameter is named by the proto field name
   or the JSON name (`page_size` or `pageSize`); nested fields use dots (`note.title`); a
   `FieldMask` is a comma-separated list (`update_mask=title,body`). A parameter that names
   no field, or a field that is already bound by the path or the body, is ignored. The
   same field given twice (also once under each of its two names), and a value that does
   not parse as the field's type, are `400 invalid_argument`.

**PATCH and the update mask.** For a `PATCH` route whose body is a message field and whose
request has exactly one `google.protobuf.FieldMask` field (`PATCH /v1/notes/{note.id}`):

- An explicit `update_mask` (or `updateMask`) query parameter **always wins**: it is used
  as it is and the body's members play no role in the mask.
- Otherwise the mask is **derived** from the JSON body. Walk the body's JSON object
  against the body message:
  - a member that names no field of the message (by neither its proto name nor its JSON
    name) is **skipped**: it contributes no path;
  - a member that names a singular message field and whose value is a **non-empty object**
    is descended into, with the same rules, and its paths are prefixed with the field's
    proto name and a dot (`address.city`); the field itself contributes nothing, so an
    object holding only unknown members yields no path;
  - every other member yields one path, the **proto name** of its field: scalars, `null`,
    `{}`, repeated and map fields, well-known types written as scalars (`Timestamp`,
    `FieldMask`, wrappers);
  - whichever of its two names a member was written with, it yields the same path
    (`createTime` and `create_time` both give `create_time`); paths are de-duplicated.
  The order of the paths is not significant.
- A body with no declared member (`{}`, only unknown members, or no body at all) gives an
  **empty mask**, passed to the service as such. `UpdateNote` reads an empty mask as "all
  writable fields".

**Unknown JSON members are ignored in a PATCH body like in every other JSON request**, at
any depth, with a derived mask and with an explicit one: they are neither decoded nor an
error, and they never appear in the mask.

Examples for `Note`: `{"title":"x","etag":"e"}` gives `title,etag`;
`{"title":"x","futureField":1}` gives `title`; `{"createTime":"..."}` gives `create_time`
(which `UpdateNote` then refuses); `{"futureField":1}` gives the empty mask, so
`UpdateNote` writes all three fields from a note that has none set and answers
`INVALID_ARGUMENT` (the title would be empty).

What `UpdateNote` does with a mask is the same on every protocol (see the proto and
`note-service-cases.json`): `title`, `body`, `labels` are written; `id` and `etag` are
accepted and ignored (so a body that carries the etag for the concurrency check works, and
a mask of only those two writes no field but still produces a new etag, a new
`update_time` and an `UPDATED` event); any other path, `owner` and the times included, is
`INVALID_ARGUMENT`.

## 4. Responses

**Success**: HTTP 200, `Content-Type: application/json`, the response message as proto3
JSON (lowerCamelCase). An empty message is `{}`.

**Failure**: `Content-Type: application/json` and

```json
{
  "error": "not_found",
  "error_code": 5,
  "error_description": "note not found",
  "details": [
    {"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "NOTE_NOT_FOUND", "domain": "note.v1"}
  ]
}
```

- `error` is the code name in lower_snake_case, `error_code` its number, `error_description`
  the status message. These three keys are snake_case (they are not a proto message).
- `details` holds the status details, each as the proto3 JSON of the message plus `"@type"`
  with the `type.googleapis.com/` type URL; the detail's own fields are lowerCamelCase
  (`retryDelay`). The member is **absent** when the status has no details. A validation
  failure MAY carry a `buf.validate.Violations` detail.
- HTTP status by code:

| Code | HTTP | Code | HTTP |
|---|---|---|---|
| `INVALID_ARGUMENT`, `FAILED_PRECONDITION`, `OUT_OF_RANGE` | 400 | `RESOURCE_EXHAUSTED` | 429 |
| `UNAUTHENTICATED` | 401 | `CANCELLED` | 499 |
| `PERMISSION_DENIED` | 403 | `UNKNOWN`, `INTERNAL`, `DATA_LOSS` | 500 |
| `NOT_FOUND` | 404 | `UNIMPLEMENTED` | 501 |
| `ALREADY_EXISTS`, `ABORTED` | 409 | `UNAVAILABLE` | 503 |
| | | `DEADLINE_EXCEEDED` | 504 |

**Authentication.** With auth configured, a REST request without a valid credential is
`401` with `error: "unauthenticated"` (no `details`), and nothing else of the request is
evaluated: not the body, not the route (an unrouted path answers 401 too). Credentials are
the same as for Connect: `Authorization: Bearer`, or the cookie session when cookie mode is
on (the cookie path is not covered by a case in `rest-cases.json`).

## 5. Server streaming

A server-streaming route answers HTTP 200 with `Content-Type: application/json` and
newline-delimited JSON, one line per message, flushed as each message is sent:

```
{"result":{"type":"EVENT_TYPE_SYNCED"}}
{"result":{"type":"EVENT_TYPE_CREATED","note":{"id":"...","title":"w1"}}}
```

- A failure **before the first message** (authentication, rate limit, validation, not
  found) is an ordinary failure response of section 4, with its HTTP status.
- A failure **after** it cannot change the status. The stream ends with one last line,
  `{"error":{"code":14,"message":"server is draining","details":[...]}}`: `code` is the
  number of the code, `details` as in section 4 and absent when there are none. A client
  reads to the end and checks the last line.
- A stream that ends without an error simply ends after its last `result` line.
- When the client disconnects, the call is cancelled like any stream.
- The stream counts once for rate limiting (when opened) and has no server-side deadline.

## 6. Routing through the gateway

REST paths do not have the `/package.Service/Method` shape, so the chart forwards the
prefix `/v1` to the backend (all HTTP methods) when frontend and backend share a hostname
(`charts/templates/httproute.yaml`). A product's REST routes MUST therefore live under
`/v1/`, and the frontend MUST NOT own a path under it.

## 7. What a backend has to implement

For a backend without a transcoder library (Python, Rust), REST is a layer in front of the
existing unary and streaming handlers: build the route table from the `google.api.http`
options in the descriptor set; merge body, path variables and query parameters into one
request message (section 3); invoke the handler through the same middleware and
interceptors as a Connect call; render the result (sections 4 and 5).

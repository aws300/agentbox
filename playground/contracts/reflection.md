# gRPC server reflection

Normative for all three backends. Cases: `reflection-cases.json` (not kept in this repository, see `README.md`).

```yaml
apis:
  reflection: true      # default false
```

- **Off by default.** Reflection publishes the complete API schema. With the key absent or
  `false`, the reflection services are not registered: a call to them answers
  `UNIMPLEMENTED` like any call to an RPC that is not served. That is what a gRPC client
  observes on both ports; the HTTP response behind it on the HTTP port differs per backend
  ([rest.md](rest.md), section 2, "A call to an RPC that is not served").
- **Both versions.** With `reflection: true` the server serves
  `grpc.reflection.v1.ServerReflection` and `grpc.reflection.v1alpha.ServerReflection`
  (one bidirectional-streaming method each, `ServerReflectionInfo`). Tools differ in which
  one they ask for; both must work.
- **Both ports.** On the gRPC port, and as gRPC over cleartext HTTP/2 (h2c) on the HTTP
  port. (gRPC-Web and Connect on the HTTP port are not required: reflection is
  bidirectional streaming.)
- **Behind authentication like any method.** With auth configured, a reflection call
  without a valid token is `UNAUTHENTICATED` and one with a token works. Reflection is not
  on the list of public methods. In guest mode it is open, like everything else.
- **What it serves.** `list_services` returns at least `auth.v1.AuthService`,
  `irsa.v1.IRSAService`, `note.v1.NoteService` and `grpc.health.v1.Health` (the reflection
  services themselves may be listed too: Go and Rust list both versions, Python lists
  `v1alpha` only). `file_containing_symbol` and `file_by_filename` answer with serialized
  `FileDescriptorProto`s for the served files and their dependencies, so that a client can
  build requests without the `.proto` files; an unknown symbol is an `error_response` with
  code `NOT_FOUND` inside the stream, not a failed call.
- **Symbols.** `file_containing_symbol` MUST resolve the full name of every service,
  **method** (`note.v1.NoteService.GetNote`: `grpcurl describe` and `buf curl --reflect`
  ask for methods), message, field (`note.v1.Note.title`), enum and enum value of
  `auth.v1`, `irsa.v1` and `note.v1`. An enum value is named in the scope of its enum's
  parent, as protobuf does (`note.v1.EVENT_TYPE_SYNCED`, not
  `note.v1.EventType.EVENT_TYPE_SYNCED`).
- **Listed is not describable.** `grpc.health.v1.Health` MUST be listed (it is served),
  but its descriptor need not be available: `file_containing_symbol` for it answers the
  file in Go and Python and `NOT_FOUND` in Rust. The same holds for the reflection
  services themselves (describable in Rust, `grpc.reflection.v1.ServerReflection` is not
  in Python). Tools need neither.
- Reflection calls are subject to rate limiting like any method (by their full method,
  e.g. `/grpc.reflection.v1.ServerReflection/ServerReflectionInfo`) and, being streams,
  have no server-side deadline. When the server drains, an open reflection stream is ended
  ([shutdown.md](shutdown.md)).

```bash
grpcurl -plaintext localhost:8081 list
grpcurl -plaintext -H "authorization: Bearer $TOKEN" localhost:8081 describe note.v1.NoteService
buf curl --protocol grpc --http2-prior-knowledge --reflect -d '{}' \
  http://localhost:8080/note.v1.NoteService/ListNotes
```

A backend needs the descriptor set of its services at run time for this (and for REST,
[rest.md](rest.md)): the file descriptors of `auth/v1`, `irsa/v1`, `note/v1` and of
everything they import (`buf/validate/validate.proto`, `google/api/annotations.proto`,
`google/api/http.proto`, `google/protobuf/*`).

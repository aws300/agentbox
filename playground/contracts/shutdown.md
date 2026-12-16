# Graceful shutdown

Normative for all three backends. There is no case file: the behaviour belongs to the
process, so each backend covers it with a test that starts its real binary, opens streams,
sends `SIGTERM` and checks what is listed under [Required test](#required-test). (Go:
`backend/internal/app/process_test.go`.)

## 1. Timeline after SIGTERM (or SIGINT)

| Phase | Starts | What the server does |
|---|---|---|
| **1. Unready** | at the signal | `/readyz` answers 503 and `grpc.health.v1.Health/Check` `NOT_SERVING`. `/healthz` keeps answering 200. Everything else is served as usual: unary calls, new streams, `StartNoteExport`. |
| **2. Drain** | `PRE_STOP` after the signal | Listeners stop accepting. **Every open server stream is ended with `UNAVAILABLE`, message `server is draining`.** Unary calls in flight run to completion. A request that still arrives is refused (`UNAVAILABLE`, or a refused connection). |
| **3. Background work** | when the calls of phase 2 are done | Queued exports become `INTERRUPTED`. Running exports get **10 seconds** to finish; after that they are stopped and become `INTERRUPTED`. |
| **4. Exit** | after phase 3 | Dependencies are closed (LISTEN connection, database pool, Redis). Exit status **0**. |

`PRE_STOP` is an environment variable holding a duration (`10s`); unset or `0` means no
wait. It exists so that the gateway and kube-proxy stop routing to the pod before the pod
stops accepting. A second signal kills the process at once.

Upper bounds, as a safety net only: `GRACEFUL_TIMEOUT` (Go, Python: the whole shutdown,
`PRE_STOP` included) and `SHUTDOWN_TIMEOUT` (Rust, Python: the drain after `PRE_STOP`).
When a bound is reached, what is left is cut and the process exits. A normal shutdown never
reaches them: it ends about `PRE_STOP` after the signal plus the longest unary call in
flight, plus up to 10 seconds when an export is running. The pod's
`terminationGracePeriodSeconds` MUST exceed `PRE_STOP` + longest unary call + 15 seconds.

## 2. What a client observes

**One rule for every server stream** (`WatchNotes`, `WatchNoteExport`, reflection, a
product's own): when phase 2 begins the stream ends with code `UNAVAILABLE` and message
`server is draining`, as a regular end of stream in the protocol of the call:

| Protocol | End of the stream |
|---|---|
| gRPC (either port) | trailers `grpc-status: 14`, `grpc-message: server is draining` |
| gRPC-Web | the trailer frame with the same |
| Connect | the end-of-stream envelope `{"error":{"code":"unavailable","message":"server is draining"}}` |
| REST (NDJSON) | a last line `{"error":{"code":14,"message":"server is draining"}}` |

It is **not** a normal end (status OK), for two reasons: `WatchNoteExport` ends normally
exactly when the export is final, so a normal end at shutdown would be ambiguous; and
`UNAVAILABLE` is the code every client library already treats as "retry elsewhere". A
client reacts to it as to any `UNAVAILABLE`: it calls again (with backoff), and reaches a
replica that is not shutting down. `WatchNotes` then starts with `SYNCED` and the client
lists again; `WatchNoteExport` answers `NOT_FOUND` there, because exports live in the
process that is going away.

`WatchNotes` and `WatchNoteExport` end at the moment phase 2 begins. For other streams a
backend MAY allow up to 2 seconds before it ends them.

The connection is not cut under a stream: the end-of-stream above is delivered first. (A
stream whose client does not read is cut when the upper bound is reached.)

**Unary calls** accepted before phase 2 complete normally, whatever their length (bounded
by their deadline, [rate-limiting.md](rate-limiting.md)).

**Exports.** `StartNoteExport` during phase 1 is accepted and runs. From phase 2 on it is
`UNAVAILABLE`. `INTERRUPTED` belongs to the export-jobs contract, which is not kept in this repository.

## 3. Starting

The mirror image, for completeness: the process exits **non-zero** when it cannot start
(a configured dependency cannot be used, a configuration value is invalid, a listener
cannot be bound), and `/readyz` answers 200 only once every listener serves and, with
`dependencies.db`, the migrations are applied.

## Required test

With `PRE_STOP=1500ms` and one stream open per protocol (gRPC `WatchNotes`, Connect
`WatchNotes`, REST `GET /v1/notes:watch`, gRPC `WatchNoteExport` of an export that is still
running), each having received its first message, send `SIGTERM` and check:

1. `/readyz` turns 503 well within `PRE_STOP`, while `/healthz` answers 200, a unary call
   succeeds and `StartNoteExport` succeeds.
2. Every stream ends with `UNAVAILABLE` / `server is draining` in its protocol's form, not
   earlier than `PRE_STOP` after the signal and within a few seconds after it.
3. A `StartNoteExport` sent after that fails with `UNAVAILABLE`.
4. The process exits with status 0, long before `GRACEFUL_TIMEOUT` / `SHUTDOWN_TIMEOUT`.

And, separately: the process exits non-zero for each of an invalid `apis.rateLimit`, an
invalid `apis.timeouts`, an unreachable `dependencies.db`, an unreachable
`dependencies.redis` and an HTTP port that is in use.

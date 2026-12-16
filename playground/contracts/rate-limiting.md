# Rate limiting and server-side deadlines

Normative for all three backends. Cases: [`rate-limit-cases.json`](rate-limit-cases.json),
[`timeout-cases.json`](timeout-cases.json), [`ratelimit/gcra_cases.json`](ratelimit/gcra_cases.json);
shared script: [`ratelimit/gcra.lua`](ratelimit/gcra.lua).

## 1. Configuration

```yaml
apis:
  rateLimit:
    default: {rate: 1200/m, burst: 300}
    rules:
      - {match: "/auth.v1.AuthService/*", rate: 120/m, burst: 60, key: ip}
      - {match: "/note.v1.NoteService/WatchNotes", rate: 1/s, burst: 5, perMethod: true}
      - {match: "/internal.v1.SyncService/*", unlimited: true}
    trustedProxies: [private]
    ipv6Prefix: 64
    keyPrefix: ratelimit
    disabled: false
dependencies:
  redis: "redis://host:6379"     # optional
```

| Key | Meaning |
|---|---|
| `default` | `{rate, burst, key}`: the limit of every method that no rule **of the same key** matches. Optional. It has no `match`; setting one is an error. |
| `rules[].match` | A full method `/pkg.Service/Method`, or a whole service `/pkg.Service/*` (in general a path tree: everything below the segment before `/*`; `/*` is everything). Required. |
| `rate` | `<count>/<period>`: `10/s`, `600/m`, `5/10s`, `1/d`. `count` is a positive integer. `period` is one of the words `s`, `sec`, `second`, `m`, `min`, `minute`, `h`, `hour`, `d`, `day`, or a duration (`10s`, `500ms`, `1m30s`; a duration has no day unit). Words and units are lower case: `10/Sec` is an error. Spaces around the count and the period are ignored. Required unless `unlimited`. |
| `burst` | Bucket size, a non-negative integer. 0 or absent: the count of `rate`. |
| `key` | `subject` (default, also when empty) or `ip`, in any letter case (`IP`). There are no other spellings. |
| `perMethod` | `true`: each matched method has its own bucket. Default: the methods under one rule share the caller's bucket. |
| `unlimited` | `true`: the matched methods are exempt from the limits of both keys. |
| `trustedProxies` | Peers whose `X-Forwarded-For` is believed: IP addresses, CIDRs, `private`, or `none` (the two words in any letter case). `none` trusts nobody, like an empty list, and stands alone: combined with another entry it is an error. Default: none. |
| `ipv6Prefix` | Prefix length an IPv6 client is limited by, 16 to 128. Default (absent or 0) 64. |
| `keyPrefix` | Namespace of bucket keys in a shared store. Default `ratelimit`. |
| `disabled` | `true`: nothing is limited. The rest of the block is not looked at, except `trustedProxies`, which is read and validated as always (section 4). |

Without the `rateLimit` block, or with neither `default` nor `rules`, nothing is limited.

**Invalid configuration is fatal at startup**: a rate that does not parse or has a count of
0, an unknown `key`, a rule without `match`, a rule with neither `rate` nor `unlimited`, a
negative `burst`, a rate above one request per microsecond, a bucket that would take more
than ten years to refill (`interval * burst`), a `trustedProxies` entry that is not an
address, a CIDR, `private` or `none`, `none` together with another entry, an `ipv6Prefix`
outside 16..128, a `default` with a `match`. See `invalid_configs` in
`rate-limit-cases.json`.

## 2. Which rule applies

- A request is identified by the **RPC's full method**: `/pkg.Service/Method` for gRPC,
  Connect and gRPC-Web, and for a REST route the method it is bound to. One rule therefore
  covers every protocol. A request that is not an RPC (an unrouted path) is identified by
  its URL path.
- A rule matches when its `match` equals the full method, or, for a `/*` rule, when the
  method starts with the part before `*` (which ends in `/`) and is longer than it:
  `/note.v1.NoteService/*` matches neither `/note.v1.NoteServiceAdmin/X` nor the bare
  `/note.v1.NoteService/`.
- At each stage (section 3) the candidates are the matching rules of that stage's key plus
  the matching `unlimited` rules. The most specific candidate wins: an exact match beats
  any tree, a longer tree beats a shorter one. The order of `rules` is irrelevant. When
  there is no candidate, `default` applies if its key is the stage's key; otherwise the
  stage does not limit the request.
- When the winner is an `unlimited` rule the stage does not limit the request. (So
  `unlimited` on a method exempts it from both stages unless a more specific limiting rule
  of that stage's key exists.)
- **Never limited**: `/healthz`, `/readyz`, `/favicon.ico`, every method of
  `grpc.health.v1.Health`, and HTTP `OPTIONS` requests (CORS preflights).

## 3. Two stages

| Stage | Rules | When | Bucket belongs to |
|---|---|---|---|
| pre-auth | `key: ip` | **Before authentication.** A limited request is answered without its credentials being looked at; requests that would fail authentication are counted. | the client IP |
| post-auth | `key: subject` | **After authentication**, before validation and the handler. | the authenticated subject; the client IP when the request has none |

Both stages can apply to one request (a per-IP rule and the default), each with its own
most specific rule; a request is charged at most once per stage. A request without an
authenticated subject (guest mode, a method exempt from authentication) is limited by
client IP at the post-auth stage, and the response then says `key: ip`.

The subject is the `sub` of the validated token.

A stream is charged once, when it is opened; its messages are not counted. Both ports and
all protocols share the buckets: a caller has one budget.

## 4. Client IP

- The client IP is the **peer address of the connection**. `X-Forwarded-For` (on the gRPC
  port: the `x-forwarded-for` metadata) is ignored unless the peer is in `trustedProxies`.
- From a trusted peer, the header's entries (all header lines in order, each split at
  commas, surrounding spaces trimmed; an entry is an address, optionally with a port) are
  read **from the right**; entries that are themselves trusted proxies are skipped; the
  first one that is not is the client. A client cannot change it by prepending entries.
  When every entry is a trusted proxy, the leftmost entry is the client. An entry that is
  not an address ends the walk: the client is the last entry read before it, or the peer
  if it was the first. Without the header the client is the peer.
- `private` means loopback, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`,
  `100.64.0.0/10`, link-local, and IPv6 unique-local (`fc00::/7`) and loopback.
- The value a bucket is keyed by: an IPv4 address as is (`203.0.113.9`); an IPv6 address as
  its network of `ipv6Prefix` bits in canonical form (`2001:db8:1:2::/64`), and with
  `ipv6Prefix: 128` as the bare address (`2001:db8:1:2::1`, not `.../128`). An IPv4-mapped
  IPv6 address is the IPv4 address.

- **There is one client IP.** The address worked out above is the only caller address a
  backend uses: the value an `ip` bucket is keyed by, the `ip` field of the access log on
  both ports, the `client.address` span attribute, and whatever a handler stores. It is
  worked out the same way whether or not anything is limited: `trustedProxies` applies
  with `disabled: true` and with no rules, and an invalid entry is a configuration error
  then too. A block that is absent trusts nobody.
- **No other header names the client.** `X-Real-IP`, `Forwarded`, `True-Client-IP`,
  `CloudFront-Viewer-Address`, `X-Envoy-External-Address`, `X-Client-IP` are never read,
  and the leftmost `X-Forwarded-For` entry is never taken: each is whatever the caller
  sent. `X-Forwarded-For` is not rewritten on the way to a handler either.

**Behind Envoy Gateway (or any L7 proxy) `trustedProxies` MUST be set**, or every client is
seen as the proxy and all share one bucket. **It MUST name only networks whose every peer
is a proxy that appends the address it received the request from.** A load balancer that
passes TCP through (an NLB without proxy protocol) makes the gateway append the load
balancer's address, and trusting that address hands the choice back to the client. The
chart default is the empty list for that reason; what to set for CloudFront, for Global
Accelerator and for both is in a separate client-IP note that is not kept in this repository.

## 5. The bucket

A token bucket in its GCRA form: `burst` tokens at most, one token refilled every
`interval = period / count`, the whole state being one timestamp (the time at which the
bucket is full again). A denied request consumes nothing. The arithmetic is defined by
[`ratelimit/gcra_cases.json`](ratelimit/gcra_cases.json): a pure function

```
take(tat, now, interval, burst, n) -> allowed, new_tat, remaining, retry_after, reset_after
```

in microseconds, where `tat` is the stored value (a missing key is a full bucket), and a
stored value further ahead than `now + interval * burst` (the clock stepped back) is
corrected to that. Every backend runs the cases against its implementation.

**Where buckets live.**

- `dependencies.redis` empty: in process memory, so limits hold per replica.
- `dependencies.redis` set: in Redis, shared by all replicas and all backend languages.
  One check is one execution of [`ratelimit/gcra.lua`](ratelimit/gcra.lua), loaded
  **verbatim** by every backend, with
  - `KEYS[1]` = the bucket key,
  - `ARGV[1]` = interval in microseconds (`period / count`, at least 1),
  - `ARGV[2]` = burst, `ARGV[3]` = tokens to take (1),

  returning `{allowed 0|1, remaining, retry_after µs, reset_after µs}`. The script uses the
  Redis server's clock and sets the key's expiry. A check SHOULD time out after 200 ms.
- **On a Redis error** (timeout, connection lost) the request is checked against an
  in-memory bucket of the same rule in that process: neither fail open nor fail closed.

**Bucket key** (also the identity of an in-memory bucket):

```
<keyPrefix>:<rule>|<kind>|<value>[|<method>]#<interval µs>:<burst>
```

- `<rule>` is the rule's `match`, or `default`.
- `<kind>|<value>` is `subject|u:<sub>` for an authenticated subject, `ip|<address or
  network>` for a client IP (also at the post-auth stage of an anonymous request).
- `|<method>` (the full method) only with `perMethod`.
- `#<interval>:<burst>` are `ARGV[1]` and `ARGV[2]` in decimal. The limit is part of the
  key on purpose: a key is only ever used with one limit, so changing a rule's rate starts
  fresh buckets and two versions of a service never reinterpret each other's.

Examples: `ratelimit:default|subject|u:alice#50000:300`,
`ratelimit:/auth.v1.AuthService/*|ip|203.0.113.9#500000:60`,
`ratelimit:default|ip|2001:db8:1:2::/64#1200000000:3`.

## 6. The limited response

Code `RESOURCE_EXHAUSTED`, message exactly `rate limit exceeded`, and two details in this
order:

1. `google.rpc.RetryInfo{retry_delay}`: the exact time until the request would be allowed.
2. `google.rpc.ErrorInfo{reason: "RATE_LIMIT_EXCEEDED", domain: "ratelimit", metadata:
   {rule: <the rule's match or "default">, key: <"subject" or "ip", what the bucket belongs to>}}`.

`Retry-After`: the same delay in whole seconds, rounded up, at least 1.

| Protocol | Response |
|---|---|
| REST | HTTP 429, `Retry-After`, the REST error body ([rest.md](rest.md), section 4) |
| Connect unary | HTTP 429, `Retry-After`, the Connect error `{"code":"resource_exhausted","message":"rate limit exceeded","details":[...]}` |
| Connect stream (`application/connect+*`) | HTTP 200, `Retry-After`, the error in the end-of-stream envelope |
| gRPC and gRPC-Web on the HTTP port | HTTP 200, `Retry-After`, `grpc-status: 8` with `grpc-status-details-bin` |
| gRPC port | status `RESOURCE_EXHAUSTED` with the details; response header metadata `retry-after: <seconds>` |

No `X-RateLimit-*` headers are sent. A limited request does not reach the handler; at the
pre-auth stage it does not reach authentication either.

## 7. Deadlines

```yaml
apis:
  timeouts:
    default: 10s
    rules:
      - {match: "/note.v1.NoteService/StartNoteExport", timeout: 30s}
      - {match: "/irsa.v1.IRSAService/*", timeout: none}
```

- `default` and `rules[].timeout` are a duration, or `0`, `none`, empty or absent for "no
  deadline". A rule without `timeout` is therefore valid and lifts the default for the
  methods it matches. `match` follows section 2 (exact method, or `/pkg.Service/*`; a `*`
  MUST follow a `/`); the most specific rule wins, `default` applies when none matches.
- The deadline applies to **unary calls only**, on every protocol and both ports. A
  streaming call is never given a server-side deadline.
- The call runs with the **earlier** of the configured deadline and the client's own
  (`grpc-timeout`, `Connect-Timeout-Ms`).
- A call whose deadline passes while it waits on something that honours cancellation fails
  with `DEADLINE_EXCEEDED` (HTTP 504 for REST and Connect unary), and the work is
  abandoned. (A handler that finishes without ever waiting returns its result even if the
  deadline passed meanwhile; nothing in the contract depends on that.)
- Invalid values (not a duration, negative, a rule without `match`, `*` not after `/`) are
  fatal at startup.

**The test knob `notes.callDelay`.** To have a call of a known length, every unary RPC of
`note.v1.NoteService` waits `notes.callDelay` (default 0, absent in production) after the
caller is resolved and before anything else. The wait honours the call's context: when the
deadline passes it fails with `DEADLINE_EXCEEDED`, when the client goes away with
`CANCELLED`. Other services and streaming RPCs do not wait.

## 8. Order in the request path

```
HTTP port:  ... -> rate limit (ip rules) -> authentication -> rate limit (subject rules)
                -> routing -> validation -> deadline (unary) -> handler
gRPC port:  rate limit (ip rules) -> authentication
                -> validation and rate limit (subject rules), in either order (see below)
                -> deadline (unary) -> handler
```

Observable consequences, covered by cases: an unauthenticated request is never charged to
a subject bucket; a request limited by an `ip` rule gets `RESOURCE_EXHAUSTED`, not
`UNAUTHENTICATED`; a request that the handler answers with an error (`NOT_FOUND`) has been
charged.

**Not specified:** whether a request that fails request validation is charged at the
post-auth stage. No case depends on it, and the backends differ:

| | HTTP port | gRPC port |
|---|---|---|
| Go | charged (the limit is HTTP middleware, validation runs in the handler chain) | not charged (validation, then the subject limit) |
| Python | charged (the limit runs before the body is read) | not charged (validation, then the subject limit) |
| Rust | charged | charged (both ports run one pipeline: the subject limit, then validation in the handler) |

A request refused at the pre-auth stage is never validated, and a request that fails
validation has always been charged to the bucket of a matching `ip` rule, on both ports
and in all three.

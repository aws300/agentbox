# Shared rate-limit artefacts

| File | What | Origin |
|---|---|---|
| `gcra.lua` | The token bucket (GCRA) as one Redis script. Every backend loads **these bytes** (`SCRIPT LOAD` / `EVALSHA`); its header documents the key, the three arguments and the four results. | `tools/ratelimit/gcra.lua` of `github.com/ti/common-go` at commit `af101babe5f6f8a97b9a90c61ebf438da3d44ae2`, verbatim |
| `gcra_cases.json` | Cases for the same arithmetic as a pure function with a fake clock: `take(tat, now, interval, burst, n) -> allowed, new tat, remaining, retry_after, reset_after`, all in microseconds. They pin the **pure function**: every backend replays them exactly against its own implementation of the arithmetic (and its in-memory bucket). | `tools/ratelimit/testdata/gcra_cases.json` of the same commit, verbatim |

**How the script is checked.** `gcra.lua` reads the time from the Redis server (`TIME`), so
the cases, which name their instants, cannot be replayed against it as they are. A backend
therefore checks the script in two ways: its copy is byte-identical to this file (a test in
every backend), and, when `TEST_REDIS_URI` names a Redis, the script shows the invariants
of the function in real time (a full bucket grants `burst` requests, a denied request
consumes nothing, a token is back after one interval, the key expires). A backend that can
control the clock the script sees may replay the cases as well; none has to. Today: Go
checks the invariants through two replicas sharing one Redis; Python checks them on the
script directly; Rust additionally replays the first instant of every case against the
script (intervals stretched, times compared within a tolerance).

Do not edit either file here. The Go backend does not read `gcra.lua` from this directory:
it uses the copy embedded in the pinned common-go, and a test
(`TestRedisScriptIsTheSharedFile`) fails when the two differ. When the common-go pin is
bumped and the script changed there, copy both files over in the same change, and bump the
Python and Rust backends with it: backends that share a Redis must run the same script.

Specification: [`../rate-limiting.md`](../rate-limiting.md).

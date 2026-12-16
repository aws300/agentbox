// Package state has the two production implementations of core.Store, the
// shared state of all agentbox replicas (docs/architecture.zh.md §6.1, §6.2,
// §9.1): resource records, quota slots, one-time values, leases, revocations
// and rate limits.
//
//   - Memory keeps everything in process memory. It is correct for exactly one
//     replica and loses its state on restart.
//   - Redis keeps everything in Redis (standalone, Sentinel or Cluster) and is
//     what a deployment with more than one replica must use.
//
// Both pass the same conformance suite, package statetest.
//
// # Atomicity
//
// Every mutation that touches more than one key is one Lua script (the files
// under lua/, each with a header naming its KEYS, ARGV and the invariant it
// keeps), so no replica ever observes a half-applied change:
//
//   - reserve: the name, the quota slot, the record and its index entries are
//     written together or not at all; an existing name wins over the quota
//     check.
//   - update: the version is compared and the record replaced in one step, so
//     a late writer can never overwrite a newer state. The quota flag is not
//     an input of the script at all.
//   - release, purge: the quota flag is cleared and the counter decremented in
//     one step, so a slot is given back exactly once however many replicas
//     try. For every quota key and kind, the counter always equals the number
//     of records whose flag is set.
//
// # Redis key schema
//
// With the default prefix "ab":
//
//	{ab}:rec:<kind>:<id>           hash    one record (fields below)
//	{ab}:names:<kind>:<ownerKey>   hash    name -> id, the owner's name index
//	{ab}:live:<kind>:<ownerKey>    set     ids of the owner's records that are not stopped
//	{ab}:quota:<kind>:<quotaKey>   string  slots held; deleted at zero
//	{ab}:due:<kind>                zset    id scored by the time (ms) the reaper should look
//	ab:once:<key>                  string  one-time value, TTL
//	ab:lease:<key>                 string  holder, TTL
//	ab:revoked:<key>               string  marker, TTL
//	ab:rate:<key>                  string  GCRA theoretical arrival time (µs), TTL
//
// A record hash has the fields d (the record as JSON) and, outside the JSON so
// that scripts never have to decode or re-encode it: v (version), h (1 while
// the quota slot is held), o (owner key), q (quota key), n (name), s (state),
// f and i (the inputs of the due time: a fixed instant and the idle timeout,
// ms) and a (last activity, ms). On read the fields v, h, o, q, n and a
// override what the JSON says.
//
// # Hash slots in Redis Cluster
//
// Redis Cluster runs a script only if all its keys hash to one slot, and a
// script may only use keys passed in KEYS. Reserve touches the record, the
// owner's name index, the quota counter of the quota key and the reaper's
// index of the kind in one step. The natural-looking choices of a hash tag do
// not make that legal:
//
//   - A tag per owner key puts a quota counter shared by several owners in
//     another slot than their name indexes.
//   - A tag per quota key keeps Reserve legal, but Get, List and Touch receive
//     only an owner key and could not locate the record without an
//     owner -> quota key pointer, which would itself be written non-atomically
//     in another slot and go stale when an issuer's quota mapping changes.
//   - With either, the per-kind index Due scans spans every owner and quota
//     key, so it would have to be split per tag and enumerated through one
//     more registry key.
//
// The keys of the record state therefore all carry the single hash tag
// {<prefix>} and live in one slot. This is deliberate: the record state is
// small (about a kilobyte per live or retained box or browser), every script
// is a handful of O(1) or O(log n) commands, and correctness of the quota is
// worth more than spreading that load. The keys with real request-rate volume
// (one-time values, leases, revocations, rate buckets) are each touched alone,
// carry no hash tag and spread over all slots. A deployment that outgrows one
// slot runs several agentbox installations with different prefixes.
//
// No script builds a key name: every key is passed in KEYS.
//
// # Expiry and eviction
//
// A record key never has a TTL while it holds a quota slot or is not stopped.
// A stopped record whose slot was released expires at RetainUntil plus a
// margin (WithRetainMargin), as a backstop for a reaper that does not run; the
// reaper normally purges it earlier. Index entries left behind by such an
// expiry are repaired where they are met (Reserve frees a name that points to
// a record that no longer exists, Due drops ids without a record).
//
// The Redis instance must be persistent and must not evict keys
// (maxmemory-policy noeviction): an evicted quota counter or record silently
// breaks the quota (architecture §9.1).
//
// # Failure
//
// Any Redis error (network, timeout, script failure, an unexpected reply)
// becomes a core.Unavailable error; callers fail closed.
//
// # Time
//
// Record times come from the caller and from the store's clock (WithClock).
// The rate limiter of Redis uses the Redis server clock, so replicas with
// skewed clocks still share one bucket. Due compares against the time its
// caller passes.
package state

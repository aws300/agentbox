package state

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/rueidis"

	"github.com/aws300/agentbox/backend/internal/core"
)

// The scripts. Each file starts with its KEYS, ARGV and invariant.
var (
	//go:embed lua/reserve.lua
	reserveLua string
	//go:embed lua/update.lua
	updateLua string
	//go:embed lua/release.lua
	releaseLua string
	//go:embed lua/purge.lua
	purgeLua string
	//go:embed lua/touch.lua
	touchLua string
	//go:embed lua/take.lua
	takeLua string
	//go:embed lua/lease_acquire.lua
	leaseAcquireLua string
	//go:embed lua/lease_renew.lua
	leaseRenewLua string
	//go:embed lua/lease_release.lua
	leaseReleaseLua string
	//go:embed lua/revoke.lua
	revokeLua string
	//go:embed lua/allow.lua
	allowLua string
)

// Result codes of reserve.lua.
const (
	reserveNameTaken = 0
	reserveQuota     = 1
	reserveIDExists  = 2
	reserveCreated   = 3
)

// Result codes of update.lua.
const (
	updateMissing = 0
	updateStale   = 1
	updateWritten = 2
)

// Result codes of release.lua.
const (
	releaseMissing    = 0
	releaseDone       = 1
	releaseOtherOwner = 2
	releaseOtherQuota = 3
)

// Fields of a record hash.
const (
	fieldData    = "d"
	fieldVersion = "v"
	fieldHeld    = "h"
	fieldOwner   = "o"
	fieldQuota   = "q"
	fieldName    = "n"
	fieldActive  = "a"

	flagSet = "1"
)

const (
	defaultPrefix = "ab"
	// reserveAttempts bounds the repair loop of Reserve; one retry is the
	// normal case of a name left behind by an expired record.
	reserveAttempts = 4
)

var errReply = errors.New("state: unexpected reply from redis")

// Redis is the core.Store of a deployment with several replicas. See the
// package documentation for the key schema and the atomicity rules.
type Redis struct {
	client rueidis.Client
	prefix string
	tag    string
	now    func() time.Time
	margin time.Duration

	reserve, update, release, purge, touch *rueidis.Lua
	take, revoke, allow                    *rueidis.Lua
	leaseAcquire, leaseRenew, leaseRelease *rueidis.Lua
}

// RedisOption configures a Redis store.
type RedisOption func(*Redis)

// WithPrefix sets the key prefix, which is also the hash tag of the record
// state. Two installations sharing one Redis need different prefixes. Default
// "ab".
func WithPrefix(prefix string) RedisOption {
	return func(r *Redis) { r.prefix = prefix }
}

// WithRetainMargin sets how long past RetainUntil a stopped, released record
// is kept in Redis when the reaper does not purge it. Default 24 hours.
func WithRetainMargin(d time.Duration) RedisOption {
	return func(r *Redis) { r.margin = d }
}

// WithClock replaces the clock used for record timestamps. For tests; the rate
// limiter always uses the Redis server clock.
func WithClock(now func() time.Time) RedisOption {
	return func(r *Redis) { r.now = now }
}

// NewRedis returns a store on client. It does not own the client and never
// closes it.
func NewRedis(client rueidis.Client, opts ...RedisOption) *Redis {
	r := &Redis{
		client:       client,
		prefix:       defaultPrefix,
		now:          time.Now,
		margin:       defaultRetainMargin,
		reserve:      rueidis.NewLuaScript(reserveLua),
		update:       rueidis.NewLuaScript(updateLua),
		release:      rueidis.NewLuaScript(releaseLua),
		purge:        rueidis.NewLuaScript(purgeLua),
		touch:        rueidis.NewLuaScript(touchLua),
		take:         rueidis.NewLuaScript(takeLua),
		revoke:       rueidis.NewLuaScript(revokeLua),
		allow:        rueidis.NewLuaScript(allowLua),
		leaseAcquire: rueidis.NewLuaScript(leaseAcquireLua),
		leaseRenew:   rueidis.NewLuaScript(leaseRenewLua),
		leaseRelease: rueidis.NewLuaScript(leaseReleaseLua),
	}

	for _, opt := range opts {
		opt(r)
	}

	r.tag = "{" + r.prefix + "}"

	return r
}

// Keys of the record state: one hash tag, one slot.

func (r *Redis) recordKey(kind, id string) string { return r.tag + ":rec:" + kind + ":" + id }

func (r *Redis) namesKey(kind, owner string) string { return r.tag + ":names:" + kind + ":" + owner }

func (r *Redis) liveKey(kind, owner string) string { return r.tag + ":live:" + kind + ":" + owner }

func (r *Redis) quotaKey(kind, quota string) string { return r.tag + ":quota:" + kind + ":" + quota }

func (r *Redis) dueKey(kind string) string { return r.tag + ":due:" + kind }

// Keys touched alone: no hash tag, any slot.

func (r *Redis) onceKey(key string) string { return r.prefix + ":once:" + key }

func (r *Redis) leaseKey(key string) string { return r.prefix + ":lease:" + key }

func (r *Redis) revokedKey(key string) string { return r.prefix + ":revoked:" + key }

func (r *Redis) rateKey(key string) string { return r.prefix + ":rate:" + key }

func millis(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

func ttlMillis(d time.Duration) string {
	// Round up: a positive ttl below a millisecond must not become "PX 0".
	return strconv.FormatInt(int64((d+time.Millisecond-1)/time.Millisecond), 10)
}

// dueArgs are the state and the due-time inputs every record script takes.
func dueArgs(rec *core.Record) (state, fixed, idle, active string) {
	f, i := dueInputs(rec)

	return string(rec.State), millis(f), ttlMillis(i), millis(rec.LastActive)
}

// decode turns a record hash into a record. The fields outside the JSON are
// authoritative.
func decode(h map[string]string) (*core.Record, error) {
	rec := new(core.Record)

	err := json.Unmarshal([]byte(h[fieldData]), rec)
	if err != nil {
		return nil, fmt.Errorf("state: stored record: %w", err)
	}

	rec.Version, err = strconv.ParseInt(h[fieldVersion], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("state: stored version: %w", err)
	}

	rec.QuotaHeld = h[fieldHeld] == flagSet
	rec.OwnerKey = h[fieldOwner]
	rec.QuotaKey = h[fieldQuota]
	rec.Name = h[fieldName]
	applyActive(rec, h[fieldActive])

	return rec, nil
}

// applyActive moves LastActive forward to the activity recorded by Touch,
// which has millisecond precision.
func applyActive(rec *core.Record, ms string) {
	n, err := strconv.ParseInt(ms, 10, 64)
	if err == nil && n > rec.LastActive.UnixMilli() {
		rec.LastActive = time.UnixMilli(n)
	}
}

// load reads one record of any owner; nil when there is none.
func (r *Redis) load(ctx context.Context, kind, id string) (*core.Record, error) {
	h, err := r.client.Do(ctx, r.client.B().Hgetall().Key(r.recordKey(kind, id)).Build()).AsStrMap()
	if err != nil {
		return nil, unavailable(err)
	}

	if len(h) == 0 {
		return nil, nil //nolint:nilnil // no record is not an error here
	}

	rec, err := decode(h)
	if err != nil {
		return nil, unavailable(err)
	}

	return rec, nil
}

// loadMany reads the records of ids in one round trip, skipping missing ones.
// missing gets the ids that had no record.
func (r *Redis) loadMany(ctx context.Context, kind string, ids []string) (recs []*core.Record, missing []string, err error) {
	if len(ids) == 0 {
		return nil, nil, nil
	}

	cmds := make(rueidis.Commands, 0, len(ids))
	for _, id := range ids {
		cmds = append(cmds, r.client.B().Hgetall().Key(r.recordKey(kind, id)).Build())
	}

	for i, res := range r.client.DoMulti(ctx, cmds...) {
		h, err := res.AsStrMap()
		if err != nil {
			return nil, nil, unavailable(err)
		}

		if len(h) == 0 {
			missing = append(missing, ids[i])

			continue
		}

		rec, err := decode(h)
		if err != nil {
			return nil, nil, unavailable(err)
		}

		recs = append(recs, rec)
	}

	return recs, missing, nil
}

// Reserve implements core.Store.
func (r *Redis) Reserve(ctx context.Context, rec *core.Record, limit int) (*core.Record, bool, error) {
	err := validate(rec)
	if err != nil {
		return nil, false, err
	}

	stored := prepare(rec, r.now())

	data, err := json.Marshal(stored)
	if err != nil {
		return nil, false, core.Internal(err)
	}

	state, fixed, idle, active := dueArgs(stored)
	recKey := r.recordKey(rec.Kind, rec.ID)
	orphan := ""

	for range reserveAttempts {
		orphanKey := recKey
		if orphan != "" {
			orphanKey = r.recordKey(rec.Kind, orphan)
		}

		keys := []string{
			recKey, r.namesKey(rec.Kind, rec.OwnerKey), r.liveKey(rec.Kind, rec.OwnerKey),
			r.quotaKey(rec.Kind, rec.QuotaKey), r.dueKey(rec.Kind), orphanKey,
		}
		args := []string{
			rec.ID, rec.Name, strconv.Itoa(limit), string(data), rec.OwnerKey, rec.QuotaKey,
			state, fixed, idle, active, orphan,
		}

		code, id, err := reserveReply(r.reserve.Exec(ctx, r.client, keys, args))
		if err != nil {
			return nil, false, unavailable(err)
		}

		switch code {
		case reserveCreated:
			*rec = *clone(stored)

			return stored, true, nil
		case reserveQuota:
			return nil, false, core.Quota("quota exceeded", quotaRetryAfter)
		case reserveNameTaken, reserveIDExists:
		default:
			return nil, false, unavailable(errReply)
		}

		existing, err := r.load(ctx, rec.Kind, id)
		if err != nil {
			return nil, false, err
		}

		switch {
		case existing != nil && existing.OwnerKey == rec.OwnerKey:
			return existing, false, nil
		case existing != nil:
			// Only reachable for an id: names are indexed per owner.
			return nil, false, core.Conflict("id is already in use")
		case code == reserveIDExists:
			// The id vanished between the two calls: just try again.
			orphan = ""
		default:
			// The name points to a record that expired. Ask the script to
			// free the name, which it does only if that is still true.
			orphan = id
		}
	}

	return nil, false, unavailable(errors.New("state: reserve did not settle"))
}

func reserveReply(res rueidis.RedisResult) (code int64, id string, err error) {
	arr, err := res.ToArray()
	if err != nil {
		return 0, "", err //nolint:wrapcheck // wrapped by the caller
	}

	if len(arr) != 2 { //nolint:mnd // {code, id}
		return 0, "", errReply
	}

	code, err = arr[0].AsInt64()
	if err != nil {
		return 0, "", err //nolint:wrapcheck // wrapped by the caller
	}

	id, err = arr[1].ToString()
	if err != nil {
		return 0, "", err //nolint:wrapcheck // wrapped by the caller
	}

	return code, id, nil
}

// Get implements core.Store.
func (r *Redis) Get(ctx context.Context, ownerKey, kind, id string) (*core.Record, error) {
	rec, err := r.load(ctx, kind, id)
	if err != nil {
		return nil, err
	}

	if rec == nil || rec.OwnerKey != ownerKey {
		return nil, core.NotFound(kind)
	}

	return rec, nil
}

// List implements core.Store. Records are ordered by creation time.
func (r *Redis) List(ctx context.Context, ownerKey, kind string) ([]*core.Record, error) {
	ids, err := r.client.Do(ctx, r.client.B().Smembers().Key(r.liveKey(kind, ownerKey)).Build()).AsStrSlice()
	if err != nil {
		return nil, unavailable(err)
	}

	recs, _, err := r.loadMany(ctx, kind, ids)
	if err != nil {
		return nil, err
	}

	out := recs[:0]

	for _, rec := range recs {
		// The live set is maintained by the scripts; the filter covers a
		// record that changed between the two reads.
		if rec.OwnerKey == ownerKey && rec.State != core.StateStopped {
			out = append(out, rec)
		}
	}

	sortByCreation(out)

	return out, nil
}

// Update implements core.Store.
func (r *Redis) Update(ctx context.Context, rec *core.Record) error {
	err := validate(rec)
	if err != nil {
		return err
	}

	now := r.now()
	next := clone(rec)
	next.Version++
	next.UpdatedAt = now

	data, err := json.Marshal(next)
	if err != nil {
		return core.Internal(err)
	}

	state, fixed, idle, active := dueArgs(next)
	keys := []string{r.recordKey(rec.Kind, rec.ID), r.liveKey(rec.Kind, rec.OwnerKey), r.dueKey(rec.Kind)}
	args := []string{
		rec.ID, rec.OwnerKey, strconv.FormatInt(rec.Version, 10), strconv.FormatInt(next.Version, 10),
		string(data), state, fixed, idle, active, millis(now), ttlMillis(r.margin),
	}

	arr, err := r.update.Exec(ctx, r.client, keys, args).ToArray()
	if err != nil {
		return unavailable(err)
	}

	if len(arr) != 3 { //nolint:mnd // {code, held, active}
		return unavailable(errReply)
	}

	code, err := arr[0].AsInt64()
	if err != nil {
		return unavailable(err)
	}

	switch code {
	case updateMissing:
		return core.NotFound(rec.Kind)
	case updateStale:
		return core.Conflict("stale version")
	case updateWritten:
	default:
		return unavailable(errReply)
	}

	held, err := arr[1].ToString()
	if err != nil {
		return unavailable(err)
	}

	kept, err := arr[2].ToString()
	if err != nil {
		return unavailable(err)
	}

	rec.Version = next.Version
	rec.UpdatedAt = now
	rec.QuotaHeld = held == flagSet
	applyActive(rec, kept)

	return nil
}

// recordKeys are the keys release.lua and purge.lua take.
func (r *Redis) recordKeys(rec *core.Record) []string {
	return []string{
		r.recordKey(rec.Kind, rec.ID), r.quotaKey(rec.Kind, rec.QuotaKey), r.namesKey(rec.Kind, rec.OwnerKey),
		r.liveKey(rec.Kind, rec.OwnerKey), r.dueKey(rec.Kind),
	}
}

// Release implements core.Store.
func (r *Redis) Release(ctx context.Context, rec *core.Record, forget bool) error {
	err := validate(rec)
	if err != nil {
		return err
	}

	flag := "0"
	if forget {
		flag = flagSet
	}

	args := []string{rec.ID, rec.OwnerKey, rec.QuotaKey, flag, millis(r.now()), ttlMillis(r.margin)}

	code, err := r.release.Exec(ctx, r.client, r.recordKeys(rec), args).AsInt64()
	if err != nil {
		return unavailable(err)
	}

	switch code {
	case releaseMissing, releaseDone:
		rec.QuotaHeld = false

		return nil
	case releaseOtherOwner:
		return core.NotFound(rec.Kind)
	case releaseOtherQuota:
		// The stored quota key is authoritative; a record read from this
		// store always carries it.
		return core.Internal(errors.New("state: release with a quota key that is not the record's"))
	}

	return unavailable(errReply)
}

// Touch implements core.Store.
func (r *Redis) Touch(ctx context.Context, ownerKey, kind, id string, at time.Time) error {
	keys := []string{r.recordKey(kind, id), r.dueKey(kind)}

	err := r.touch.Exec(ctx, r.client, keys, []string{id, ownerKey, millis(at)}).Error()
	if err != nil {
		return unavailable(err)
	}

	return nil
}

// Due implements core.Store. The record that became due first comes first.
// The index is a sorted set scored by due time, so the cost depends on limit
// and not on the number of records.
func (r *Redis) Due(ctx context.Context, kind string, now time.Time, limit int) ([]*core.Record, error) {
	if limit <= 0 {
		return nil, nil
	}

	ids, err := r.client.Do(ctx, r.client.B().Zrangebyscore().Key(r.dueKey(kind)).
		Min("-inf").Max(millis(now)).Limit(0, int64(limit)).Build()).AsStrSlice()
	if err != nil {
		return nil, unavailable(err)
	}

	recs, missing, err := r.loadMany(ctx, kind, ids)
	if err != nil {
		return nil, err
	}

	if len(missing) > 0 {
		// Entries of records that expired by TTL. Removing them is a repair,
		// not part of the answer: its failure is not reported.
		_ = r.client.Do(ctx, r.client.B().Zrem().Key(r.dueKey(kind)).Member(missing...).Build()).Error()
	}

	out := recs[:0]

	for _, rec := range recs {
		// Scores have millisecond precision; the record decides.
		if isDue(rec, now) {
			out = append(out, rec)
		}
	}

	return out, nil
}

// Purge implements core.Store. A record that is not stopped is left alone. A
// stopped record that still holds its slot gives it back, so the slot count
// stays equal to the number of records holding one.
func (r *Redis) Purge(ctx context.Context, rec *core.Record) error {
	err := validate(rec)
	if err != nil {
		return err
	}

	err = r.purge.Exec(ctx, r.client, r.recordKeys(rec), []string{rec.ID, rec.OwnerKey, rec.QuotaKey}).Error()
	if err != nil {
		return unavailable(err)
	}

	return nil
}

// PutOnce implements core.Store.
func (r *Redis) PutOnce(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	cmd := r.client.B().Del().Key(r.onceKey(key)).Build()
	if ttl > 0 {
		cmd = r.client.B().Set().Key(r.onceKey(key)).Value(rueidis.BinaryString(value)).
			PxMilliseconds(int64((ttl + time.Millisecond - 1) / time.Millisecond)).Build()
	}

	err := r.client.Do(ctx, cmd).Error()
	if err != nil {
		return unavailable(err)
	}

	return nil
}

func onceReply(res rueidis.RedisResult) ([]byte, error) {
	v, err := res.AsBytes()
	if rueidis.IsRedisNil(err) {
		return nil, core.NotFound("one-time value")
	}

	if err != nil {
		return nil, unavailable(err)
	}

	return v, nil
}

// TakeOnce implements core.Store.
func (r *Redis) TakeOnce(ctx context.Context, key string) ([]byte, error) {
	return onceReply(r.take.Exec(ctx, r.client, []string{r.onceKey(key)}, nil))
}

// PeekOnce implements core.Store.
func (r *Redis) PeekOnce(ctx context.Context, key string) ([]byte, error) {
	return onceReply(r.client.Do(ctx, r.client.B().Get().Key(r.onceKey(key)).Build()))
}

func (r *Redis) lease(ctx context.Context, script *rueidis.Lua, key string, args ...string) (bool, error) {
	n, err := script.Exec(ctx, r.client, []string{r.leaseKey(key)}, args).AsInt64()
	if err != nil {
		return false, unavailable(err)
	}

	return n == 1, nil
}

// AcquireLease implements core.Store.
func (r *Redis) AcquireLease(ctx context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, core.Invalid("lease needs a positive ttl")
	}

	return r.lease(ctx, r.leaseAcquire, key, holder, ttlMillis(ttl))
}

// RenewLease implements core.Store.
func (r *Redis) RenewLease(ctx context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, core.Invalid("lease needs a positive ttl")
	}

	return r.lease(ctx, r.leaseRenew, key, holder, ttlMillis(ttl))
}

// ReleaseLease implements core.Store.
func (r *Redis) ReleaseLease(ctx context.Context, key, holder string) error {
	_, err := r.lease(ctx, r.leaseRelease, key, holder)

	return err
}

// Revoked implements core.Store.
func (r *Redis) Revoked(ctx context.Context, key string) (bool, error) {
	n, err := r.client.Do(ctx, r.client.B().Exists().Key(r.revokedKey(key)).Build()).AsInt64()
	if err != nil {
		return false, unavailable(err)
	}

	return n > 0, nil
}

// Revoke implements core.Store. A revocation is never shortened.
func (r *Redis) Revoke(ctx context.Context, key string, ttl time.Duration) error {
	if ttl <= 0 {
		return nil
	}

	err := r.revoke.Exec(ctx, r.client, []string{r.revokedKey(key)}, []string{ttlMillis(ttl)}).Error()
	if err != nil {
		return unavailable(err)
	}

	return nil
}

// Allow implements core.Store. perSecond <= 0 means no limit.
func (r *Redis) Allow(ctx context.Context, key string, perSecond float64, burst int) (bool, time.Duration, error) {
	if perSecond <= 0 {
		return true, 0, nil
	}

	interval, tolerance := gcra(perSecond, burst)
	args := []string{
		strconv.FormatInt(interval.Microseconds(), 10),
		strconv.FormatInt(tolerance.Microseconds(), 10),
	}

	arr, err := r.allow.Exec(ctx, r.client, []string{r.rateKey(key)}, args).AsIntSlice()
	if err != nil {
		return false, 0, unavailable(err)
	}

	if len(arr) != 2 { //nolint:mnd // {ok, wait}
		return false, 0, unavailable(errReply)
	}

	if arr[0] == 1 {
		return true, 0, nil
	}

	return false, time.Duration(arr[1]+1) * time.Microsecond, nil
}

// Ping implements core.Store.
func (r *Redis) Ping(ctx context.Context) error {
	err := r.client.Do(ctx, r.client.B().Ping().Build()).Error()
	if err != nil {
		return unavailable(err)
	}

	return nil
}

var _ core.Store = (*Redis)(nil)

package state

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/rueidis"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/state/statetest"
)

// clock is a settable clock shared by a store and its test.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Now()} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *clock) add(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.t = c.t.Add(d)

	return c.t
}

// advancers maps each store a factory made to the way its time passes.
type advancers struct{ m sync.Map }

func (a *advancers) set(s core.Store, fn func(time.Duration)) { a.m.Store(s, fn) }

func (a *advancers) advance(s core.Store, d time.Duration) {
	fn, _ := a.m.Load(s)
	fn.(func(time.Duration))(d)
}

func TestMemoryConformance(t *testing.T) {
	t.Parallel()

	var adv advancers

	statetest.Run(t, func() core.Store {
		c := newClock()
		s := NewMemory(WithMemoryClock(c.now))
		adv.set(s, func(d time.Duration) { c.add(d) })

		return s
	}, statetest.WithAdvance(adv.advance))
}

// miniStore is a Redis store on an embedded Redis whose clock, like the
// store's, only moves when the test says so.
type miniStore struct {
	*Redis

	mr    *miniredis.Miniredis
	clock *clock
}

func (m *miniStore) advance(d time.Duration) {
	m.mr.SetTime(m.clock.add(d))
	m.mr.FastForward(d)
}

func newMini(t *testing.T, opts ...RedisOption) *miniStore {
	t.Helper()

	mr := miniredis.RunT(t)
	c := newClock()
	mr.SetTime(c.now())

	client, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
		DisableRetry: true,
	})
	if err != nil {
		t.Fatalf("rueidis: %v", err)
	}

	t.Cleanup(client.Close)

	return &miniStore{Redis: NewRedis(client, append([]RedisOption{WithClock(c.now)}, opts...)...), mr: mr, clock: c}
}

func TestRedisConformance(t *testing.T) {
	t.Parallel()

	var adv advancers

	statetest.Run(t, func() core.Store {
		m := newMini(t)
		adv.set(m.Redis, m.advance)

		return m.Redis
	}, statetest.WithAdvance(adv.advance))
}

// TestRedisConformanceLive runs the suite against a real Redis, for example
// TEST_REDIS_URI=redis://127.0.0.1:6379/0. Every store gets its own prefix,
// so the run leaves the other keys of that Redis alone.
func TestRedisConformanceLive(t *testing.T) {
	t.Parallel()

	uri := os.Getenv("TEST_REDIS_URI")
	if uri == "" {
		t.Skip("TEST_REDIS_URI is not set")
	}

	opt, err := rueidis.ParseURL(uri)
	if err != nil {
		t.Fatalf("TEST_REDIS_URI: %v", err)
	}

	opt.DisableCache = true

	client, err := rueidis.NewClient(opt)
	if err != nil {
		t.Fatalf("rueidis: %v", err)
	}

	t.Cleanup(client.Close)

	statetest.Run(t, func() core.Store {
		return NewRedis(client, WithPrefix("abtest-"+core.NewID()))
	})
}

// TestCoretestFakeConformance holds the fake the other packages test against
// to the same contract. The skipped cases are its known divergences.
func TestCoretestFakeConformance(t *testing.T) {
	t.Parallel()

	var adv advancers

	statetest.Run(t, func() core.Store {
		c := newClock()
		s := coretest.NewStore()
		s.Now = c.now
		adv.set(s, func(d time.Duration) { c.add(d) })

		return s
	},
		statetest.WithAdvance(adv.advance),
		statetest.WithSkip("Allow/Burst", "the fake ignores burst: one token per interval"),
		statetest.WithSkip("Allow/RefillsUpToBurst", "the fake ignores burst"),
		statetest.WithSkip("Allow/ConcurrentBurst", "the fake ignores burst"),
		statetest.WithSkip("Due/IdleSurvivesUpdate", "the fake's Update overwrites activity recorded by Touch"),
		statetest.WithSkip("Revoke/NeverShortened", "the fake's Revoke replaces a longer revocation"),
	)
}

func stopped(t *testing.T, s core.Store, rec *core.Record, retain time.Time) *core.Record {
	t.Helper()

	rec.State = core.StateStopped
	rec.RetainUntil = retain

	err := s.Update(t.Context(), rec)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	return rec
}

func newRecord(name string) *core.Record {
	now := time.Now()

	return &core.Record{
		ID: core.NewID(), Kind: core.RecordBox, OwnerKey: "owner-a", QuotaKey: "quota-1", Name: name,
		CreateDeadline: now.Add(time.Minute), ExpiresAt: now.Add(time.Hour),
	}
}

func mustReserve(t *testing.T, s core.Store, rec *core.Record, limit int) *core.Record {
	t.Helper()

	got, created, err := s.Reserve(t.Context(), rec, limit)
	if err != nil || !created {
		t.Fatalf("Reserve: created=%v err=%v", created, err)
	}

	return got
}

// Every Redis failure is Unavailable, so callers fail closed.
func TestRedisUnavailable(t *testing.T) {
	t.Parallel()

	m := newMini(t)
	rec := mustReserve(t, m, newRecord("main"), 0)
	m.mr.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	calls := map[string]func() error{
		"Reserve":      func() error { _, _, err := m.Reserve(ctx, newRecord("x"), 1); return err },
		"Get":          func() error { _, err := m.Get(ctx, rec.OwnerKey, rec.Kind, rec.ID); return err },
		"List":         func() error { _, err := m.List(ctx, rec.OwnerKey, rec.Kind); return err },
		"Update":       func() error { return m.Update(ctx, rec) },
		"Release":      func() error { return m.Release(ctx, rec, false) },
		"Touch":        func() error { return m.Touch(ctx, rec.OwnerKey, rec.Kind, rec.ID, time.Now()) },
		"Due":          func() error { _, err := m.Due(ctx, rec.Kind, time.Now(), 1); return err },
		"Purge":        func() error { return m.Purge(ctx, rec) },
		"PutOnce":      func() error { return m.PutOnce(ctx, "k", []byte("v"), time.Minute) },
		"TakeOnce":     func() error { _, err := m.TakeOnce(ctx, "k"); return err },
		"PeekOnce":     func() error { _, err := m.PeekOnce(ctx, "k"); return err },
		"AcquireLease": func() error { _, err := m.AcquireLease(ctx, "k", "h", time.Minute); return err },
		"RenewLease":   func() error { _, err := m.RenewLease(ctx, "k", "h", time.Minute); return err },
		"ReleaseLease": func() error { return m.ReleaseLease(ctx, "k", "h") },
		"Revoked":      func() error { _, err := m.Revoked(ctx, "k"); return err },
		"Revoke":       func() error { return m.Revoke(ctx, "k", time.Minute) },
		"Allow":        func() error { _, _, err := m.Allow(ctx, "k", 1, 1); return err },
		"Ping":         func() error { return m.Ping(ctx) },
	}

	for name, call := range calls {
		err := call()
		if !core.IsCode(err, core.CodeUnavailable) {
			t.Errorf("%s with Redis down: %v, want Unavailable", name, err)
		}
	}

	// A failed release must not claim the slot was freed.
	if !rec.QuotaHeld {
		t.Error("a failed Release cleared QuotaHeld on the caller's record")
	}
}

// A script error (here: a key of the wrong type) is Unavailable too.
func TestRedisScriptFailureIsUnavailable(t *testing.T) {
	t.Parallel()

	m := newMini(t)
	rec := newRecord("main")
	m.mr.Set(m.quotaKey(rec.Kind, rec.QuotaKey), "not a number")

	_, _, err := m.Reserve(t.Context(), rec, 1)
	if !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("Reserve with a broken counter: %v, want Unavailable", err)
	}

	if m.mr.Exists(m.recordKey(rec.Kind, rec.ID)) {
		t.Fatal("a failed Reserve left a record")
	}
}

// A record has no TTL while it is live or holds a slot; stopped and released
// it expires at RetainUntil plus the margin.
func TestRedisRecordTTL(t *testing.T) {
	t.Parallel()

	m := newMini(t, WithRetainMargin(time.Hour))
	rec := mustReserve(t, m, newRecord("main"), 0)
	key := m.recordKey(rec.Kind, rec.ID)

	if ttl := m.mr.TTL(key); ttl != 0 {
		t.Fatalf("creating record has a TTL of %v", ttl)
	}

	stopped(t, m, rec, m.clock.now().Add(30*time.Minute))

	if ttl := m.mr.TTL(key); ttl != 0 {
		t.Fatalf("stopped record that holds its slot has a TTL of %v", ttl)
	}

	if m.mr.TTL(m.quotaKey(rec.Kind, rec.QuotaKey)) != 0 {
		t.Fatal("the quota counter has a TTL")
	}

	err := m.Release(t.Context(), rec, false)
	if err != nil {
		t.Fatalf("Release: %v", err)
	}

	if ttl := m.mr.TTL(key); ttl < 89*time.Minute || ttl > 91*time.Minute {
		t.Fatalf("stopped, released record: TTL %v, want about 90m", ttl)
	}

	// The other order: released first, then stopped.
	other := mustReserve(t, m, newRecord("other"), 0)

	err = m.Release(t.Context(), other, false)
	if err != nil {
		t.Fatalf("Release: %v", err)
	}

	if ttl := m.mr.TTL(m.recordKey(other.Kind, other.ID)); ttl != 0 {
		t.Fatalf("released record that is not stopped has a TTL of %v", ttl)
	}

	// A RetainUntil in the past still leaves the margin.
	stopped(t, m, other, m.clock.now().Add(-time.Hour))

	if ttl := m.mr.TTL(m.recordKey(other.Kind, other.ID)); ttl < 59*time.Minute || ttl > 61*time.Minute {
		t.Fatalf("stopped after release: TTL %v, want about 60m", ttl)
	}

	if m.mr.Exists(m.quotaKey(rec.Kind, rec.QuotaKey)) {
		t.Fatal("the quota counter was not deleted at zero")
	}
}

// When a retained record expires without the reaper, its name is free again
// and the index entries it left are repaired.
func TestRedisExpiredRecordFreesName(t *testing.T) {
	t.Parallel()

	m := newMini(t, WithRetainMargin(time.Minute))
	old := mustReserve(t, m, newRecord("main"), 1)
	stopped(t, m, old, m.clock.now().Add(time.Minute))

	err := m.Release(t.Context(), old, false)
	if err != nil {
		t.Fatalf("Release: %v", err)
	}

	m.advance(3 * time.Minute)

	if m.mr.Exists(m.recordKey(old.Kind, old.ID)) {
		t.Fatal("the record did not expire")
	}

	fresh := mustReserve(t, m, newRecord("main"), 1)
	if fresh.ID == old.ID {
		t.Fatal("the expired id was reused")
	}

	got, created, err := m.Reserve(t.Context(), newRecord("main"), 1)
	if err != nil || created || got.ID != fresh.ID {
		t.Fatalf("the name does not point to the new record: created=%v err=%v", created, err)
	}

	due, err := m.Due(t.Context(), core.RecordBox, m.clock.now().Add(100*time.Hour), 10)
	if err != nil || len(due) != 1 || due[0].ID != fresh.ID {
		t.Fatalf("Due: %d records, err=%v; want only the new one", len(due), err)
	}

	members, err := m.mr.ZMembers(m.dueKey(core.RecordBox))
	if err != nil || len(members) != 1 {
		t.Fatalf("due index: %v, err=%v; want one entry", members, err)
	}
}

// Due drops index entries whose record is gone.
func TestRedisDueRepairsIndex(t *testing.T) {
	t.Parallel()

	m := newMini(t)
	rec := mustReserve(t, m, newRecord(""), 0)
	m.mr.Del(m.recordKey(rec.Kind, rec.ID))

	due, err := m.Due(t.Context(), core.RecordBox, time.Now().Add(100*time.Hour), 10)
	if err != nil || len(due) != 0 {
		t.Fatalf("Due: %d records, err=%v", len(due), err)
	}

	if m.mr.Exists(m.dueKey(core.RecordBox)) {
		t.Fatal("the stale index entry was kept")
	}
}

// A reused id never overwrites a record or takes a second slot.
func TestReserveSameID(t *testing.T) {
	t.Parallel()

	stores := map[string]core.Store{"memory": NewMemory(), "redis": newMini(t).Redis}

	for name, s := range stores {
		rec := mustReserve(t, s, newRecord(""), 0)

		again := *rec
		again.ParamsHash = "other"

		got, created, err := s.Reserve(t.Context(), &again, 0)
		if err != nil || created || got.ParamsHash != rec.ParamsHash {
			t.Errorf("%s: same id, same owner: got=%+v created=%v err=%v", name, got, created, err)
		}

		foreign := *rec
		foreign.OwnerKey = "owner-b"

		_, _, err = s.Reserve(t.Context(), &foreign, 0)
		if !core.IsCode(err, core.CodeConflict) {
			t.Errorf("%s: same id, other owner: %v, want Conflict", name, err)
		}

		_, _, err = s.Reserve(t.Context(), &core.Record{ID: "x"}, 0)
		if !core.IsCode(err, core.CodeInvalid) {
			t.Errorf("%s: record without keys: %v, want Invalid", name, err)
		}

		_, _, err = s.Reserve(t.Context(), newRecord(""), 2)
		if err != nil {
			t.Errorf("%s: second slot of 2 refused: %v", name, err)
		}

		_, _, err = s.Reserve(t.Context(), newRecord(""), 2)
		if !core.IsCode(err, core.CodeQuota) {
			t.Errorf("%s: third slot of 2: %v, want Quota", name, err)
		}
	}
}

// Every key one script takes is in one hash slot: the keys of the record
// state share the hash tag, and no other key is used by a multi-key script.
func TestRedisKeysShareOneHashTag(t *testing.T) {
	t.Parallel()

	r := NewRedis(nil, WithPrefix("box"))
	rec := &core.Record{ID: "id{1}", Kind: "box", OwnerKey: "o{x}", QuotaKey: "q{y}"}

	keys := append(r.recordKeys(rec), r.recordKey("browser", "id"), r.dueKey("browser"))
	for _, k := range keys {
		// Redis hashes what is between the first '{' and the next '}'.
		if len(k) < len("{box}") || k[:len("{box}")] != "{box}" {
			t.Errorf("key %q does not start with the hash tag {box}", k)
		}
	}

	for _, k := range []string{r.onceKey("k"), r.leaseKey("k"), r.revokedKey("k"), r.rateKey("k")} {
		if k[0] == '{' || k[:len("box:")] != "box:" {
			t.Errorf("single key %q should carry the prefix and no leading hash tag", k)
		}
	}
}

// Expired entries are swept without anyone reading them, and a table full of
// live entries refuses new ones instead of dropping one.
func TestMemoryIsBounded(t *testing.T) {
	t.Parallel()

	c := newClock()
	m := NewMemory(WithMemoryClock(c.now), WithMemoryMaxEntries(3), WithMemorySweepInterval(time.Second),
		WithMemoryRetainMargin(time.Minute))
	ctx := t.Context()

	for _, k := range []string{"a", "b", "c"} {
		_ = m.PutOnce(ctx, k, []byte("v"), time.Minute)
		_ = m.Revoke(ctx, k, time.Minute)
		_, _ = m.AcquireLease(ctx, k, "h", time.Minute)
		_, _, _ = m.Allow(ctx, k, 1, 1)
	}

	if err := m.PutOnce(ctx, "d", []byte("v"), time.Minute); !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("PutOnce into a full table: %v, want Unavailable", err)
	}

	if err := m.Revoke(ctx, "d", time.Minute); !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("Revoke into a full table: %v, want Unavailable", err)
	}

	if _, err := m.AcquireLease(ctx, "d", "h", time.Minute); !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("AcquireLease into a full table: %v, want Unavailable", err)
	}

	if _, _, err := m.Allow(ctx, "d", 1, 1); !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("Allow into a full table: %v, want Unavailable", err)
	}

	// Entries already there keep working.
	if err := m.PutOnce(ctx, "a", []byte("w"), time.Minute); err != nil {
		t.Fatalf("PutOnce of an existing key: %v", err)
	}

	rec := mustReserve(t, m, newRecord("main"), 0)
	stopped(t, m, rec, c.now().Add(time.Minute))
	_ = m.Release(ctx, rec, false)

	c.add(3 * time.Minute)

	// Any call sweeps.
	_ = m.Ping(ctx)
	_, _ = m.Revoked(ctx, "zzz")

	m.mu.Lock()
	n := len(m.once) + len(m.leases) + len(m.revoked) + len(m.buckets) + len(m.records) + len(m.names) + len(m.held)
	m.mu.Unlock()

	if n != 0 {
		t.Fatalf("%d entries left after everything expired", n)
	}

	if err := m.PutOnce(ctx, "d", []byte("v"), time.Minute); err != nil {
		t.Fatalf("PutOnce after the sweep: %v", err)
	}
}

func TestGCRAParameters(t *testing.T) {
	t.Parallel()

	cases := []struct {
		perSecond           float64
		burst               int
		interval, tolerance time.Duration
	}{
		{10, 1, 100 * time.Millisecond, 0},
		{10, 0, 100 * time.Millisecond, 0},
		{2, 5, 500 * time.Millisecond, 2 * time.Second},
		{1e12, 3, time.Microsecond, 2 * time.Microsecond},
		{1e-12, 1 << 30, maxRateInterval, maxRateTolerance},
	}

	for _, c := range cases {
		interval, tolerance := gcra(c.perSecond, c.burst)
		if interval != c.interval || tolerance != c.tolerance {
			t.Errorf("gcra(%v, %d) = %v, %v; want %v, %v", c.perSecond, c.burst, interval, tolerance, c.interval, c.tolerance)
		}
	}
}

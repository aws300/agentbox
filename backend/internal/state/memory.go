package state

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	defaultSweepInterval = 30 * time.Second
	defaultMaxEntries    = 1 << 20
)

var errFull = errors.New("state: memory store is full")

// Memory is a core.Store in process memory, for a deployment with exactly one
// replica. All state is lost on restart. It is safe for concurrent use.
//
// Expired one-time values, leases, revocations, rate buckets and retained
// records are removed by a sweep that runs inside ordinary calls at most once
// per sweep interval, so the store needs no goroutine and no Close.
type Memory struct {
	mu sync.Mutex

	now        func() time.Time
	margin     time.Duration
	sweepEvery time.Duration
	maxEntries int
	lastSweep  time.Time

	records map[string]map[string]*core.Record // kind -> id -> record
	names   map[nameKey]string                 // -> id
	held    map[slotKey]int

	once    map[string]timedValue
	leases  map[string]timedValue
	revoked map[string]time.Time
	buckets map[string]time.Time // theoretical arrival time
}

type nameKey struct{ owner, kind, name string }

type slotKey struct{ quota, kind string }

type timedValue struct {
	value   []byte
	expires time.Time
}

// MemoryOption configures a Memory store.
type MemoryOption func(*Memory)

// WithMemoryClock replaces the clock. For tests.
func WithMemoryClock(now func() time.Time) MemoryOption {
	return func(m *Memory) { m.now = now }
}

// WithMemoryRetainMargin sets how long past RetainUntil a stopped, released
// record is kept when the reaper does not purge it. Default 24 hours.
func WithMemoryRetainMargin(d time.Duration) MemoryOption {
	return func(m *Memory) { m.margin = d }
}

// WithMemorySweepInterval sets how often expired entries are swept. Default
// 30 seconds.
func WithMemorySweepInterval(d time.Duration) MemoryOption {
	return func(m *Memory) { m.sweepEvery = d }
}

// WithMemoryMaxEntries bounds each of the four expiring tables (one-time
// values, leases, revocations, rate buckets). A table that is full of live
// entries refuses new ones with an Unavailable error, which callers treat as
// fail closed; it never drops a live entry. Default 1,048,576.
func WithMemoryMaxEntries(n int) MemoryOption {
	return func(m *Memory) { m.maxEntries = n }
}

// NewMemory returns an empty store.
func NewMemory(opts ...MemoryOption) *Memory {
	m := &Memory{
		now:        time.Now,
		margin:     defaultRetainMargin,
		sweepEvery: defaultSweepInterval,
		maxEntries: defaultMaxEntries,
		records:    map[string]map[string]*core.Record{},
		names:      map[nameKey]string{},
		held:       map[slotKey]int{},
		once:       map[string]timedValue{},
		leases:     map[string]timedValue{},
		revoked:    map[string]time.Time{},
		buckets:    map[string]time.Time{},
	}

	for _, opt := range opts {
		opt(m)
	}

	m.lastSweep = m.now()

	return m
}

// lock takes the mutex, runs a sweep when one is due and returns the time of
// this call.
func (m *Memory) lock() time.Time {
	m.mu.Lock()

	now := m.now()
	if now.Sub(m.lastSweep) >= m.sweepEvery {
		m.sweep(now)
	}

	return now
}

// sweep drops everything that has expired. Called with the mutex held.
func (m *Memory) sweep(now time.Time) {
	m.lastSweep = now

	for k, v := range m.once {
		if !now.Before(v.expires) {
			delete(m.once, k)
		}
	}

	for k, v := range m.leases {
		if !now.Before(v.expires) {
			delete(m.leases, k)
		}
	}

	for k, until := range m.revoked {
		if !now.Before(until) {
			delete(m.revoked, k)
		}
	}

	for k, tat := range m.buckets {
		// A bucket whose arrival time has passed is full again, which is
		// what a missing bucket means.
		if !now.Before(tat) {
			delete(m.buckets, k)
		}
	}

	for _, byID := range m.records {
		for _, r := range byID {
			if r.State == core.StateStopped && !r.QuotaHeld && now.After(r.RetainUntil.Add(m.margin)) {
				m.drop(r)
			}
		}
	}
}

// room reports whether a table of n entries can take one more, sweeping once
// when it looks full. Called with the mutex held.
func (m *Memory) room(n func() int, now time.Time) error {
	if m.maxEntries <= 0 || n() < m.maxEntries {
		return nil
	}

	m.sweep(now)

	if n() < m.maxEntries {
		return nil
	}

	return unavailable(errFull)
}

func (m *Memory) record(kind, id string) *core.Record {
	return m.records[kind][id]
}

// drop deletes a record, its name and, if it is still held, its quota slot.
func (m *Memory) drop(r *core.Record) {
	m.unhold(r)
	delete(m.records[r.Kind], r.ID)

	if len(m.records[r.Kind]) == 0 {
		delete(m.records, r.Kind)
	}

	if r.Name != "" {
		nk := nameKey{r.OwnerKey, r.Kind, r.Name}
		if m.names[nk] == r.ID {
			delete(m.names, nk)
		}
	}
}

// unhold gives the record's quota slot back if it is held.
func (m *Memory) unhold(r *core.Record) {
	if !r.QuotaHeld {
		return
	}

	r.QuotaHeld = false

	sk := slotKey{r.QuotaKey, r.Kind}
	if m.held[sk] <= 1 {
		delete(m.held, sk)
	} else {
		m.held[sk]--
	}
}

// Reserve implements core.Store.
func (m *Memory) Reserve(_ context.Context, rec *core.Record, limit int) (*core.Record, bool, error) {
	err := validate(rec)
	if err != nil {
		return nil, false, err
	}

	now := m.lock()
	defer m.mu.Unlock()

	if rec.Name != "" {
		if id, ok := m.names[nameKey{rec.OwnerKey, rec.Kind, rec.Name}]; ok {
			return clone(m.record(rec.Kind, id)), false, nil
		}
	}

	if cur := m.record(rec.Kind, rec.ID); cur != nil {
		if cur.OwnerKey != rec.OwnerKey {
			return nil, false, core.Conflict("id is already in use")
		}

		return clone(cur), false, nil
	}

	sk := slotKey{rec.QuotaKey, rec.Kind}
	if limit > 0 && m.held[sk] >= limit {
		return nil, false, core.Quota("quota exceeded", quotaRetryAfter)
	}

	stored := prepare(rec, now)
	m.held[sk]++

	if m.records[rec.Kind] == nil {
		m.records[rec.Kind] = map[string]*core.Record{}
	}

	m.records[rec.Kind][rec.ID] = stored

	if rec.Name != "" {
		m.names[nameKey{rec.OwnerKey, rec.Kind, rec.Name}] = rec.ID
	}

	*rec = *clone(stored)

	return clone(stored), true, nil
}

// Get implements core.Store.
func (m *Memory) Get(_ context.Context, ownerKey, kind, id string) (*core.Record, error) {
	m.lock()
	defer m.mu.Unlock()

	r := m.record(kind, id)
	if r == nil || r.OwnerKey != ownerKey {
		return nil, core.NotFound(kind)
	}

	return clone(r), nil
}

// List implements core.Store. Records are ordered by creation time.
func (m *Memory) List(_ context.Context, ownerKey, kind string) ([]*core.Record, error) {
	m.lock()
	defer m.mu.Unlock()

	var out []*core.Record

	for _, r := range m.records[kind] {
		if r.OwnerKey == ownerKey && r.State != core.StateStopped {
			out = append(out, clone(r))
		}
	}

	sortByCreation(out)

	return out, nil
}

func sortByCreation(recs []*core.Record) {
	slices.SortFunc(recs, func(a, b *core.Record) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
}

// Update implements core.Store.
func (m *Memory) Update(_ context.Context, rec *core.Record) error {
	err := validate(rec)
	if err != nil {
		return err
	}

	now := m.lock()
	defer m.mu.Unlock()

	cur := m.record(rec.Kind, rec.ID)
	if cur == nil || cur.OwnerKey != rec.OwnerKey {
		return core.NotFound(rec.Kind)
	}

	if cur.Version != rec.Version {
		return core.Conflict("stale version")
	}

	rec.Version++
	rec.UpdatedAt = now
	// The quota flag, the keys and the name belong to Reserve and Release.
	rec.QuotaHeld = cur.QuotaHeld
	rec.QuotaKey = cur.QuotaKey
	rec.Name = cur.Name

	// Activity recorded by Touch since the caller read the record is kept.
	if cur.LastActive.After(rec.LastActive) {
		rec.LastActive = cur.LastActive
	}

	m.records[rec.Kind][rec.ID] = clone(rec)

	return nil
}

// Release implements core.Store.
func (m *Memory) Release(_ context.Context, rec *core.Record, forget bool) error {
	err := validate(rec)
	if err != nil {
		return err
	}

	m.lock()
	defer m.mu.Unlock()

	cur := m.record(rec.Kind, rec.ID)
	if cur != nil && cur.OwnerKey != rec.OwnerKey {
		return core.NotFound(rec.Kind)
	}

	if cur != nil {
		m.unhold(cur)

		if forget {
			m.drop(cur)
		}
	}

	rec.QuotaHeld = false

	return nil
}

// Touch implements core.Store.
func (m *Memory) Touch(_ context.Context, ownerKey, kind, id string, at time.Time) error {
	m.lock()
	defer m.mu.Unlock()

	if r := m.record(kind, id); r != nil && r.OwnerKey == ownerKey && at.After(r.LastActive) {
		r.LastActive = at
	}

	return nil
}

// Due implements core.Store. The record that became due first comes first.
func (m *Memory) Due(_ context.Context, kind string, now time.Time, limit int) ([]*core.Record, error) {
	if limit <= 0 {
		return nil, nil
	}

	m.lock()
	defer m.mu.Unlock()

	var out []*core.Record

	for _, r := range m.records[kind] {
		if isDue(r, now) {
			out = append(out, r)
		}
	}

	slices.SortFunc(out, func(a, b *core.Record) int {
		return cmp.Or(dueTime(a).Compare(dueTime(b)), cmp.Compare(a.ID, b.ID))
	})

	if len(out) > limit {
		out = out[:limit]
	}

	for i, r := range out {
		out[i] = clone(r)
	}

	return out, nil
}

// Purge implements core.Store. A record that is not stopped is left alone. A
// stopped record that still holds its slot gives it back, so the slot count
// stays equal to the number of records holding one.
func (m *Memory) Purge(_ context.Context, rec *core.Record) error {
	err := validate(rec)
	if err != nil {
		return err
	}

	m.lock()
	defer m.mu.Unlock()

	cur := m.record(rec.Kind, rec.ID)
	if cur != nil && cur.OwnerKey == rec.OwnerKey && cur.State == core.StateStopped {
		m.drop(cur)
	}

	return nil
}

// PutOnce implements core.Store.
func (m *Memory) PutOnce(_ context.Context, key string, value []byte, ttl time.Duration) error {
	now := m.lock()
	defer m.mu.Unlock()

	if ttl <= 0 {
		delete(m.once, key)

		return nil
	}

	if _, ok := m.once[key]; !ok {
		err := m.room(func() int { return len(m.once) }, now)
		if err != nil {
			return err
		}
	}

	m.once[key] = timedValue{value: slices.Clone(value), expires: now.Add(ttl)}

	return nil
}

// TakeOnce implements core.Store.
func (m *Memory) TakeOnce(_ context.Context, key string) ([]byte, error) {
	now := m.lock()
	defer m.mu.Unlock()

	v, ok := m.once[key]
	delete(m.once, key)

	if !ok || !now.Before(v.expires) {
		return nil, core.NotFound("one-time value")
	}

	return v.value, nil
}

// PeekOnce implements core.Store.
func (m *Memory) PeekOnce(_ context.Context, key string) ([]byte, error) {
	now := m.lock()
	defer m.mu.Unlock()

	v, ok := m.once[key]
	if !ok || !now.Before(v.expires) {
		delete(m.once, key)

		return nil, core.NotFound("one-time value")
	}

	return slices.Clone(v.value), nil
}

// AcquireLease implements core.Store.
func (m *Memory) AcquireLease(_ context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, core.Invalid("lease needs a positive ttl")
	}

	now := m.lock()
	defer m.mu.Unlock()

	cur, ok := m.leases[key]
	live := ok && now.Before(cur.expires)

	if live && string(cur.value) != holder {
		return false, nil
	}

	if !ok {
		err := m.room(func() int { return len(m.leases) }, now)
		if err != nil {
			return false, err
		}
	}

	m.leases[key] = timedValue{value: []byte(holder), expires: now.Add(ttl)}

	return true, nil
}

// RenewLease implements core.Store.
func (m *Memory) RenewLease(_ context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, core.Invalid("lease needs a positive ttl")
	}

	now := m.lock()
	defer m.mu.Unlock()

	cur, ok := m.leases[key]
	if !ok || !now.Before(cur.expires) || string(cur.value) != holder {
		return false, nil
	}

	cur.expires = now.Add(ttl)
	m.leases[key] = cur

	return true, nil
}

// ReleaseLease implements core.Store.
func (m *Memory) ReleaseLease(_ context.Context, key, holder string) error {
	m.lock()
	defer m.mu.Unlock()

	if cur, ok := m.leases[key]; ok && string(cur.value) == holder {
		delete(m.leases, key)
	}

	return nil
}

// Revoked implements core.Store.
func (m *Memory) Revoked(_ context.Context, key string) (bool, error) {
	now := m.lock()
	defer m.mu.Unlock()

	until, ok := m.revoked[key]

	return ok && now.Before(until), nil
}

// Revoke implements core.Store. A revocation is never shortened.
func (m *Memory) Revoke(_ context.Context, key string, ttl time.Duration) error {
	now := m.lock()
	defer m.mu.Unlock()

	if ttl <= 0 {
		return nil
	}

	until := now.Add(ttl)

	cur, ok := m.revoked[key]
	if ok && cur.After(until) {
		return nil
	}

	if !ok {
		err := m.room(func() int { return len(m.revoked) }, now)
		if err != nil {
			return err
		}
	}

	m.revoked[key] = until

	return nil
}

// Allow implements core.Store. perSecond <= 0 means no limit.
func (m *Memory) Allow(_ context.Context, key string, perSecond float64, burst int) (bool, time.Duration, error) {
	if perSecond <= 0 {
		return true, 0, nil
	}

	interval, tolerance := gcra(perSecond, burst)

	now := m.lock()
	defer m.mu.Unlock()

	tat, ok := m.buckets[key]
	if !ok || tat.Before(now) {
		tat = now
	}

	if wait := tat.Sub(now) - tolerance; wait > 0 {
		return false, wait, nil
	}

	if !ok {
		err := m.room(func() int { return len(m.buckets) }, now)
		if err != nil {
			return false, 0, err
		}
	}

	m.buckets[key] = tat.Add(interval)

	return true, 0, nil
}

// Ping implements core.Store.
func (*Memory) Ping(context.Context) error { return nil }

var _ core.Store = (*Memory)(nil)

package coretest

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

// Store is a core.Store in process memory with the semantics of the contract.
// Fail makes every method return an Unavailable error, to test failing closed.
type Store struct {
	mu      sync.Mutex
	Fail    bool
	Now     func() time.Time
	records map[string]*core.Record // kind/id
	names   map[string]string       // owner/kind/name -> id
	held    map[string]int          // quotaKey/kind -> slots
	once    map[string]onceVal
	leases  map[string]onceVal
	revoked map[string]time.Time
	buckets map[string]time.Time
}

type onceVal struct {
	value   []byte
	expires time.Time
}

// NewStore returns an empty store.
func NewStore() *Store {
	return &Store{
		Now:     time.Now,
		records: map[string]*core.Record{},
		names:   map[string]string{},
		held:    map[string]int{},
		once:    map[string]onceVal{},
		leases:  map[string]onceVal{},
		revoked: map[string]time.Time{},
		buckets: map[string]time.Time{},
	}
}

func (s *Store) down() error {
	if s.Fail {
		return core.Unavailable("state store unavailable", time.Second, nil)
	}

	return nil
}

func clone(r *core.Record) *core.Record {
	c := *r
	c.Downstream = maps.Clone(r.Downstream)
	c.Meta = maps.Clone(r.Meta)

	return &c
}

// Held returns the quota slots held for a quota key and kind.
func (s *Store) Held(quotaKey, kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.held[quotaKey+"/"+kind]
}

// Reserve implements core.Store.
func (s *Store) Reserve(_ context.Context, rec *core.Record, limit int) (*core.Record, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.down()
	if err != nil {
		return nil, false, err
	}

	nameKey := rec.OwnerKey + "/" + rec.Kind + "/" + rec.Name
	if rec.Name != "" {
		if id, ok := s.names[nameKey]; ok {
			return clone(s.records[rec.Kind+"/"+id]), false, nil
		}
	}

	slot := rec.QuotaKey + "/" + rec.Kind
	if limit > 0 && s.held[slot] >= limit {
		return nil, false, core.Quota("quota exceeded", 30*time.Second)
	}

	s.held[slot]++
	rec.State = core.StateCreating
	rec.QuotaHeld = true
	rec.Version = 1
	s.records[rec.Kind+"/"+rec.ID] = clone(rec)

	if rec.Name != "" {
		s.names[nameKey] = rec.ID
	}

	return clone(rec), true, nil
}

// Get implements core.Store.
func (s *Store) Get(_ context.Context, ownerKey, kind, id string) (*core.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.down()
	if err != nil {
		return nil, err
	}

	r, ok := s.records[kind+"/"+id]
	if !ok || r.OwnerKey != ownerKey {
		return nil, core.NotFound(kind)
	}

	return clone(r), nil
}

// List implements core.Store.
func (s *Store) List(_ context.Context, ownerKey, kind string) ([]*core.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.down()
	if err != nil {
		return nil, err
	}

	var out []*core.Record

	for _, r := range s.records {
		if r.OwnerKey == ownerKey && r.Kind == kind && r.State != core.StateStopped {
			out = append(out, clone(r))
		}
	}

	return out, nil
}

// Update implements core.Store.
func (s *Store) Update(_ context.Context, rec *core.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.down()
	if err != nil {
		return err
	}

	cur, ok := s.records[rec.Kind+"/"+rec.ID]
	if !ok || cur.OwnerKey != rec.OwnerKey {
		return core.NotFound(rec.Kind)
	}

	if cur.Version != rec.Version {
		return core.Conflict("stale version")
	}

	rec.Version++
	rec.UpdatedAt = s.Now()
	// The quota flag is owned by Reserve and Release.
	rec.QuotaHeld = cur.QuotaHeld

	// Like the real stores: activity recorded by Touch since the caller
	// read the record is kept.
	if cur.LastActive.After(rec.LastActive) {
		rec.LastActive = cur.LastActive
	}

	s.records[rec.Kind+"/"+rec.ID] = clone(rec)

	return nil
}

// Release implements core.Store.
func (s *Store) Release(_ context.Context, rec *core.Record, forget bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.down()
	if err != nil {
		return err
	}

	cur, ok := s.records[rec.Kind+"/"+rec.ID]
	if !ok {
		rec.QuotaHeld = false

		return nil
	}

	if cur.QuotaHeld {
		cur.QuotaHeld = false
		s.held[cur.QuotaKey+"/"+cur.Kind]--
	}

	rec.QuotaHeld = false

	if forget {
		delete(s.records, rec.Kind+"/"+rec.ID)
		delete(s.names, cur.OwnerKey+"/"+cur.Kind+"/"+cur.Name)
	}

	return nil
}

// Touch implements core.Store.
func (s *Store) Touch(_ context.Context, ownerKey, kind, id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if r, ok := s.records[kind+"/"+id]; ok && r.OwnerKey == ownerKey {
		r.LastActive = at
	}

	return s.down()
}

// Due implements core.Store.
func (s *Store) Due(_ context.Context, kind string, now time.Time, limit int) ([]*core.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.down()
	if err != nil {
		return nil, err
	}

	var out []*core.Record

	for _, r := range s.records {
		if r.Kind != kind || len(out) >= limit {
			continue
		}

		due := false

		switch r.State {
		case core.StateStopped:
			due = now.After(r.RetainUntil)
		case core.StateCreating:
			due = now.After(r.CreateDeadline)
		case core.StateStopping:
			due = true
		case core.StateReady:
			due = now.After(r.ExpiresAt) || (r.IdleTimeout > 0 && now.Sub(r.LastActive) > r.IdleTimeout) ||
				(!r.WakeAt.IsZero() && now.After(r.WakeAt))
		}

		if due {
			out = append(out, clone(r))
		}
	}

	return out, nil
}

// Purge implements core.Store.
func (s *Store) Purge(_ context.Context, rec *core.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	cur, ok := s.records[rec.Kind+"/"+rec.ID]
	if ok && cur.State == core.StateStopped {
		delete(s.records, rec.Kind+"/"+rec.ID)
		delete(s.names, cur.OwnerKey+"/"+cur.Kind+"/"+cur.Name)
	}

	return s.down()
}

// PutOnce implements core.Store.
func (s *Store) PutOnce(_ context.Context, key string, value []byte, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.once[key] = onceVal{value: value, expires: s.Now().Add(ttl)}

	return s.down()
}

// TakeOnce implements core.Store.
func (s *Store) TakeOnce(ctx context.Context, key string) ([]byte, error) {
	v, err := s.PeekOnce(ctx, key)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.once[key]; !ok {
		return nil, core.NotFound("ticket")
	}

	delete(s.once, key)

	return v, nil
}

// PeekOnce implements core.Store.
func (s *Store) PeekOnce(_ context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.down()
	if err != nil {
		return nil, err
	}

	v, ok := s.once[key]
	if !ok || !s.Now().Before(v.expires) {
		delete(s.once, key)

		return nil, core.NotFound("ticket")
	}

	return v.value, nil
}

// AcquireLease implements core.Store.
func (s *Store) AcquireLease(_ context.Context, key, holder string, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.down()
	if err != nil {
		return false, err
	}

	cur, ok := s.leases[key]
	if ok && s.Now().Before(cur.expires) && string(cur.value) != holder {
		return false, nil
	}

	s.leases[key] = onceVal{value: []byte(holder), expires: s.Now().Add(ttl)}

	return true, nil
}

// RenewLease implements core.Store.
func (s *Store) RenewLease(_ context.Context, key, holder string, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.down()
	if err != nil {
		return false, err
	}

	cur, ok := s.leases[key]
	if !ok || !s.Now().Before(cur.expires) || string(cur.value) != holder {
		return false, nil
	}

	s.leases[key] = onceVal{value: []byte(holder), expires: s.Now().Add(ttl)}

	return true, nil
}

// ReleaseLease implements core.Store.
func (s *Store) ReleaseLease(_ context.Context, key, holder string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if cur, ok := s.leases[key]; ok && string(cur.value) == holder {
		delete(s.leases, key)
	}

	return s.down()
}

// Revoked implements core.Store.
func (s *Store) Revoked(_ context.Context, key string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.down()
	if err != nil {
		return false, err
	}

	until, ok := s.revoked[key]

	return ok && s.Now().Before(until), nil
}

// Revoke implements core.Store.
func (s *Store) Revoke(_ context.Context, key string, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.revoked[key] = s.Now().Add(ttl)

	return s.down()
}

// Allow implements core.Store: one token per 1/perSecond, no burst memory.
func (s *Store) Allow(_ context.Context, key string, perSecond float64, _ int) (bool, time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	err := s.down()
	if err != nil {
		return false, 0, err
	}

	if perSecond <= 0 {
		return true, 0, nil
	}

	now := s.Now()
	if next, ok := s.buckets[key]; ok && now.Before(next) {
		return false, next.Sub(now), nil
	}

	s.buckets[key] = now.Add(time.Duration(float64(time.Second) / perSecond))

	return true, 0, nil
}

// Ping implements core.Store.
func (s *Store) Ping(context.Context) error { return s.down() }

var _ core.Store = (*Store)(nil)

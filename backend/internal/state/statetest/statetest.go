// Package statetest is the conformance suite of core.Store. Every
// implementation runs it: the two production stores of package state against
// process memory, an embedded Redis and a real one, and the test fake of
// package coretest.
//
// The suite only uses the core.Store interface. It reads the number of quota
// slots held by probing Reserve with increasing limits.
package statetest

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	// ttl is the lifetime of the expiring values in the suite and past is
	// what the suite waits to be sure one has expired. They are large enough
	// for a real Redis reached over a network when the wait is a real sleep.
	ttl  = 500 * time.Millisecond
	past = 700 * time.Millisecond

	workers = 32
)

type options struct {
	advance func(core.Store, time.Duration)
	skip    map[string]string
}

// Option adjusts the suite to a store.
type Option func(*options)

// WithAdvance tells the suite how to let time pass for a store whose clock is
// not the wall clock. The default sleeps.
func WithAdvance(advance func(s core.Store, d time.Duration)) Option {
	return func(o *options) { o.advance = advance }
}

// WithSkip skips one case, named as in the test output below the suite's
// root ("Allow/Burst"), giving the reason. It documents a known divergence of
// a store that is not expected to pass that case.
func WithSkip(name, reason string) Option {
	return func(o *options) { o.skip[name] = reason }
}

type suite struct {
	newStore func() core.Store
	opts     options
}

// Run runs the suite. newStore returns a new, empty store on every call (or
// one that shares nothing visible with the stores returned before).
func Run(t *testing.T, newStore func() core.Store, opts ...Option) {
	t.Helper()

	s := &suite{
		newStore: newStore,
		opts: options{
			advance: func(_ core.Store, d time.Duration) { time.Sleep(d) },
			skip:    map[string]string{},
		},
	}
	for _, opt := range opts {
		opt(&s.opts)
	}

	groups := []struct {
		name  string
		cases []testCase
	}{
		{"Reserve", reserveCases},
		{"Get", getCases},
		{"Update", updateCases},
		{"Release", releaseCases},
		{"Touch", touchCases},
		{"Due", dueCases},
		{"Purge", purgeCases},
		{"Once", onceCases},
		{"Lease", leaseCases},
		{"Revoke", revokeCases},
		{"Allow", allowCases},
		{"Ping", pingCases},
	}

	for _, g := range groups {
		t.Run(g.name, func(t *testing.T) {
			t.Parallel()

			for _, c := range g.cases {
				t.Run(c.name, func(t *testing.T) {
					t.Parallel()

					if reason, ok := s.opts.skip[g.name+"/"+c.name]; ok {
						t.Skip("known divergence: " + reason)
					}

					c.run(t, &env{t: t, ctx: t.Context(), s: s.newStore(), suite: s})
				})
			}
		})
	}
}

type testCase struct {
	name string
	run  func(t *testing.T, e *env)
}

// env is one case's store and helpers.
type env struct {
	t     *testing.T
	ctx   context.Context //nolint:containedctx // test helper
	s     core.Store
	suite *suite
}

func (e *env) advance(d time.Duration) { e.suite.opts.advance(e.s, d) }

// rec returns a new record of a box for owner under quota, alive for an hour.
func rec(owner, quota, name string) *core.Record {
	now := time.Now()

	return &core.Record{
		ID:             core.NewID(),
		Kind:           core.RecordBox,
		OwnerKey:       owner,
		QuotaKey:       quota,
		Name:           name,
		Environment:    "python",
		ParamsHash:     "hash-1",
		Downstream:     map[string]string{"client_token": core.NewID()},
		CreatedAt:      now,
		UpdatedAt:      now,
		CreateDeadline: now.Add(time.Minute),
		ExpiresAt:      now.Add(time.Hour),
		LastActive:     now,
	}
}

func (e *env) reserve(r *core.Record, limit int) *core.Record {
	e.t.Helper()

	got, created, err := e.s.Reserve(e.ctx, r, limit)
	if err != nil || !created {
		e.t.Fatalf("Reserve: created=%v err=%v, want a new record", created, err)
	}

	return got
}

func (e *env) get(r *core.Record) *core.Record {
	e.t.Helper()

	got, err := e.s.Get(e.ctx, r.OwnerKey, r.Kind, r.ID)
	if err != nil {
		e.t.Fatalf("Get: %v", err)
	}

	return got
}

// update changes the stored record through fn and returns the new version.
func (e *env) update(r *core.Record, fn func(*core.Record)) *core.Record {
	e.t.Helper()

	cur := e.get(r)
	fn(cur)

	err := e.s.Update(e.ctx, cur)
	if err != nil {
		e.t.Fatalf("Update: %v", err)
	}

	return cur
}

func (e *env) setState(r *core.Record, st core.State) *core.Record {
	e.t.Helper()

	return e.update(r, func(c *core.Record) { c.State = st })
}

// held returns the slots held for a quota key and a kind: the largest limit
// at which a probe reservation is still refused.
func (e *env) held(quota, kind string) int {
	e.t.Helper()

	for limit := 1; limit <= 4*workers; limit++ {
		probe := rec("probe-"+core.NewID(), quota, "")
		probe.Kind = kind

		_, created, err := e.s.Reserve(e.ctx, probe, limit)
		if core.IsCode(err, core.CodeQuota) {
			continue
		}

		if err != nil || !created {
			e.t.Fatalf("probe Reserve: created=%v err=%v", created, err)
		}

		err = e.s.Release(e.ctx, probe, true)
		if err != nil {
			e.t.Fatalf("probe Release: %v", err)
		}

		return limit - 1
	}

	e.t.Fatalf("more than %d slots held", 4*workers)

	return 0
}

func (e *env) wantHeld(quota string, want int) {
	e.t.Helper()

	if got := e.held(quota, core.RecordBox); got != want {
		e.t.Fatalf("slots held for %s: %d, want %d", quota, got, want)
	}
}

func wantCode(t *testing.T, err error, code core.Code, what string) {
	t.Helper()

	if !core.IsCode(err, code) {
		t.Fatalf("%s: err=%v, want code %d", what, err, code)
	}
}

func ids(recs []*core.Record) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.ID)
	}

	slices.Sort(out)

	return out
}

// parallel runs fn in n goroutines that start together.
func parallel(n int, fn func(i int)) {
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
	)

	for i := range n {
		wg.Go(func() {
			<-start
			fn(i)
		})
	}

	close(start)
	wg.Wait()
}

var reserveCases = []testCase{
	{"CreatesRecord", func(t *testing.T, e *env) {
		in := rec("owner-a", "quota-1", "main")
		in.State = core.StateReady // Reserve decides the state, not the caller.
		in.Version = 7
		in.Meta = map[string]string{"k": "v"}

		got := e.reserve(in, 1)
		if got.State != core.StateCreating || !got.QuotaHeld || got.Version != 1 {
			t.Fatalf("returned record: state=%s held=%v version=%d", got.State, got.QuotaHeld, got.Version)
		}

		if in.State != core.StateCreating || !in.QuotaHeld || in.Version != 1 {
			t.Fatalf("caller's record not brought up to date: state=%s held=%v version=%d", in.State, in.QuotaHeld, in.Version)
		}

		stored := e.get(in)
		if stored.ID != in.ID || stored.Name != "main" || stored.OwnerKey != "owner-a" || stored.QuotaKey != "quota-1" ||
			stored.Environment != "python" || stored.ParamsHash != "hash-1" || stored.Meta["k"] != "v" ||
			stored.Downstream["client_token"] != in.Downstream["client_token"] ||
			!stored.ExpiresAt.Equal(in.ExpiresAt) || !stored.CreateDeadline.Equal(in.CreateDeadline) {
			t.Fatalf("stored record differs: %+v", stored)
		}

		e.wantHeld("quota-1", 1)
	}},
	{"ReturnedRecordIsACopy", func(t *testing.T, e *env) {
		in := rec("owner-a", "quota-1", "")
		got := e.reserve(in, 0)
		got.Downstream["client_token"] = "changed"
		in.Downstream["client_token"] = "changed"

		if e.get(in).Downstream["client_token"] == "changed" {
			t.Fatal("the store shares maps with its callers")
		}
	}},
	{"ExistingNameWins", func(t *testing.T, e *env) {
		first := e.reserve(rec("owner-a", "quota-1", "main"), 1)

		again := rec("owner-a", "quota-1", "main")
		again.ParamsHash = "hash-2"

		got, created, err := e.s.Reserve(e.ctx, again, 1)
		if err != nil || created || got == nil || got.ID != first.ID || got.ParamsHash != "hash-1" {
			t.Fatalf("second Reserve: got=%+v created=%v err=%v, want the first record", got, created, err)
		}

		_, err = e.s.Get(e.ctx, "owner-a", core.RecordBox, again.ID)
		wantCode(t, err, core.CodeNotFound, "Get of the losing id")
		e.wantHeld("quota-1", 1)
	}},
	{"ExistingNameWinsOverQuota", func(t *testing.T, e *env) {
		first := e.reserve(rec("owner-a", "quota-1", "main"), 1)

		// The quota is full: another name is refused, the same name is not.
		_, _, err := e.s.Reserve(e.ctx, rec("owner-a", "quota-1", "other"), 1)
		wantCode(t, err, core.CodeQuota, "Reserve of another name")

		got, created, err := e.s.Reserve(e.ctx, rec("owner-a", "quota-1", "main"), 1)
		if err != nil || created || got.ID != first.ID {
			t.Fatalf("same name with a full quota: got=%+v created=%v err=%v", got, created, err)
		}
	}},
	{"ExistingNameWinsInAnyState", func(t *testing.T, e *env) {
		first := e.reserve(rec("owner-a", "quota-1", "main"), 0)
		e.update(first, func(c *core.Record) {
			c.State = core.StateStopped
			c.RetainUntil = time.Now().Add(time.Hour)
		})

		if err := e.s.Release(e.ctx, e.get(first), false); err != nil {
			t.Fatalf("Release: %v", err)
		}

		got, created, err := e.s.Reserve(e.ctx, rec("owner-a", "quota-1", "main"), 0)
		if err != nil || created || got.ID != first.ID || got.State != core.StateStopped {
			t.Fatalf("Reserve of a retained name: got=%+v created=%v err=%v", got, created, err)
		}

		e.wantHeld("quota-1", 0)
	}},
	{"NameIsPerOwnerAndKind", func(t *testing.T, e *env) {
		a := e.reserve(rec("owner-a", "quota-1", "main"), 0)
		b := e.reserve(rec("owner-b", "quota-1", "main"), 0)

		browser := rec("owner-a", "quota-1", "main")
		browser.Kind = core.RecordBrowser
		c := e.reserve(browser, 0)

		if a.ID == b.ID || a.ID == c.ID {
			t.Fatal("a name was shared across owners or kinds")
		}
	}},
	{"UnnamedAlwaysCreates", func(t *testing.T, e *env) {
		a := e.reserve(rec("owner-a", "quota-1", ""), 0)
		b := e.reserve(rec("owner-a", "quota-1", ""), 0)

		if a.ID == b.ID {
			t.Fatal("two unnamed reservations share a record")
		}

		e.wantHeld("quota-1", 2)
	}},
	{"QuotaLimit", func(t *testing.T, e *env) {
		for range 3 {
			e.reserve(rec("owner-a", "quota-1", ""), 3)
		}

		refused := rec("owner-b", "quota-1", "x")
		_, created, err := e.s.Reserve(e.ctx, refused, 3)
		wantCode(t, err, core.CodeQuota, "Reserve over the limit")

		if created {
			t.Fatal("created over the limit")
		}

		if core.AsError(err).RetryAfter <= 0 {
			t.Fatal("a Quota error needs a retry hint")
		}

		// A refused reservation leaves nothing behind: not the record, not
		// the name.
		_, err = e.s.Get(e.ctx, "owner-b", core.RecordBox, refused.ID)
		wantCode(t, err, core.CodeNotFound, "Get of a refused record")
		e.wantHeld("quota-1", 3)

		got := e.reserve(rec("owner-b", "quota-1", "x"), 4)
		if got.ID == refused.ID {
			t.Fatal("the refused reservation kept the name")
		}
	}},
	{"QuotaIsPerQuotaKeyAndKind", func(t *testing.T, e *env) {
		e.reserve(rec("owner-a", "quota-1", ""), 1)
		e.reserve(rec("owner-a", "quota-2", ""), 1)

		browser := rec("owner-a", "quota-1", "")
		browser.Kind = core.RecordBrowser
		e.reserve(browser, 1)

		if got := e.held("quota-1", core.RecordBrowser); got != 1 {
			t.Fatalf("browser slots: %d, want 1", got)
		}

		e.wantHeld("quota-1", 1)
		e.wantHeld("quota-2", 1)
	}},
	{"QuotaIsSharedByOwners", func(t *testing.T, e *env) {
		e.reserve(rec("owner-a", "quota-1", ""), 2)
		e.reserve(rec("owner-b", "quota-1", ""), 2)

		_, _, err := e.s.Reserve(e.ctx, rec("owner-c", "quota-1", ""), 2)
		wantCode(t, err, core.CodeQuota, "third owner under a limit of 2")
	}},
	{"Unlimited", func(t *testing.T, e *env) {
		for _, limit := range []int{0, -1} {
			for range 5 {
				e.reserve(rec("owner-a", "quota-1", ""), limit)
			}
		}

		e.wantHeld("quota-1", 10)
	}},
	{"ConcurrentSameName", func(t *testing.T, e *env) {
		var (
			created atomic.Int32
			mu      sync.Mutex
			seen    = map[string]bool{}
		)

		parallel(workers, func(int) {
			got, isNew, err := e.s.Reserve(e.ctx, rec("owner-a", "quota-1", "main"), 5)
			if err != nil {
				t.Errorf("Reserve: %v", err)

				return
			}

			if isNew {
				created.Add(1)
			}

			mu.Lock()
			seen[got.ID] = true
			mu.Unlock()
		})

		if created.Load() != 1 || len(seen) != 1 {
			t.Fatalf("created %d records with %d ids, want 1 and 1", created.Load(), len(seen))
		}

		e.wantHeld("quota-1", 1)

		list, err := e.s.List(e.ctx, "owner-a", core.RecordBox)
		if err != nil || len(list) != 1 {
			t.Fatalf("List: %d records, err=%v", len(list), err)
		}
	}},
	{"ConcurrentQuota", func(t *testing.T, e *env) {
		const limit = 7

		var created, refused atomic.Int32

		parallel(workers, func(i int) {
			_, isNew, err := e.s.Reserve(e.ctx, rec(fmt.Sprintf("owner-%d", i%4), "quota-1", ""), limit)

			switch {
			case err == nil && isNew:
				created.Add(1)
			case core.IsCode(err, core.CodeQuota):
				refused.Add(1)
			default:
				t.Errorf("Reserve: created=%v err=%v", isNew, err)
			}
		})

		if created.Load() != limit || refused.Load() != workers-limit {
			t.Fatalf("created %d, refused %d; want %d and %d", created.Load(), refused.Load(), limit, workers-limit)
		}

		e.wantHeld("quota-1", limit)
	}},
}

var getCases = []testCase{
	{"OtherOwnerIsNotFound", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)

		_, err := e.s.Get(e.ctx, "owner-b", core.RecordBox, r.ID)
		wantCode(t, err, core.CodeNotFound, "Get by another owner")

		_, err = e.s.Get(e.ctx, "owner-a", core.RecordBrowser, r.ID)
		wantCode(t, err, core.CodeNotFound, "Get under another kind")

		_, err = e.s.Get(e.ctx, "owner-a", core.RecordBox, core.NewID())
		wantCode(t, err, core.CodeNotFound, "Get of an unknown id")
	}},
	{"List", func(t *testing.T, e *env) {
		a1 := e.reserve(rec("owner-a", "quota-1", "one"), 0)
		a2 := e.reserve(rec("owner-a", "quota-1", ""), 0)
		a3 := e.reserve(rec("owner-a", "quota-1", "three"), 0)
		e.reserve(rec("owner-b", "quota-1", "one"), 0)

		browser := rec("owner-a", "quota-1", "")
		browser.Kind = core.RecordBrowser
		e.reserve(browser, 0)

		e.setState(a2, core.StateReady)
		e.setState(a3, core.StateStopped)

		list, err := e.s.List(e.ctx, "owner-a", core.RecordBox)
		if err != nil {
			t.Fatalf("List: %v", err)
		}

		if want := ids([]*core.Record{a1, a2}); !slices.Equal(ids(list), want) {
			t.Fatalf("List: %v, want %v (not stopped, own, of the kind)", ids(list), want)
		}

		none, err := e.s.List(e.ctx, "owner-c", core.RecordBox)
		if err != nil || len(none) != 0 {
			t.Fatalf("List of an owner without records: %d, err=%v", len(none), err)
		}
	}},
}

var updateCases = []testCase{
	{"WritesAndBumpsVersion", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)
		r.State = core.StateReady
		r.Downstream["session_id"] = "s-1"

		if err := e.s.Update(e.ctx, r); err != nil {
			t.Fatalf("Update: %v", err)
		}

		if r.Version != 2 {
			t.Fatalf("version after Update: %d, want 2", r.Version)
		}

		got := e.get(r)
		if got.State != core.StateReady || got.Version != 2 || got.Downstream["session_id"] != "s-1" {
			t.Fatalf("stored after Update: %+v", got)
		}

		// The caller's record is current: a second update needs no re-read.
		r.Meta = map[string]string{"k": "v"}
		if err := e.s.Update(e.ctx, r); err != nil {
			t.Fatalf("second Update: %v", err)
		}

		if got := e.get(r); got.Version != 3 || got.Meta["k"] != "v" {
			t.Fatalf("stored after second Update: %+v", got)
		}
	}},
	{"StaleIsConflict", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)
		stale := e.get(r)

		e.setState(r, core.StateStopping)

		// A late success of the creation must not bring the record back.
		stale.State = core.StateReady
		err := e.s.Update(e.ctx, stale)
		wantCode(t, err, core.CodeConflict, "stale Update")

		if got := e.get(r); got.State != core.StateStopping || got.Version != 2 {
			t.Fatalf("a stale Update changed the record: state=%s version=%d", got.State, got.Version)
		}

		if stale.Version != 1 {
			t.Fatalf("a failed Update changed the caller's version to %d", stale.Version)
		}
	}},
	{"ConcurrentOneWins", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)

		var won, lost atomic.Int32

		parallel(workers, func(i int) {
			c := *r
			c.Meta = map[string]string{"writer": fmt.Sprint(i)}

			err := e.s.Update(e.ctx, &c)

			switch {
			case err == nil:
				won.Add(1)
			case core.IsCode(err, core.CodeConflict):
				lost.Add(1)
			default:
				t.Errorf("Update: %v", err)
			}
		})

		if won.Load() != 1 || lost.Load() != workers-1 {
			t.Fatalf("%d writers won, %d lost; want 1 and %d", won.Load(), lost.Load(), workers-1)
		}

		if got := e.get(r); got.Version != 2 {
			t.Fatalf("version: %d, want 2", got.Version)
		}
	}},
	{"CannotChangeQuotaFlag", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)

		// Clearing the flag in an update frees nothing.
		r.QuotaHeld = false
		if err := e.s.Update(e.ctx, r); err != nil {
			t.Fatalf("Update: %v", err)
		}

		if !r.QuotaHeld || !e.get(r).QuotaHeld {
			t.Fatal("Update cleared the quota flag")
		}

		e.wantHeld("quota-1", 1)

		// Setting it again after a release takes nothing.
		if err := e.s.Release(e.ctx, r, false); err != nil {
			t.Fatalf("Release: %v", err)
		}

		r = e.get(r)
		r.QuotaHeld = true

		if err := e.s.Update(e.ctx, r); err != nil {
			t.Fatalf("Update: %v", err)
		}

		if r.QuotaHeld || e.get(r).QuotaHeld {
			t.Fatal("Update set the quota flag")
		}

		e.wantHeld("quota-1", 0)
	}},
	{"OtherOwnerOrMissingIsNotFound", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)

		foreign := *r
		foreign.OwnerKey = "owner-b"
		foreign.State = core.StateStopped
		wantCode(t, e.s.Update(e.ctx, &foreign), core.CodeNotFound, "Update by another owner")

		if got := e.get(r); got.State != core.StateCreating || got.Version != 1 {
			t.Fatalf("another owner's Update changed the record: %+v", got)
		}

		wantCode(t, e.s.Update(e.ctx, rec("owner-a", "quota-1", "")), core.CodeNotFound, "Update of an unknown id")
	}},
}

var releaseCases = []testCase{
	{"TwiceDecrementsOnce", func(t *testing.T, e *env) {
		a := e.reserve(rec("owner-a", "quota-1", "a"), 0)
		e.reserve(rec("owner-a", "quota-1", "b"), 0)

		stale := e.get(a) // a second replica's copy, still saying held

		if err := e.s.Release(e.ctx, a, false); err != nil {
			t.Fatalf("Release: %v", err)
		}

		if a.QuotaHeld {
			t.Fatal("Release left QuotaHeld set on the caller's record")
		}

		e.wantHeld("quota-1", 1)

		for _, r := range []*core.Record{a, stale} {
			if err := e.s.Release(e.ctx, r, false); err != nil {
				t.Fatalf("repeated Release: %v", err)
			}
		}

		e.wantHeld("quota-1", 1)

		// The record and its name stay.
		got := e.get(a)
		if got.QuotaHeld {
			t.Fatal("stored record still says held")
		}

		_, created, err := e.s.Reserve(e.ctx, rec("owner-a", "quota-1", "a"), 0)
		if err != nil || created {
			t.Fatalf("the name was freed by a plain Release: created=%v err=%v", created, err)
		}
	}},
	{"ConcurrentDecrementsOnce", func(t *testing.T, e *env) {
		a := e.reserve(rec("owner-a", "quota-1", "a"), 0)
		e.reserve(rec("owner-a", "quota-1", "b"), 0)
		e.reserve(rec("owner-a", "quota-1", "c"), 0)

		parallel(workers, func(int) {
			c := *a

			if err := e.s.Release(e.ctx, &c, false); err != nil {
				t.Errorf("Release: %v", err)
			}
		})

		e.wantHeld("quota-1", 2)
	}},
	{"RecordStaysUpdatable", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "a"), 0)

		if err := e.s.Release(e.ctx, r, false); err != nil {
			t.Fatalf("Release: %v", err)
		}

		// The record a caller holds after Release needs no re-read.
		r.State = core.StateStopped
		r.RetainUntil = time.Now().Add(time.Hour)

		if err := e.s.Update(e.ctx, r); err != nil {
			t.Fatalf("Update after Release: %v", err)
		}

		if got := e.get(r); got.State != core.StateStopped || got.QuotaHeld {
			t.Fatalf("stored: state=%s held=%v", got.State, got.QuotaHeld)
		}
	}},
	{"ForgetFreesNameAndRecord", func(t *testing.T, e *env) {
		a := e.reserve(rec("owner-a", "quota-1", "main"), 1)

		if err := e.s.Release(e.ctx, a, true); err != nil {
			t.Fatalf("Release(forget): %v", err)
		}

		_, err := e.s.Get(e.ctx, "owner-a", core.RecordBox, a.ID)
		wantCode(t, err, core.CodeNotFound, "Get of a forgotten record")
		e.wantHeld("quota-1", 0)

		// Repeating it is harmless.
		if err := e.s.Release(e.ctx, a, true); err != nil {
			t.Fatalf("repeated Release(forget): %v", err)
		}

		e.wantHeld("quota-1", 0)

		b := e.reserve(rec("owner-a", "quota-1", "main"), 1)
		if b.ID == a.ID {
			t.Fatal("the new record has the forgotten id")
		}

		list, err := e.s.List(e.ctx, "owner-a", core.RecordBox)
		if err != nil || len(list) != 1 || list[0].ID != b.ID {
			t.Fatalf("List after forget: %v, err=%v", ids(list), err)
		}

		due, err := e.s.Due(e.ctx, core.RecordBox, time.Now().Add(100*time.Hour), 10)
		if err != nil || len(due) != 1 || due[0].ID != b.ID {
			t.Fatalf("Due after forget: %v, err=%v", ids(due), err)
		}
	}},
	{"ForgetAfterReleaseDecrementsOnce", func(t *testing.T, e *env) {
		a := e.reserve(rec("owner-a", "quota-1", "a"), 0)
		e.reserve(rec("owner-a", "quota-1", "b"), 0)

		stale := e.get(a)

		if err := e.s.Release(e.ctx, a, false); err != nil {
			t.Fatalf("Release: %v", err)
		}

		if err := e.s.Release(e.ctx, stale, true); err != nil {
			t.Fatalf("Release(forget): %v", err)
		}

		e.wantHeld("quota-1", 1)
	}},
	{"StaleForgetDoesNotFreeANewHolderOfTheName", func(t *testing.T, e *env) {
		a := e.reserve(rec("owner-a", "quota-1", "main"), 0)
		stale := e.get(a)

		if err := e.s.Release(e.ctx, a, true); err != nil {
			t.Fatalf("Release(forget): %v", err)
		}

		b := e.reserve(rec("owner-a", "quota-1", "main"), 0)

		// A late forget of the old id must not touch the new record.
		if err := e.s.Release(e.ctx, stale, true); err != nil {
			t.Fatalf("late Release(forget): %v", err)
		}

		got, created, err := e.s.Reserve(e.ctx, rec("owner-a", "quota-1", "main"), 0)
		if err != nil || created || got.ID != b.ID {
			t.Fatalf("the name no longer points to the new record: created=%v err=%v", created, err)
		}

		e.wantHeld("quota-1", 1)
	}},
}

var touchCases = []testCase{
	{"RecordsActivity", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)
		at := time.Now().Add(10 * time.Minute).Truncate(time.Millisecond)

		if err := e.s.Touch(e.ctx, "owner-a", core.RecordBox, r.ID, at); err != nil {
			t.Fatalf("Touch: %v", err)
		}

		got := e.get(r)
		if !got.LastActive.Equal(at) {
			t.Fatalf("LastActive: %v, want %v", got.LastActive, at)
		}

		if got.Version != 1 {
			t.Fatalf("Touch changed the version to %d", got.Version)
		}

		// A reader that loaded the record before the touch can still update.
		r.State = core.StateReady
		if err := e.s.Update(e.ctx, r); err != nil {
			t.Fatalf("Update after Touch: %v", err)
		}
	}},
	{"OtherOwnerOrMissingChangesNothing", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)
		at := time.Now().Add(10 * time.Minute)

		if err := e.s.Touch(e.ctx, "owner-b", core.RecordBox, r.ID, at); err != nil {
			t.Fatalf("Touch by another owner: %v", err)
		}

		if err := e.s.Touch(e.ctx, "owner-a", core.RecordBox, core.NewID(), at); err != nil {
			t.Fatalf("Touch of an unknown id: %v", err)
		}

		if got := e.get(r); !got.LastActive.Before(at.Add(-time.Minute)) {
			t.Fatalf("another owner's Touch moved LastActive to %v", got.LastActive)
		}
	}},
}

func (e *env) due(now time.Time) []string {
	e.t.Helper()

	recs, err := e.s.Due(e.ctx, core.RecordBox, now, 100)
	if err != nil {
		e.t.Fatalf("Due: %v", err)
	}

	return ids(recs)
}

func (e *env) wantDue(now time.Time, what string, want ...*core.Record) {
	e.t.Helper()

	if got := e.due(now); !slices.Equal(got, ids(want)) {
		e.t.Fatalf("Due %s: %v, want %v", what, got, ids(want))
	}
}

var dueCases = []testCase{
	{"Creating", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)

		e.wantDue(r.CreateDeadline.Add(-time.Second), "before the create deadline")
		e.wantDue(r.CreateDeadline.Add(time.Second), "after the create deadline", r)
	}},
	{"ReadyExpires", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)
		e.setState(r, core.StateReady)

		// Ready is no longer judged by the create deadline.
		e.wantDue(r.CreateDeadline.Add(time.Second), "ready, after the create deadline")
		e.wantDue(r.ExpiresAt.Add(-time.Second), "before ExpiresAt")
		e.wantDue(r.ExpiresAt.Add(time.Second), "after ExpiresAt", r)
	}},
	{"ReadyIdle", func(t *testing.T, e *env) {
		in := rec("owner-a", "quota-1", "main")
		in.IdleTimeout = 10 * time.Minute
		r := e.reserve(in, 0)
		e.setState(r, core.StateReady)

		start := r.LastActive
		e.wantDue(start.Add(9*time.Minute), "before the idle timeout")
		e.wantDue(start.Add(11*time.Minute), "after the idle timeout", r)

		// Activity pushes the idle deadline back, but not past ExpiresAt.
		at := start.Add(5 * time.Minute)
		if err := e.s.Touch(e.ctx, "owner-a", core.RecordBox, r.ID, at); err != nil {
			t.Fatalf("Touch: %v", err)
		}

		e.wantDue(start.Add(11*time.Minute), "after a touch, before the new idle deadline")
		e.wantDue(start.Add(16*time.Minute), "after a touch, after the new idle deadline", r)

		if err := e.s.Touch(e.ctx, "owner-a", core.RecordBox, r.ID, r.ExpiresAt.Add(-time.Minute)); err != nil {
			t.Fatalf("Touch: %v", err)
		}

		e.wantDue(r.ExpiresAt.Add(-time.Second), "active until just before ExpiresAt")
		e.wantDue(r.ExpiresAt.Add(time.Second), "active, after ExpiresAt", r)
	}},
	{"ReadyWakes", func(t *testing.T, e *env) {
		in := rec("owner-a", "quota-1", "main")
		in.IdleTimeout = 10 * time.Minute
		r := e.reserve(in, 0)
		e.setState(r, core.StateReady)

		// A ready record is due from WakeAt on, although it is neither
		// expired nor idle, and whatever its activity.
		wake := r.LastActive.Add(4 * time.Minute)
		r = e.update(r, func(c *core.Record) { c.WakeAt = wake })

		e.wantDue(wake.Add(-time.Second), "before WakeAt")
		e.wantDue(wake.Add(time.Second), "after WakeAt", r)

		if err := e.s.Touch(e.ctx, "owner-a", core.RecordBox, r.ID, wake.Add(-time.Minute)); err != nil {
			t.Fatalf("Touch: %v", err)
		}

		e.wantDue(wake.Add(time.Second), "after WakeAt, touched", r)

		// Moved on, it is due at the new instant; cleared, by its limits only.
		later := wake.Add(3 * time.Minute)
		r = e.update(e.get(r), func(c *core.Record) { c.WakeAt = later })
		e.wantDue(wake.Add(time.Second), "after the old WakeAt")
		e.wantDue(later.Add(time.Second), "after the new WakeAt", r)

		r = e.update(e.get(r), func(c *core.Record) { c.WakeAt = time.Time{} })
		e.wantDue(later.Add(time.Second), "WakeAt cleared")
		e.wantDue(r.ExpiresAt.Add(time.Second), "WakeAt cleared, after ExpiresAt", r)

		// A record that is not ready does not wake.
		r = e.update(e.get(r), func(c *core.Record) {
			c.WakeAt = wake
			c.RetainUntil = c.ExpiresAt
		})
		e.setState(r, core.StateStopped)
		e.wantDue(wake.Add(time.Second), "stopped, after WakeAt")
	}},
	{"IdleSurvivesUpdate", func(t *testing.T, e *env) {
		in := rec("owner-a", "quota-1", "main")
		in.IdleTimeout = 10 * time.Minute
		r := e.reserve(in, 0)
		e.setState(r, core.StateReady)

		start := r.LastActive
		stale := e.get(r)

		if err := e.s.Touch(e.ctx, "owner-a", core.RecordBox, r.ID, start.Add(5*time.Minute)); err != nil {
			t.Fatalf("Touch: %v", err)
		}

		// An update from a copy read before the touch must not undo it.
		stale.Meta = map[string]string{"k": "v"}
		if err := e.s.Update(e.ctx, stale); err != nil {
			t.Fatalf("Update: %v", err)
		}

		e.wantDue(start.Add(11*time.Minute), "after touch and update, before the new idle deadline")
		e.wantDue(start.Add(16*time.Minute), "after touch and update, after the new idle deadline", r)
	}},
	{"Stopping", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)
		e.setState(r, core.StateStopping)

		e.wantDue(time.Now(), "stopping", r)
	}},
	{"Stopped", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 0)
		retain := time.Now().Add(30 * time.Minute)

		e.update(r, func(c *core.Record) {
			c.State = core.StateStopped
			c.RetainUntil = retain
		})

		// Stopped is judged by RetainUntil only, not by ExpiresAt.
		e.wantDue(retain.Add(-time.Second), "before RetainUntil")
		e.wantDue(retain.Add(time.Second), "after RetainUntil", r)

		if err := e.s.Release(e.ctx, e.get(r), false); err != nil {
			t.Fatalf("Release: %v", err)
		}

		e.wantDue(retain.Add(-time.Second), "released, before RetainUntil")
		e.wantDue(retain.Add(time.Second), "released, after RetainUntil", r)
	}},
	{"LimitKindAndOwners", func(t *testing.T, e *env) {
		var all []*core.Record

		for i := range 5 {
			r := e.reserve(rec(fmt.Sprintf("owner-%d", i), fmt.Sprintf("quota-%d", i%2), ""), 0)
			all = append(all, e.setState(r, core.StateStopping))
		}

		browser := rec("owner-0", "quota-0", "")
		browser.Kind = core.RecordBrowser
		e.reserve(browser, 0)
		e.reserve(rec("owner-0", "quota-0", "not-due"), 0)

		e.wantDue(time.Now(), "of every owner", all...)

		some, err := e.s.Due(e.ctx, core.RecordBox, time.Now(), 3)
		if err != nil || len(some) != 3 {
			t.Fatalf("Due with limit 3: %d records, err=%v", len(some), err)
		}

		for _, r := range some {
			if r.Kind != core.RecordBox || r.State != core.StateStopping {
				t.Fatalf("Due returned %s in state %s", r.Kind, r.State)
			}
		}

		none, err := e.s.Due(e.ctx, core.RecordBox, time.Now(), 0)
		if err != nil || len(none) != 0 {
			t.Fatalf("Due with limit 0: %d records, err=%v", len(none), err)
		}
	}},
}

var purgeCases = []testCase{
	{"DeletesStoppedAndFreesName", func(t *testing.T, e *env) {
		r := e.reserve(rec("owner-a", "quota-1", "main"), 1)
		e.update(r, func(c *core.Record) {
			c.State = core.StateStopped
			c.RetainUntil = time.Now().Add(-time.Minute)
		})

		if err := e.s.Release(e.ctx, e.get(r), false); err != nil {
			t.Fatalf("Release: %v", err)
		}

		if err := e.s.Purge(e.ctx, e.get(r)); err != nil {
			t.Fatalf("Purge: %v", err)
		}

		_, err := e.s.Get(e.ctx, "owner-a", core.RecordBox, r.ID)
		wantCode(t, err, core.CodeNotFound, "Get of a purged record")
		e.wantDue(time.Now().Add(100*time.Hour), "after Purge")

		// The old id is gone for good; the name gives a new one.
		fresh := e.reserve(rec("owner-a", "quota-1", "main"), 1)
		if fresh.ID == r.ID {
			t.Fatal("the purged id was reused")
		}

		// Repeating the purge of the old record does not touch the new one.
		if err := e.s.Purge(e.ctx, r); err != nil {
			t.Fatalf("repeated Purge: %v", err)
		}

		if got := e.get(fresh); got.ID != fresh.ID {
			t.Fatal("a repeated Purge removed the new record")
		}

		e.wantHeld("quota-1", 1)
	}},
	{"LeavesLiveRecords", func(t *testing.T, e *env) {
		for _, st := range []core.State{core.StateCreating, core.StateReady, core.StateStopping} {
			r := e.reserve(rec("owner-a", "quota-1", "name-"+string(st)), 0)
			if st != core.StateCreating {
				e.setState(r, st)
			}

			_ = e.s.Purge(e.ctx, e.get(r))

			if got := e.get(r); got.State != st {
				t.Fatalf("Purge changed a %s record to %s", st, got.State)
			}
		}

		e.wantHeld("quota-1", 3)
	}},
}

var onceCases = []testCase{
	{"PutPeekTake", func(t *testing.T, e *env) {
		value := []byte{0, 1, 2, 0xff, '\n', 'x'}

		if err := e.s.PutOnce(e.ctx, "k1", value, time.Minute); err != nil {
			t.Fatalf("PutOnce: %v", err)
		}

		for range 2 {
			got, err := e.s.PeekOnce(e.ctx, "k1")
			if err != nil || !slices.Equal(got, value) {
				t.Fatalf("PeekOnce: %v, err=%v", got, err)
			}
		}

		got, err := e.s.TakeOnce(e.ctx, "k1")
		if err != nil || !slices.Equal(got, value) {
			t.Fatalf("TakeOnce: %v, err=%v", got, err)
		}

		_, err = e.s.TakeOnce(e.ctx, "k1")
		wantCode(t, err, core.CodeNotFound, "second TakeOnce")

		_, err = e.s.PeekOnce(e.ctx, "k1")
		wantCode(t, err, core.CodeNotFound, "PeekOnce after TakeOnce")

		_, err = e.s.TakeOnce(e.ctx, "never-put")
		wantCode(t, err, core.CodeNotFound, "TakeOnce of an unknown key")
	}},
	{"KeysAreSeparate", func(t *testing.T, e *env) {
		for _, k := range []string{"a", "b"} {
			if err := e.s.PutOnce(e.ctx, k, []byte(k), time.Minute); err != nil {
				t.Fatalf("PutOnce: %v", err)
			}
		}

		if got, err := e.s.TakeOnce(e.ctx, "a"); err != nil || string(got) != "a" {
			t.Fatalf("TakeOnce(a): %q, err=%v", got, err)
		}

		if got, err := e.s.TakeOnce(e.ctx, "b"); err != nil || string(got) != "b" {
			t.Fatalf("TakeOnce(b): %q, err=%v", got, err)
		}
	}},
	{"ConcurrentTakeExactlyOnce", func(t *testing.T, e *env) {
		for round := range 5 {
			key := fmt.Sprintf("ticket-%d", round)

			if err := e.s.PutOnce(e.ctx, key, []byte("v"), time.Minute); err != nil {
				t.Fatalf("PutOnce: %v", err)
			}

			var got, missed atomic.Int32

			parallel(workers, func(int) {
				v, err := e.s.TakeOnce(e.ctx, key)

				switch {
				case err == nil && string(v) == "v":
					got.Add(1)
				case core.IsCode(err, core.CodeNotFound):
					missed.Add(1)
				default:
					t.Errorf("TakeOnce: %q, err=%v", v, err)
				}
			})

			if got.Load() != 1 || missed.Load() != workers-1 {
				t.Fatalf("%d takers got the value, %d missed; want 1 and %d", got.Load(), missed.Load(), workers-1)
			}
		}
	}},
	{"Expires", func(t *testing.T, e *env) {
		for _, k := range []string{"peeked", "taken"} {
			if err := e.s.PutOnce(e.ctx, k, []byte("v"), ttl); err != nil {
				t.Fatalf("PutOnce: %v", err)
			}
		}

		if _, err := e.s.PeekOnce(e.ctx, "peeked"); err != nil {
			t.Fatalf("PeekOnce before expiry: %v", err)
		}

		e.advance(past)

		_, err := e.s.PeekOnce(e.ctx, "peeked")
		wantCode(t, err, core.CodeNotFound, "PeekOnce after expiry")

		_, err = e.s.TakeOnce(e.ctx, "taken")
		wantCode(t, err, core.CodeNotFound, "TakeOnce after expiry")
	}},
}

var leaseCases = []testCase{
	{"Exclusive", func(t *testing.T, e *env) {
		ok, err := e.s.AcquireLease(e.ctx, "browser-1", "replica-a", time.Minute)
		if err != nil || !ok {
			t.Fatalf("AcquireLease: %v, err=%v", ok, err)
		}

		ok, err = e.s.AcquireLease(e.ctx, "browser-1", "replica-b", time.Minute)
		if err != nil || ok {
			t.Fatalf("AcquireLease by another holder: %v, err=%v", ok, err)
		}

		// The holder may take it again; another key is another lease.
		ok, err = e.s.AcquireLease(e.ctx, "browser-1", "replica-a", time.Minute)
		if err != nil || !ok {
			t.Fatalf("AcquireLease by the holder: %v, err=%v", ok, err)
		}

		ok, err = e.s.AcquireLease(e.ctx, "browser-2", "replica-b", time.Minute)
		if err != nil || !ok {
			t.Fatalf("AcquireLease of another key: %v, err=%v", ok, err)
		}
	}},
	{"ConcurrentAcquireOneHolder", func(t *testing.T, e *env) {
		var won atomic.Int32

		parallel(workers, func(i int) {
			ok, err := e.s.AcquireLease(e.ctx, "browser-1", fmt.Sprintf("replica-%d", i), time.Minute)
			if err != nil {
				t.Errorf("AcquireLease: %v", err)
			}

			if ok {
				won.Add(1)
			}
		})

		if won.Load() != 1 {
			t.Fatalf("%d holders acquired the lease", won.Load())
		}
	}},
	{"RenewKeepsIt", func(t *testing.T, e *env) {
		if ok, err := e.s.AcquireLease(e.ctx, "browser-1", "replica-a", ttl); err != nil || !ok {
			t.Fatalf("AcquireLease: %v, err=%v", ok, err)
		}

		if ok, err := e.s.RenewLease(e.ctx, "browser-1", "replica-b", time.Minute); err != nil || ok {
			t.Fatalf("RenewLease by a non-holder: %v, err=%v", ok, err)
		}

		if ok, err := e.s.RenewLease(e.ctx, "browser-1", "replica-a", time.Minute); err != nil || !ok {
			t.Fatalf("RenewLease: %v, err=%v", ok, err)
		}

		// Past the first ttl the renewed lease still excludes others.
		e.advance(past)

		if ok, err := e.s.AcquireLease(e.ctx, "browser-1", "replica-b", time.Minute); err != nil || ok {
			t.Fatalf("AcquireLease of a renewed lease: %v, err=%v", ok, err)
		}

		if ok, err := e.s.RenewLease(e.ctx, "never-acquired", "replica-a", time.Minute); err != nil || ok {
			t.Fatalf("RenewLease of a free lease: %v, err=%v", ok, err)
		}
	}},
	{"RenewAfterLossFails", func(t *testing.T, e *env) {
		if ok, err := e.s.AcquireLease(e.ctx, "browser-1", "replica-a", ttl); err != nil || !ok {
			t.Fatalf("AcquireLease: %v, err=%v", ok, err)
		}

		e.advance(past)

		// Expired and not yet taken: still lost.
		if ok, err := e.s.RenewLease(e.ctx, "browser-1", "replica-a", time.Minute); err != nil || ok {
			t.Fatalf("RenewLease of an expired lease: %v, err=%v", ok, err)
		}

		if ok, err := e.s.AcquireLease(e.ctx, "browser-1", "replica-b", time.Minute); err != nil || !ok {
			t.Fatalf("AcquireLease after expiry: %v, err=%v", ok, err)
		}

		if ok, err := e.s.RenewLease(e.ctx, "browser-1", "replica-a", time.Minute); err != nil || ok {
			t.Fatalf("RenewLease after another holder took it: %v, err=%v", ok, err)
		}

		// The old holder's release must not free the new holder's lease.
		if err := e.s.ReleaseLease(e.ctx, "browser-1", "replica-a"); err != nil {
			t.Fatalf("ReleaseLease by the old holder: %v", err)
		}

		if ok, err := e.s.RenewLease(e.ctx, "browser-1", "replica-b", time.Minute); err != nil || !ok {
			t.Fatalf("the new holder lost the lease: %v, err=%v", ok, err)
		}
	}},
	{"Release", func(t *testing.T, e *env) {
		if ok, err := e.s.AcquireLease(e.ctx, "browser-1", "replica-a", time.Minute); err != nil || !ok {
			t.Fatalf("AcquireLease: %v, err=%v", ok, err)
		}

		if err := e.s.ReleaseLease(e.ctx, "browser-1", "replica-b"); err != nil {
			t.Fatalf("ReleaseLease by a non-holder: %v", err)
		}

		if ok, err := e.s.AcquireLease(e.ctx, "browser-1", "replica-b", time.Minute); err != nil || ok {
			t.Fatalf("a non-holder's release freed the lease: %v, err=%v", ok, err)
		}

		if err := e.s.ReleaseLease(e.ctx, "browser-1", "replica-a"); err != nil {
			t.Fatalf("ReleaseLease: %v", err)
		}

		if ok, err := e.s.AcquireLease(e.ctx, "browser-1", "replica-b", time.Minute); err != nil || !ok {
			t.Fatalf("AcquireLease after release: %v, err=%v", ok, err)
		}

		if err := e.s.ReleaseLease(e.ctx, "never-acquired", "replica-a"); err != nil {
			t.Fatalf("ReleaseLease of a free lease: %v", err)
		}
	}},
}

var revokeCases = []testCase{
	{"RevokedUntilTTL", func(t *testing.T, e *env) {
		if got, err := e.s.Revoked(e.ctx, "tok-1"); err != nil || got {
			t.Fatalf("Revoked before Revoke: %v, err=%v", got, err)
		}

		if err := e.s.Revoke(e.ctx, "tok-1", ttl); err != nil {
			t.Fatalf("Revoke: %v", err)
		}

		if err := e.s.Revoke(e.ctx, "tok-long", time.Hour); err != nil {
			t.Fatalf("Revoke: %v", err)
		}

		if got, err := e.s.Revoked(e.ctx, "tok-1"); err != nil || !got {
			t.Fatalf("Revoked after Revoke: %v, err=%v", got, err)
		}

		if got, err := e.s.Revoked(e.ctx, "tok-2"); err != nil || got {
			t.Fatalf("Revoked of another key: %v, err=%v", got, err)
		}

		e.advance(past)

		if got, err := e.s.Revoked(e.ctx, "tok-1"); err != nil || got {
			t.Fatalf("Revoked after the ttl: %v, err=%v", got, err)
		}

		if got, err := e.s.Revoked(e.ctx, "tok-long"); err != nil || !got {
			t.Fatalf("a longer revocation ended early: %v, err=%v", got, err)
		}
	}},
	{"NeverShortened", func(t *testing.T, e *env) {
		if err := e.s.Revoke(e.ctx, "tok-1", time.Hour); err != nil {
			t.Fatalf("Revoke: %v", err)
		}

		if err := e.s.Revoke(e.ctx, "tok-1", ttl); err != nil {
			t.Fatalf("Revoke: %v", err)
		}

		e.advance(past)

		if got, err := e.s.Revoked(e.ctx, "tok-1"); err != nil || !got {
			t.Fatalf("a shorter Revoke shortened the revocation: %v, err=%v", got, err)
		}
	}},
}

var allowCases = []testCase{
	{"Burst", func(t *testing.T, e *env) {
		// One token an hour: the burst is all a caller gets while this runs.
		const perSecond = 1.0 / 3600

		for i := range 5 {
			ok, _, err := e.s.Allow(e.ctx, "caller-1", perSecond, 5)
			if err != nil || !ok {
				t.Fatalf("call %d of a burst of 5: ok=%v err=%v", i+1, ok, err)
			}
		}

		ok, retry, err := e.s.Allow(e.ctx, "caller-1", perSecond, 5)
		if err != nil || ok {
			t.Fatalf("call 6 of a burst of 5: ok=%v err=%v", ok, err)
		}

		if retry <= 0 || retry > time.Hour+time.Second {
			t.Fatalf("retryAfter %v, want within (0, 1h]", retry)
		}

		// Buckets are per key.
		ok, _, err = e.s.Allow(e.ctx, "caller-2", perSecond, 5)
		if err != nil || !ok {
			t.Fatalf("another key: ok=%v err=%v", ok, err)
		}
	}},
	{"Rate", func(t *testing.T, e *env) {
		// Two tokens a second, no burst: one call, then one per half second.
		ok, _, err := e.s.Allow(e.ctx, "caller-1", 2, 1)
		if err != nil || !ok {
			t.Fatalf("first call: ok=%v err=%v", ok, err)
		}

		ok, retry, err := e.s.Allow(e.ctx, "caller-1", 2, 1)
		if err != nil || ok {
			t.Fatalf("second call at once: ok=%v err=%v", ok, err)
		}

		if retry <= 0 || retry > 510*time.Millisecond {
			t.Fatalf("retryAfter %v, want within (0, 500ms]", retry)
		}

		// A refused call takes nothing: after the hinted wait one call passes.
		e.advance(retry + 50*time.Millisecond)

		ok, _, err = e.s.Allow(e.ctx, "caller-1", 2, 1)
		if err != nil || !ok {
			t.Fatalf("call after the hinted wait: ok=%v err=%v", ok, err)
		}

		ok, _, err = e.s.Allow(e.ctx, "caller-1", 2, 1)
		if err != nil || ok {
			t.Fatalf("call right after the refill: ok=%v err=%v", ok, err)
		}
	}},
	{"RefillsUpToBurst", func(t *testing.T, e *env) {
		// Twenty tokens a second, burst 3.
		for i := range 3 {
			if ok, _, err := e.s.Allow(e.ctx, "caller-1", 20, 3); err != nil || !ok {
				t.Fatalf("burst call %d: ok=%v err=%v", i+1, ok, err)
			}
		}

		// Far longer than a full refill: the bucket holds 3, not more.
		e.advance(past)

		allowed := 0

		for range 10 {
			ok, _, err := e.s.Allow(e.ctx, "caller-1", 0.001, 3)
			if err != nil {
				t.Fatalf("Allow: %v", err)
			}

			if ok {
				allowed++
			}
		}

		if allowed != 3 {
			t.Fatalf("%d calls allowed after a long pause, want the burst of 3", allowed)
		}
	}},
	{"ConcurrentBurst", func(t *testing.T, e *env) {
		var allowed atomic.Int32

		parallel(workers, func(int) {
			ok, _, err := e.s.Allow(e.ctx, "caller-1", 1.0/3600, 10)
			if err != nil {
				t.Errorf("Allow: %v", err)
			}

			if ok {
				allowed.Add(1)
			}
		})

		if allowed.Load() != 10 {
			t.Fatalf("%d concurrent calls allowed, want the burst of 10", allowed.Load())
		}
	}},
}

var pingCases = []testCase{
	{"Answers", func(t *testing.T, e *env) {
		if err := e.s.Ping(e.ctx); err != nil {
			t.Fatalf("Ping: %v", err)
		}
	}},
}

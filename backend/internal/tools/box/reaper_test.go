package box

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

func sweep(t *testing.T, r *Reaper) int {
	t.Helper()

	n, err := r.Sweep(context.Background())
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	return n
}

func TestReaperStopsExpiredAndIdle(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	r := NewReaper(f.svc)
	idle := mustCreate(t, f, "a", CreateRequest{Environment: "code", IdleTimeout: time.Minute})
	busy := mustCreate(t, f, "b", CreateRequest{Environment: "code"})

	if n := sweep(t, r); n != 0 {
		t.Fatalf("handled %d records, nothing is due", n)
	}

	f.clock.Add(2 * time.Minute)

	if n := sweep(t, r); n != 1 {
		t.Fatalf("handled %d records, want the idle box", n)
	}

	rec := f.record(t, "a", idle.ID)
	if rec.State != core.StateStopped || rec.QuotaHeld || f.held() != 1 || f.be.live() != 1 {
		t.Fatalf("state = %s, held = %d, live = %d", rec.State, f.held(), f.be.live())
	}

	if f.record(t, "b", busy.ID).State != core.StateReady {
		t.Fatal("a box in its limits was stopped")
	}

	// The step is audited as a background step of the original owner, with
	// the maintenance role and no principal.
	var audited bool

	for _, ev := range f.auditor.All() {
		if ev.Background {
			audited = ev.OwnerKey == "owner-a" && ev.Principal == nil && ev.Reason == "idle" &&
				ev.Action == core.ActionBoxStop && ev.AWSTarget == "arn:maint" &&
				ev.Resource == core.Environment("code", idle.ID)
		}
	}

	if !audited {
		t.Fatalf("background audit record missing: %+v", f.auditor.All())
	}

	// The absolute lifetime ends the other one.
	f.clock.Add(time.Hour)
	sweep(t, r)

	if f.record(t, "b", busy.ID).State != core.StateStopped || f.held() != 0 || f.be.live() != 0 {
		t.Fatalf("held = %d, live = %d", f.held(), f.be.live())
	}

	// After the retention both records and their names are purged.
	f.clock.Add(11 * time.Minute)

	sweep(t, r)

	_, err := f.svc.Get(f.ctx("a"), idle.ID)
	wantCode(t, err, core.CodeNotFound)

	_, err = f.svc.Get(f.ctx("b"), busy.ID)
	wantCode(t, err, core.CodeNotFound)
}

// A creation whose response was lost and that nobody retried: the reaper
// finds the session and reclaims it. It never re-sends the creation.
func TestReaperReclaimsUnclaimedSession(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	r := NewReaper(f.svc)
	f.be.afterStart = func(int) error { return core.Unavailable("lost response", 0, nil) }

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeUnavailable)

	// Before the create deadline the record is left alone.
	if n := sweep(t, r); n != 0 || f.held() != 1 {
		t.Fatalf("handled = %d, held = %d", n, f.held())
	}

	f.clock.Add(defaultCreateWindow + probeGrace + time.Second)
	sweep(t, r)

	starts, created, _ := f.be.counts()
	if starts != 1 || created != 1 || f.be.live() != 0 || f.held() != 0 {
		t.Fatalf("starts = %d, sessions = %d, live = %d, held = %d", starts, created, f.be.live(), f.held())
	}

	// The name is retained like after any stop.
	_, err = f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeConflict)
}

// A reservation whose creation request never reached AWS is cleared once the
// lookup says so.
func TestReaperClearsCreationThatNeverHappened(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	r := NewReaper(f.svc)
	f.be.startHook = func(int) error { return core.Unavailable("timeout", 0, nil) }

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeUnavailable)

	f.clock.Add(defaultCreateWindow + probeGrace + time.Second)
	sweep(t, r)

	if f.held() != 0 {
		t.Fatalf("held = %d", f.held())
	}

	f.be.startHook = nil
	mustCreate(t, f, "a", CreateRequest{Environment: "code", Name: "one"})
}

// While the downstream result cannot be confirmed the slot is kept, until
// the create deadline plus the longest lifetime of a session.
func TestReaperWritesOffUnconfirmedCreation(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	r := NewReaper(f.svc)
	f.be.afterStart = func(int) error { return core.Unavailable("lost response", 0, nil) }
	f.be.probeErr = errors.New("lookup failed")

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code"})
	wantCode(t, err, core.CodeUnavailable)

	f.clock.Add(time.Hour)

	if n := sweep(t, r); n != 0 || f.held() != 1 {
		t.Fatalf("handled = %d, held = %d: an unconfirmed creation must keep its slot", n, f.held())
	}

	f.clock.Add(defaultSessionTTL)
	sweep(t, r)

	list, err := f.svc.List(f.ctx("a"))
	if err != nil || len(list) != 0 || f.held() != 0 {
		t.Fatalf("List = %+v, %v, held = %d", list, err, f.held())
	}

	if starts, _, _ := f.be.counts(); starts != 1 {
		t.Fatalf("starts = %d: the reaper re-sent a creation", starts)
	}
}

// A stop that a replica left half done is finished, and the slot is released
// exactly once.
func TestReaperFinishesStopping(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	r := NewReaper(f.svc)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	mustCreate(t, f, "a", CreateRequest{Environment: "code"})

	rec := f.record(t, "a", b.ID)
	rec.State = core.StateStopping

	err := f.store.Update(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}

	sweep(t, r)
	sweep(t, r)

	if f.record(t, "a", b.ID).State != core.StateStopped || f.held() != 1 || f.be.live() != 1 {
		t.Fatalf("held = %d, live = %d", f.held(), f.be.live())
	}

	// The maintenance session failing leaves the record for the next sweep.
	c := mustCreate(t, f, "a", CreateRequest{Environment: "code", IdleTimeout: time.Minute})
	f.clock.Add(2 * time.Minute)
	f.aws.Err = errors.New("sts down")

	if n := sweep(t, r); n != 0 || f.record(t, "a", c.ID).State != core.StateStopping {
		t.Fatalf("handled = %d, state = %s", n, f.record(t, "a", c.ID).State)
	}

	f.aws.Err = nil

	// A failed stop is not tried again at once.
	sweep(t, r)

	if f.record(t, "a", c.ID).State != core.StateStopping {
		t.Fatal("a failed stop was retried without a pause")
	}

	f.clock.Add(retryMin)
	sweep(t, r)

	if f.record(t, "a", c.ID).State != core.StateStopped {
		t.Fatal("the stop was not finished")
	}
}

// Only the replica holding the lease sweeps.
func TestReaperLease(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	// A long interval keeps the lease alive across the clock change below.
	first, second := NewReaper(f.svc, WithReapInterval(5*time.Minute)), NewReaper(f.svc, WithReapInterval(5*time.Minute))
	mustCreate(t, f, "a", CreateRequest{Environment: "code", IdleTimeout: time.Minute})

	if n := sweep(t, first); n != 0 {
		t.Fatalf("handled = %d", n)
	}

	f.clock.Add(2 * time.Minute)

	if n := sweep(t, second); n != 0 || f.be.stops != 0 {
		t.Fatalf("a replica without the lease handled %d records", n)
	}

	if n := sweep(t, first); n != 1 {
		t.Fatalf("the lease holder handled %d records", n)
	}

	// Run gives the lease up when it ends.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := first.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}

	got, err := f.store.AcquireLease(context.Background(), reaperLeaseKey, "someone-else", time.Minute)
	if err != nil || !got {
		t.Fatalf("lease not released: %v, %v", got, err)
	}
}

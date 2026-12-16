package box

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

func TestCreateAndUse(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code"})

	if b.State != core.StateReady || b.Environment != "code" || len(b.ID) != 32 {
		t.Fatalf("box = %+v", b)
	}

	if b.IdleTimeout != 10*time.Minute || !b.ExpiresAt.Equal(b.CreatedAt.Add(time.Hour)) {
		t.Fatalf("timeouts = %s, %s", b.IdleTimeout, b.ExpiresAt.Sub(b.CreatedAt))
	}

	rec := f.record(t, "a", b.ID)
	if rec.OwnerKey != "owner-a" || rec.QuotaKey != "quota-p1" || rec.UserKey != "user-a" ||
		rec.EnvironmentVersion != "1" || rec.Downstream[keySession] == "" || !rec.QuotaHeld {
		t.Fatalf("record = %+v", rec)
	}

	var events []Event

	err := f.svc.ExecuteCode(f.ctx("a"), b.ID, CodeRequest{Language: LangPython, Code: "print(1)"},
		func(ev Event) { events = append(events, ev) })
	if err != nil || len(events) != 2 || events[1].Exit == nil {
		t.Fatalf("ExecuteCode: %v, %+v", err, events)
	}

	// The downstream step is audited with the role and the source identity,
	// and the authorization used the environment of the record.
	var seen bool

	for _, ev := range f.auditor.All() {
		if ev.Reason == "execute_code" {
			seen = ev.Outcome == core.OutcomeOK && ev.AWSTarget == "arn:data" && ev.SourceIdentity == "src-owner-a" &&
				ev.Resource == core.Environment("code", b.ID) && !ev.Background
		}
	}

	if !seen {
		t.Fatalf("no audit record of the execution: %+v", f.auditor.All())
	}

	list, err := f.svc.List(f.ctx("a"))
	if err != nil || len(list) != 1 || list[0].ID != b.ID {
		t.Fatalf("List = %+v, %v", list, err)
	}
}

func TestCreateRejects(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "nope"})
	wantCode(t, err, core.CodeNotFound)

	// A browser environment is not a box environment.
	_, err = f.svc.Create(f.ctx("a"), CreateRequest{Environment: "browser"})
	wantCode(t, err, core.CodeNotFound)

	_, err = f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", IdleTimeout: -time.Second})
	wantCode(t, err, core.CodeInvalid)

	_, err = f.svc.Create(context.Background(), CreateRequest{Environment: "code"})
	wantCode(t, err, core.CodeUnauthenticated)

	// The idle timeout a caller asks for is capped by the environment.
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code", IdleTimeout: 5 * time.Hour})
	if b.IdleTimeout != 30*time.Minute {
		t.Fatalf("idle timeout = %s, want the environment's cap", b.IdleTimeout)
	}

	if starts, _, _ := f.be.counts(); starts != 1 {
		t.Fatalf("starts = %d", starts)
	}
}

func TestQuota(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.cfg.Quotas.MaxBoxes = 2

	mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	b := mustCreate(t, f, "b", CreateRequest{Environment: "code"})

	// The quota key is shared by both owners.
	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code"})
	wantCode(t, err, core.CodeQuota)

	_, err = f.svc.Stop(f.ctx("b"), b.ID)
	if err != nil {
		t.Fatal(err)
	}

	mustCreate(t, f, "a", CreateRequest{Environment: "code"})

	if f.held() != 2 {
		t.Fatalf("held = %d", f.held())
	}
}

// Architecture §12 item 18: concurrent creations of one name make one
// downstream session and hold one slot.
func TestConcurrentNamedCreate(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	gate := make(chan struct{})
	f.be.startHook = func(int) error {
		<-gate

		return nil
	}

	const n = 8

	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		ids = map[string]int{}
	)

	for range n {
		wg.Go(func() {
			b, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
			if err != nil {
				t.Errorf("Create: %v", err)

				return
			}

			mu.Lock()
			ids[b.ID]++
			mu.Unlock()
		})
	}

	time.Sleep(50 * time.Millisecond)
	close(gate)
	wg.Wait()

	starts, created, _ := f.be.counts()
	if len(ids) != 1 || starts != 1 || created != 1 || f.held() != 1 {
		t.Fatalf("ids = %v, starts = %d, sessions = %d, held = %d", ids, starts, created, f.held())
	}
}

// A creation that is still in flight when the wait ends answers 503 with a
// retry hint, and the retry gets the same box.
func TestCreateWaitTimesOut(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.cfg.Quotas.CreateWait = config.Duration(30 * time.Millisecond)

	gate := make(chan struct{})
	f.be.startHook = func(int) error {
		<-gate

		return nil
	}

	first := make(chan *Box, 1)

	go func() {
		b, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "slow"})
		if err != nil {
			t.Errorf("Create: %v", err)
		}

		first <- b
	}()

	time.Sleep(20 * time.Millisecond)

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "slow"})
	wantCode(t, err, core.CodeUnavailable)

	if core.AsError(err).RetryAfter <= 0 {
		t.Fatal("no retry hint")
	}

	close(gate)

	b := <-first

	again := mustCreate(t, f, "a", CreateRequest{Environment: "code", Name: "slow"})
	if b == nil || again.ID != b.ID || f.held() != 1 {
		t.Fatalf("retry returned another box; held = %d", f.held())
	}
}

// Architecture §12 item 18: the replica dies (here: the store write fails)
// after AWS succeeded and before the result is written back. A retry re-sends
// the stored identifiers and ends with the same session and one slot.
func TestCreateRetryAfterLostWriteBack(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.store.setFailUpdate(func(rec *core.Record) error {
		if rec.State == core.StateReady {
			return core.Unavailable("state store unavailable", time.Second, nil)
		}

		return nil
	})

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeUnavailable)

	if f.held() != 1 {
		t.Fatalf("held = %d: the slot must be kept while the result is unrecorded", f.held())
	}

	f.store.setFailUpdate(nil)

	b := mustCreate(t, f, "a", CreateRequest{Environment: "code", Name: "one"})
	starts, created, _ := f.be.counts()

	if starts != 2 || created != 1 || f.held() != 1 || b.State != core.StateReady {
		t.Fatalf("starts = %d, sessions = %d, held = %d, state = %s", starts, created, f.held(), b.State)
	}
}

// Architecture §12 item 18: an unknown result keeps the name and the slot;
// the retry gets the session the lost response belonged to.
func TestCreateUnknownResultKeepsSlot(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.be.afterStart = func(n int) error {
		if n == 1 {
			return core.Unavailable("lost response", 0, errors.New("connection reset"))
		}

		return nil
	}

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeUnavailable)

	if core.AsError(err).RetryAfter <= 0 || f.held() != 1 {
		t.Fatalf("retry-after = %s, held = %d", core.AsError(err).RetryAfter, f.held())
	}

	// Another name is not blocked, the same name with other parameters is.
	_, err = f.svc.Create(f.ctx("a"), CreateRequest{Environment: "tools", Name: "one"})
	wantCode(t, err, core.CodeConflict)

	b := mustCreate(t, f, "a", CreateRequest{Environment: "code", Name: "one"})
	_, created, _ := f.be.counts()

	if created != 1 || f.held() != 1 || b.State != core.StateReady {
		t.Fatalf("sessions = %d, held = %d", created, f.held())
	}
}

// A re-sent creation that is refused does not free the name: an earlier
// attempt may have created the session.
func TestCreateResendRefusedKeepsSlot(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.be.afterStart = func(n int) error {
		if n == 1 {
			return core.Unavailable("lost response", 0, nil)
		}

		return nil
	}
	f.be.startHook = func(n int) error {
		if n == 2 {
			return core.Quota("throttled", time.Second)
		}

		return nil
	}

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeUnavailable)

	_, err = f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeUnavailable)

	if f.held() != 1 {
		t.Fatalf("held = %d", f.held())
	}

	mustCreate(t, f, "a", CreateRequest{Environment: "code", Name: "one"})

	if _, created, _ := f.be.counts(); created != 1 || f.held() != 1 {
		t.Fatalf("sessions = %d, held = %d", created, f.held())
	}
}

// Architecture §12 item 18: a definite failure clears the reservation, so
// the name can be created again.
func TestCreateDefiniteFailureFreesName(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.be.startHook = func(n int) error {
		if n == 1 {
			return core.Forbidden()
		}

		return nil
	}

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeForbidden)

	if f.held() != 0 {
		t.Fatalf("held = %d after a definite failure", f.held())
	}

	list, err := f.svc.List(f.ctx("a"))
	if err != nil || len(list) != 0 {
		t.Fatalf("List = %+v, %v", list, err)
	}

	b := mustCreate(t, f, "a", CreateRequest{Environment: "code", Name: "one"})
	if b.State != core.StateReady || f.held() != 1 {
		t.Fatalf("state = %s, held = %d", b.State, f.held())
	}
}

// After the create deadline nobody re-sends: the reaper reconciles.
func TestCreateNotResentAfterDeadline(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.be.afterStart = func(int) error { return core.Unavailable("lost response", 0, nil) }

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeUnavailable)

	f.clock.Add(defaultCreateWindow + time.Second)

	_, err = f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeUnavailable)

	if starts, _, _ := f.be.counts(); starts != 1 {
		t.Fatalf("starts = %d: a creation was re-sent after its deadline", starts)
	}
}

func TestNamedCreateIdempotentAndConflicts(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code", Name: "one"})

	again := mustCreate(t, f, "a", CreateRequest{Environment: "code", Name: "one"})
	if again.ID != b.ID {
		t.Fatal("a repeated named creation made another box")
	}

	if starts, _, _ := f.be.counts(); starts != 1 || f.held() != 1 {
		t.Fatalf("starts = %d, held = %d", starts, f.held())
	}

	// Another environment or an explicit other timeout is a conflict.
	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "tools", Name: "one"})
	wantCode(t, err, core.CodeConflict)

	_, err = f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one", IdleTimeout: time.Minute})
	wantCode(t, err, core.CodeConflict)

	// A name is unique per owner only.
	other := mustCreate(t, f, "b", CreateRequest{Environment: "code", Name: "one"})
	if other.ID == b.ID {
		t.Fatal("two owners share a box")
	}

	// Unnamed creations always make a new box.
	u1 := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	u2 := mustCreate(t, f, "a", CreateRequest{Environment: "code"})

	if u1.ID == u2.ID {
		t.Fatal("unnamed creations share a box")
	}
}

func TestStopRetentionAndRecreate(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code", Name: "one"})

	stopped, err := f.svc.Stop(f.ctx("a"), b.ID)
	if err != nil || stopped.State != core.StateStopped {
		t.Fatalf("Stop = %+v, %v", stopped, err)
	}

	if f.held() != 0 || f.be.live() != 0 {
		t.Fatalf("held = %d, live sessions = %d", f.held(), f.be.live())
	}

	// Within the retention a repeated stop succeeds, a same-name creation
	// conflicts, and the stopped box refuses work.
	_, err = f.svc.Stop(f.ctx("a"), b.ID)
	if err != nil {
		t.Fatalf("repeated Stop: %v", err)
	}

	_, err = f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeConflict)

	err = f.svc.ExecuteCommand(f.ctx("a"), b.ID, CommandRequest{Command: "ls"}, discard)
	wantCode(t, err, core.CodeUnsupported)

	// After it, a creation gets a new id and the old id reaches nothing.
	f.clock.Add(11 * time.Minute)

	fresh := mustCreate(t, f, "a", CreateRequest{Environment: "code", Name: "one"})
	if fresh.ID == b.ID {
		t.Fatal("the new box reuses the old id")
	}

	_, err = f.svc.Get(f.ctx("a"), b.ID)
	wantCode(t, err, core.CodeNotFound)

	if f.held() != 1 {
		t.Fatalf("held = %d", f.held())
	}
}

// Architecture §12 item 18: concurrent stops release the slot once.
func TestConcurrentStop(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	keep := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code"})

	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() {
			got, err := f.svc.Stop(f.ctx("a"), b.ID)
			if err != nil || got.State != core.StateStopped {
				t.Errorf("Stop = %+v, %v", got, err)
			}
		})
	}

	wg.Wait()

	if f.held() != 1 || f.be.live() != 1 {
		t.Fatalf("held = %d, live = %d: want only the other box", f.held(), f.be.live())
	}

	if f.record(t, "a", keep.ID).State != core.StateReady {
		t.Fatal("the other box was touched")
	}
}

// Architecture §12 item 18: a stop during creation is honoured, and the late
// success of the creation is only used to stop the session.
func TestStopDuringCreate(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	entered, gate := make(chan struct{}), make(chan struct{})
	f.be.startHook = func(int) error {
		close(entered)
		<-gate

		return nil
	}

	done := make(chan error, 1)

	go func() {
		_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
		done <- err
	}()

	<-entered

	list, err := f.svc.List(f.ctx("a"))
	if err != nil || len(list) != 1 || list[0].State != core.StateCreating {
		t.Fatalf("List = %+v, %v", list, err)
	}

	id := list[0].ID

	// The creation is in flight: the stop is recorded and left for the
	// creator to finish.
	got, err := f.svc.Stop(f.ctx("a"), id)
	if err != nil || got.State != core.StateStopping {
		t.Fatalf("Stop = %+v, %v", got, err)
	}

	err = f.svc.ExecuteCommand(f.ctx("a"), id, CommandRequest{Command: "ls"}, discard)
	wantCode(t, err, core.CodeUnsupported)

	close(gate)
	wantCode(t, <-done, core.CodeConflict)

	rec := f.record(t, "a", id)
	_, created, _ := f.be.counts()

	if rec.State != core.StateStopped || rec.QuotaHeld || created != 1 || f.be.live() != 0 || f.held() != 0 {
		t.Fatalf("state = %s, held = %d, sessions = %d, live = %d", rec.State, f.held(), created, f.be.live())
	}

	_, err = f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Name: "one"})
	wantCode(t, err, core.CodeConflict)
}

// A stop of a creation nobody is driving any more finishes at once, and
// finds the session by its creation identifiers.
func TestStopAbandonedCreate(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.be.afterStart = func(int) error { return core.Unavailable("lost response", 0, nil) }

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code"})
	wantCode(t, err, core.CodeUnavailable)

	list, err := f.svc.List(f.ctx("a"))
	if err != nil || len(list) != 1 {
		t.Fatalf("List = %+v, %v", list, err)
	}

	got, err := f.svc.Stop(f.ctx("a"), list[0].ID)
	if err != nil || got.State != core.StateStopped {
		t.Fatalf("Stop = %+v, %v", got, err)
	}

	if f.held() != 0 || f.be.live() != 0 {
		t.Fatalf("held = %d, live = %d", f.held(), f.be.live())
	}
}

func TestExpiryAndIdle(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		advance time.Duration
		keep    bool
	}{
		{name: "idle", advance: 11 * time.Minute},
		{name: "expired", advance: 61 * time.Minute, keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			b := mustCreate(t, f, "a", CreateRequest{Environment: "code"})

			if tc.keep {
				// Activity postpones the idle timeout, never the absolute one.
				for range 12 {
					f.clock.Add(5 * time.Minute)

					err := f.svc.WriteFiles(f.ctx("a"), b.ID, []File{{Path: "a", Text: "b"}})
					if err != nil {
						t.Fatalf("WriteFiles at +%s: %v", f.clock.Now().Sub(b.CreatedAt), err)
					}

					if f.clock.Now().Sub(b.CreatedAt) >= 55*time.Minute {
						break
					}
				}

				f.clock.Add(6 * time.Minute)
			} else {
				f.clock.Add(tc.advance)
			}

			_, _, before := f.be.counts()

			err := f.svc.ExecuteCode(f.ctx("a"), b.ID, CodeRequest{Language: LangPython, Code: "1"}, discard)
			wantCode(t, err, core.CodeUnsupported)

			_, _, after := f.be.counts()
			rec := f.record(t, "a", b.ID)

			if after != before || rec.State != core.StateStopped || f.held() != 0 || f.be.live() != 0 {
				t.Fatalf("calls %d -> %d, state = %s, held = %d, live = %d", before, after, rec.State, f.held(),
					f.be.live())
			}
		})
	}
}

func TestSessionGoneEndsBox(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	f.be.opErr = fmt.Errorf("%w: timed out downstream", ErrSessionGone)

	err := f.svc.ExecuteCommand(f.ctx("a"), b.ID, CommandRequest{Command: "ls"}, discard)
	wantCode(t, err, core.CodeUnsupported)

	if f.record(t, "a", b.ID).State != core.StateStopped || f.held() != 0 {
		t.Fatalf("the box was not recorded as ended; held = %d", f.held())
	}
}

// An execution whose result is unknown is reported and never replayed.
func TestUnknownExecutionIsNotReplayed(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	f.be.opErr = core.Unavailable("result unknown", 0, errors.New("connection reset"))

	err := f.svc.ExecuteCommand(f.ctx("a"), b.ID, CommandRequest{Command: "rm -rf build"}, discard)
	wantCode(t, err, core.CodeUnavailable)

	if _, _, calls := f.be.counts(); calls != 1 {
		t.Fatalf("backend calls = %d, want exactly one", calls)
	}

	// An error that is not a core.Error never leaks its text.
	f.be.opErr = errors.New("secret detail")

	err = f.svc.RemoveFiles(f.ctx("a"), b.ID, []string{"x"})
	wantCode(t, err, core.CodeInternal)

	if core.AsError(err).Message != "internal error" {
		t.Fatalf("message = %q", core.AsError(err).Message)
	}
}

func TestCapabilities(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	code := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	tools := mustCreate(t, f, "a", CreateRequest{Environment: "tools"})
	ctx := f.ctx("a")

	// Runtime environments have no stateful interpreter.
	err := f.svc.ExecuteCode(ctx, tools.ID, CodeRequest{Language: LangPython, Code: "1"}, discard)
	wantCode(t, err, core.CodeUnsupported)

	// Code Interpreter stores text files only and has no shell or ports.
	err = f.svc.WriteFiles(ctx, code.ID, []File{{Path: "a.bin", Data: []byte{0}, Binary: true}})
	wantCode(t, err, core.CodeUnsupported)

	_, err = f.svc.Shell(ctx, code.ID, TermSize{Cols: 80, Rows: 24})
	wantCode(t, err, core.CodeUnsupported)

	_, err = f.svc.Port(ctx, code.ID, 8080)
	wantCode(t, err, core.CodeNotFound)

	if _, _, calls := f.be.counts(); calls != 0 {
		t.Fatalf("backend calls = %d", calls)
	}

	conn, err := f.svc.Shell(ctx, tools.ID, TermSize{Cols: 80, Rows: 24})
	if err != nil || conn == nil {
		t.Fatalf("Shell: %v", err)
	}

	pt, err := f.svc.Port(ctx, tools.ID, 8080)
	if err != nil || pt.BaseURL == "" || pt.Transport == nil {
		t.Fatalf("Port = %+v, %v", pt, err)
	}

	// A port the environment does not declare does not exist.
	_, err = f.svc.Port(ctx, tools.ID, 9000)
	wantCode(t, err, core.CodeNotFound)

	err = f.svc.ExecuteCode(ctx, code.ID, CodeRequest{Language: "ruby", Code: "1"}, discard)
	wantCode(t, err, core.CodeInvalid)

	err = f.svc.RemoveFiles(ctx, code.ID, nil)
	wantCode(t, err, core.CodeInvalid)
}

// everyMethod calls each API method on boxID and returns the errors by name.
func everyMethod(ctx context.Context, svc *Service, boxID string) map[string]error {
	errs := map[string]error{}
	_, errs["Get"] = svc.Get(ctx, boxID)
	_, errs["Stop"] = svc.Stop(ctx, boxID)
	errs["ExecuteCode"] = svc.ExecuteCode(ctx, boxID, CodeRequest{Language: LangPython, Code: "1"}, discard)
	errs["ExecuteCommand"] = svc.ExecuteCommand(ctx, boxID, CommandRequest{Command: "ls"}, discard)
	errs["WriteFiles"] = svc.WriteFiles(ctx, boxID, []File{{Path: "a", Text: "b"}})
	_, errs["ReadFiles"] = svc.ReadFiles(ctx, boxID, []string{"a"})
	_, errs["ListFiles"] = svc.ListFiles(ctx, boxID, "")
	errs["RemoveFiles"] = svc.RemoveFiles(ctx, boxID, []string{"a"})
	_, errs["Shell"] = svc.Shell(ctx, boxID, TermSize{})
	_, errs["Port"] = svc.Port(ctx, boxID, 8080)
	_, errs["SetIdleTimeout"] = svc.SetIdleTimeout(ctx, boxID, time.Minute)
	_, errs["Daemon"] = svc.Daemon(ctx, boxID, core.ActionBoxExec)

	return errs
}

// Architecture §12 item 19: a box of another owner is NotFound for every
// method, exactly like a box that does not exist.
func TestOtherOwnerIsNotFound(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "tools", Name: "mine"})
	awsBefore := f.aws.Calls

	for _, id := range []string{b.ID, core.NewID(), ""} {
		for name, err := range everyMethod(f.ctx("b"), f.svc, id) {
			if !core.IsCode(err, core.CodeNotFound) {
				t.Errorf("%s(%q) as another owner = %v, want NotFound", name, id, err)
			}
		}
	}

	list, err := f.svc.List(f.ctx("b"))
	if err != nil || len(list) != 0 {
		t.Fatalf("List as another owner = %+v, %v", list, err)
	}

	if _, _, calls := f.rt.counts(); calls != 0 || f.aws.Calls != awsBefore {
		t.Fatalf("backend calls = %d, AWS sessions = %d", calls, f.aws.Calls-awsBefore)
	}

	if f.record(t, "a", b.ID).State != core.StateReady {
		t.Fatal("another owner changed the box")
	}

	// The other owner's name of the same spelling is its own box.
	own := mustCreate(t, f, "b", CreateRequest{Environment: "tools", Name: "mine"})
	if own.ID == b.ID {
		t.Fatal("named creation reached another owner's box")
	}
}

// Architecture §12 item 19: a valid token without the scope is Forbidden on
// every method, and nothing is called downstream.
func TestMissingScopeIsForbidden(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "tools"})
	starts, _, _ := f.rt.counts()
	awsBefore := f.aws.Calls

	// Same owner, but the token only carries another scope.
	ctx := coretest.Ctx(f.principal("a", core.ScopeSearchUse))

	for name, err := range everyMethod(ctx, f.svc, b.ID) {
		if !core.IsCode(err, core.CodeForbidden) {
			t.Errorf("%s without the scope = %v, want Forbidden", name, err)
		}
	}

	_, err := f.svc.Create(ctx, CreateRequest{Environment: "tools"})
	wantCode(t, err, core.CodeForbidden)

	_, err = f.svc.List(ctx)
	wantCode(t, err, core.CodeForbidden)

	if tools := f.svc.Tools(ctx, f.principal("a", core.ScopeSearchUse), core.Binding{}); len(tools) != 0 {
		t.Fatalf("tools listed without the scope: %d", len(tools))
	}

	after, _, calls := f.rt.counts()
	if after != starts || calls != 0 || f.rt.stops != 0 || f.aws.Calls != awsBefore {
		t.Fatalf("downstream was called: starts %d -> %d, calls = %d, stops = %d, AWS = %d",
			starts, after, calls, f.rt.stops, f.aws.Calls-awsBefore)
	}

	// Policy denial of one action, with the scope present.
	f.authz.Deny = map[core.Action]bool{core.ActionBoxFiles: true}

	err = f.svc.WriteFiles(f.ctx("a"), b.ID, []File{{Path: "a", Text: "b"}})
	wantCode(t, err, core.CodeForbidden)

	err = f.svc.ExecuteCommand(f.ctx("a"), b.ID, CommandRequest{Command: "ls"}, discard)
	if err != nil {
		t.Fatalf("ExecuteCommand: %v", err)
	}
}

func TestStoreDownFailsClosed(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	starts, _, _ := f.be.counts()
	f.store.Fail = true

	for name, err := range everyMethod(f.ctx("a"), f.svc, b.ID) {
		if !core.IsCode(err, core.CodeUnavailable) {
			t.Errorf("%s with the store down = %v, want Unavailable", name, err)
		}
	}

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code"})
	wantCode(t, err, core.CodeUnavailable)

	if after, _, calls := f.be.counts(); after != starts || calls != 0 {
		t.Fatalf("downstream was called with the store down: starts = %d, calls = %d", after, calls)
	}
}

func TestExpiredTokenStartsNothing(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code"})

	p := f.principal("a")
	p.ExpiresAt = time.Now().Add(-time.Second)
	ctx := coretest.Ctx(p)

	err := f.svc.ExecuteCommand(ctx, b.ID, CommandRequest{Command: "ls"}, discard)
	wantCode(t, err, core.CodeUnauthenticated)

	_, err = f.svc.Create(ctx, CreateRequest{Environment: "code", Name: "late"})
	wantCode(t, err, core.CodeUnauthenticated)

	if starts, _, calls := f.be.counts(); starts != 1 || calls != 0 || f.held() != 1 {
		t.Fatalf("starts = %d, calls = %d, held = %d", starts, calls, f.held())
	}
}

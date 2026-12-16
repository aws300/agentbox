package browser

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

func TestStartNamedIsIdempotent(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")

	first := f.start(a, "research")
	again := f.start(a, "research")

	if first.ID != again.ID || f.fake.count("start") != 1 {
		t.Fatalf("a repeated named start made a new browser: %s / %s, %d AWS calls",
			first.ID, again.ID, f.fake.count("start"))
	}

	if first.State != core.StateReady || first.Control != ControlAgent || first.Environment != "browser" {
		t.Fatalf("unexpected browser: %+v", first)
	}

	in := f.fake.starts[0]
	if len(in.ClientToken) < 33 || in.TimeoutSeconds != 8*3600 || in.ViewportWidth != 1456 || in.ViewportHeight != 819 ||
		in.BrowserIdentifier != "aws.browser.v1" || in.Name == "research" {
		t.Fatalf("unexpected StartBrowserSession input: %+v", in)
	}

	// Same name, other parameters.
	_, err := f.svc.Start(coretest.Ctx(a), StartRequest{Name: "research", Profile: "work"})
	wantCode(t, err, core.CodeConflict)

	// The name is the owner's: another principal gets its own browser.
	other := f.start(agent("bob"), "research")
	if other.ID == first.ID {
		t.Fatal("two owners share a named browser")
	}

	if got := f.store.Held(a.QuotaKey, core.RecordBrowser); got != 2 {
		t.Fatalf("held slots = %d, want 2", got)
	}
}

func TestStartQuotaAndEnvironment(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")

	for range 3 {
		f.start(a, "")
	}

	_, err := f.svc.Start(coretest.Ctx(a), StartRequest{})
	wantCode(t, err, core.CodeQuota)

	// An environment that is not a browser environment cannot be selected.
	_, err = f.svc.Start(coretest.Ctx(a), StartRequest{Environment: "code"})
	wantCode(t, err, core.CodeNotFound)

	_, err = f.svc.Start(coretest.Ctx(a), StartRequest{Name: "bad name"})
	wantCode(t, err, core.CodeInvalid)

	if f.fake.count("start") != 3 {
		t.Fatalf("AWS start calls = %d, want 3", f.fake.count("start"))
	}
}

func TestStartRejectedReleasesTheSlot(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	f.fake.startErrs = []error{&DownstreamError{Kind: ErrorRejected, Err: errors.New("validation")}}

	_, err := f.svc.Start(coretest.Ctx(a), StartRequest{Name: "n"})
	wantCode(t, err, core.CodeInternal)

	if got := f.store.Held(a.QuotaKey, core.RecordBrowser); got != 0 {
		t.Fatalf("held slots = %d after a definite failure", got)
	}

	// The name is free again.
	b := f.start(a, "n")
	if b.State != core.StateReady {
		t.Fatalf("state = %s", b.State)
	}
}

func TestStartUnknownResultKeepsTheSlotAndRetriesTheSameToken(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	f.fake.lost = true // AWS creates the session, the answer is lost

	_, err := f.svc.Start(coretest.Ctx(a), StartRequest{Name: "n"})
	wantCode(t, err, core.CodeUnavailable)

	if got := f.store.Held(a.QuotaKey, core.RecordBrowser); got != 1 {
		t.Fatalf("held slots = %d, want the slot kept while the result is unknown", got)
	}

	b := f.start(a, "n")

	if f.fake.count("start") != 2 || f.fake.starts[0].ClientToken != f.fake.starts[1].ClientToken ||
		f.fake.starts[0].Name != f.fake.starts[1].Name {
		t.Fatalf("the retry did not reuse the creation identifiers: %+v", f.fake.starts)
	}

	if f.fake.aliveSessions() != 1 || f.store.Held(a.QuotaKey, core.RecordBrowser) != 1 || b.State != core.StateReady {
		t.Fatalf("sessions = %d, slots = %d, state = %s", f.fake.aliveSessions(),
			f.store.Held(a.QuotaKey, core.RecordBrowser), b.State)
	}
}

func TestConcurrentNamedStartCreatesOneSession(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	f.fake.startHook = func() { time.Sleep(100 * time.Millisecond) }

	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		ids = map[string]bool{}
	)

	for range 4 {
		wg.Go(func() {
			b, err := f.svc.Start(coretest.Ctx(a), StartRequest{Name: "shared"})
			if err != nil {
				t.Errorf("start: %v", err)

				return
			}

			mu.Lock()
			ids[b.ID] = true
			mu.Unlock()
		})
	}

	wg.Wait()

	if len(ids) != 1 || f.fake.count("start") != 1 || f.store.Held(a.QuotaKey, core.RecordBrowser) != 1 {
		t.Fatalf("ids = %d, AWS starts = %d, slots = %d; want 1, 1, 1",
			len(ids), f.fake.count("start"), f.store.Held(a.QuotaKey, core.RecordBrowser))
	}
}

func TestStopLifecycle(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "n")

	stopped, err := f.svc.Stop(coretest.Ctx(a), b.ID, "")
	if err != nil || stopped.State != core.StateStopped {
		t.Fatalf("stop: %v, %+v", err, stopped)
	}

	// A repeated stop succeeds, calls AWS no more and releases nothing more.
	stopped, err = f.svc.Stop(coretest.Ctx(a), b.ID, "")
	if err != nil || stopped.State != core.StateStopped || f.fake.count("stop") != 1 {
		t.Fatalf("repeated stop: %v, %+v, %d AWS stops", err, stopped, f.fake.count("stop"))
	}

	if got := f.store.Held(a.QuotaKey, core.RecordBrowser); got != 0 {
		t.Fatalf("held slots = %d, want 0", got)
	}

	// The name stays reserved while the record is retained.
	_, err = f.svc.Start(coretest.Ctx(a), StartRequest{Name: "n"})
	wantCode(t, err, core.CodeConflict)

	// Nothing works on a stopped browser.
	_, _, err = f.svc.Connect(coretest.Ctx(a), b.ID)
	wantCode(t, err, core.CodeUnsupported)

	list, err := f.svc.List(coretest.Ctx(a))
	if err != nil || len(list) != 0 {
		t.Fatalf("list: %v, %d browsers", err, len(list))
	}
}

func TestStopNotConfirmedStaysStoppingUntilTheReaper(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "")
	f.fake.stopErrs = []error{&DownstreamError{Kind: ErrorUnknown, Err: errors.New("timeout")}}

	got, err := f.svc.Stop(coretest.Ctx(a), b.ID, "")
	if err != nil || got.State != core.StateStopping {
		t.Fatalf("stop: %v, %+v", err, got)
	}

	if f.store.Held(a.QuotaKey, core.RecordBrowser) != 1 {
		t.Fatal("the slot was released before the stop was confirmed")
	}

	_, _, err = f.svc.Connect(coretest.Ctx(a), b.ID)
	wantCode(t, err, core.CodeUnsupported)

	r := NewReaper(f.svc, time.Second)
	r.Sweep(context.Background())

	got, err = f.svc.Get(coretest.Ctx(a), b.ID)
	if err != nil || got.State != core.StateStopped || f.store.Held(a.QuotaKey, core.RecordBrowser) != 0 ||
		f.fake.aliveSessions() != 0 {
		t.Fatalf("after the reaper: %v, %+v, slots %d, sessions %d", err, got,
			f.store.Held(a.QuotaKey, core.RecordBrowser), f.fake.aliveSessions())
	}

	var background bool

	for _, ev := range f.auditor.All() {
		if ev.Background && ev.OwnerKey == a.OwnerKey && ev.Action == core.ActionBrowserStop {
			background = true
		}
	}

	if !background {
		t.Fatal("the reaper's stop was not audited as a background step of the owner")
	}
}

func TestStopDuringCreateEndsTheLateSession(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")

	entered, release := make(chan struct{}), make(chan struct{})
	f.fake.startHook = func() {
		close(entered)
		<-release
	}

	errc := make(chan error, 1)

	go func() {
		_, err := f.svc.Start(coretest.Ctx(a), StartRequest{Name: "n"})
		errc <- err
	}()

	<-entered

	list, err := f.svc.List(coretest.Ctx(a))
	if err != nil || len(list) != 1 || list[0].State != core.StateCreating {
		t.Fatalf("list: %v, %+v", err, list)
	}

	got, err := f.svc.Stop(coretest.Ctx(a), list[0].ID, "")
	if err != nil || got.State != core.StateStopping {
		t.Fatalf("stop while creating: %v, %+v", err, got)
	}

	close(release)

	wantCode(t, <-errc, core.CodeConflict)

	got, err = f.svc.Get(coretest.Ctx(a), list[0].ID)
	if err != nil || got.State != core.StateStopped || f.fake.aliveSessions() != 0 ||
		f.store.Held(a.QuotaKey, core.RecordBrowser) != 0 {
		t.Fatalf("late success was not reclaimed: %v, %+v, sessions %d, slots %d", err, got,
			f.fake.aliveSessions(), f.store.Held(a.QuotaKey, core.RecordBrowser))
	}
}

func TestOtherOwnerIsNotFoundEverywhere(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := f.start(agent("alice"), "n")
	mallory := coretest.Ctx(agent("mallory"))

	_, err := f.svc.Get(mallory, b.ID)
	wantCode(t, err, core.CodeNotFound)

	_, err = f.svc.Stop(mallory, b.ID, "")
	wantCode(t, err, core.CodeNotFound)

	_, _, err = f.svc.Connect(mallory, b.ID)
	wantCode(t, err, core.CodeNotFound)

	_, _, err = f.svc.CreateTicket(mallory, b.ID)
	wantCode(t, err, core.CodeNotFound)

	_, _, err = f.svc.RequestLiveView(mallory, b.ID)
	wantCode(t, err, core.CodeNotFound)

	// A browser that does not exist answers the same.
	_, err = f.svc.Get(mallory, core.NewID())
	wantCode(t, err, core.CodeNotFound)

	// And the proxy, with mallory's token.
	_, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(agent("mallory")))
	if status != 404 {
		t.Fatalf("proxy status = %d, want 404", status)
	}

	if f.fake.count("stop") != 0 || f.fake.aliveSessions() != 1 {
		t.Fatal("another owner reached the session")
	}
}

func TestMissingScopeIsForbiddenWithoutAWSCalls(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	owner := agent("alice")
	b := f.start(owner, "n")
	awsBefore, fakeBefore := f.aws.Calls, f.fake.total()

	// Same owner, but the token only carries box:use.
	weak := agent("alice", core.ScopeBoxUse)
	ctx := coretest.Ctx(weak)

	_, err := f.svc.Start(ctx, StartRequest{})
	wantCode(t, err, core.CodeForbidden)

	_, err = f.svc.Get(ctx, b.ID)
	wantCode(t, err, core.CodeForbidden)

	_, err = f.svc.List(ctx)
	wantCode(t, err, core.CodeForbidden)

	_, err = f.svc.Stop(ctx, b.ID, "p")
	wantCode(t, err, core.CodeForbidden)

	_, _, err = f.svc.Connect(ctx, b.ID)
	wantCode(t, err, core.CodeForbidden)

	_, _, err = f.svc.CreateTicket(ctx, b.ID)
	wantCode(t, err, core.CodeForbidden)

	_, _, err = f.svc.RequestLiveView(ctx, b.ID)
	wantCode(t, err, core.CodeForbidden)

	// Missing scope answers the same for a browser that does not exist.
	_, _, err = f.svc.Connect(ctx, core.NewID())
	wantCode(t, err, core.CodeForbidden)

	if tools := f.svc.Tools(ctx, weak, core.Binding{}); len(tools) != 0 {
		t.Fatalf("%d browser tools listed without a browser scope", len(tools))
	}

	// A tool that was not listed can still be called directly: same answer.
	for _, tool := range f.svc.Tools(coretest.Ctx(owner), owner, core.Binding{}) {
		args := `{"browser_id":"` + b.ID + `"}`
		if tool.Name == ToolStart {
			args = `{}`
		}

		_, err = tool.Call(ctx, []byte(args))
		wantCode(t, err, core.CodeForbidden)
	}

	_, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(weak))
	if status != 403 {
		t.Fatalf("proxy status = %d, want 403", status)
	}

	// browser:use alone does not open the proxy or the view either.
	use := coretest.Ctx(agent("alice", core.ScopeBrowserUse))

	_, _, err = f.svc.Connect(use, b.ID)
	wantCode(t, err, core.CodeForbidden)

	_, _, err = f.svc.RequestLiveView(use, b.ID)
	wantCode(t, err, core.CodeForbidden)

	if f.aws.Calls != awsBefore || f.fake.total() != fakeBefore {
		t.Fatalf("AWS was called: sessions %d -> %d, AgentCore %d -> %d",
			awsBefore, f.aws.Calls, fakeBefore, f.fake.total())
	}
}

func TestProfilesAreNamespacedByOwner(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	alice, bob := agent("alice"), agent("bob")

	// A profile that was never saved cannot be used, and holds no slot.
	_, err := f.svc.Start(coretest.Ctx(alice), StartRequest{Profile: "work"})
	wantCode(t, err, core.CodeNotFound)

	if f.store.Held(alice.QuotaKey, core.RecordBrowser) != 0 || f.fake.count("start") != 0 {
		t.Fatal("a start with an unknown profile left a reservation or reached AWS")
	}

	b := f.start(alice, "")

	_, err = f.svc.Stop(coretest.Ctx(alice), b.ID, "work")
	if err != nil {
		t.Fatalf("stop with save_profile: %v", err)
	}

	aliceProfile := f.fake.profiles[profileName(alice.OwnerKey, "work")]
	if aliceProfile == "" || len(f.fake.saved) != 1 || f.fake.saved[0] != aliceProfile {
		t.Fatalf("profile was not saved under the owner's derived name: %v / %v", f.fake.profiles, f.fake.saved)
	}

	// Bob's "work" is another AWS profile; Alice's is out of his reach.
	_, err = f.svc.Start(coretest.Ctx(bob), StartRequest{Profile: "work"})
	wantCode(t, err, core.CodeNotFound)

	if profileName(alice.OwnerKey, "work") == profileName(bob.OwnerKey, "work") || len(f.fake.profiles) != 1 {
		t.Fatal("two owners share a profile")
	}

	// Alice starts with it.
	_, err = f.svc.Start(coretest.Ctx(alice), StartRequest{Profile: "work"})
	if err != nil {
		t.Fatalf("start with profile: %v", err)
	}

	if last := f.fake.starts[len(f.fake.starts)-1]; last.ProfileID != aliceProfile {
		t.Fatalf("StartBrowserSession profile = %q, want %q", last.ProfileID, aliceProfile)
	}

	// The profile action is checked separately.
	f.authz.Deny[core.ActionBrowserProfile] = true

	_, err = f.svc.Start(coretest.Ctx(alice), StartRequest{Profile: "work"})
	wantCode(t, err, core.CodeForbidden)
}

func TestReaper(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	r := NewReaper(f.svc, 24*time.Hour) // its lease outlives the test's clock jumps

	// 1. An expired browser is stopped and its slot released; after the
	// retention its record is purged and its name is free.
	b := f.start(a, "old")
	f.advance(9 * time.Hour)
	r.Sweep(context.Background())

	got, err := f.svc.Get(coretest.Ctx(a), b.ID)
	if err != nil || got.State != core.StateStopped || f.store.Held(a.QuotaKey, core.RecordBrowser) != 0 {
		t.Fatalf("expired browser: %v, %+v, slots %d", err, got, f.store.Held(a.QuotaKey, core.RecordBrowser))
	}

	f.advance(11 * time.Minute)
	r.Sweep(context.Background())

	_, err = f.svc.Get(coretest.Ctx(a), b.ID)
	wantCode(t, err, core.CodeNotFound)

	// 2. A creation whose answer was lost and that nobody retried: the
	// session exists at AWS. The reaper finds it by its name and ends it.
	f.fake.lost = true

	_, err = f.svc.Start(coretest.Ctx(a), StartRequest{Name: "lost"})
	wantCode(t, err, core.CodeUnavailable)

	r.Sweep(context.Background())

	if f.fake.aliveSessions() != 1 || f.store.Held(a.QuotaKey, core.RecordBrowser) != 1 {
		t.Fatal("the reaper wrote a creation off inside its create window")
	}

	f.advance(createWindow + 2*callTimeout + time.Second)
	r.Sweep(context.Background())

	if f.fake.aliveSessions() != 0 || f.store.Held(a.QuotaKey, core.RecordBrowser) != 0 || f.fake.count("find") != 1 {
		t.Fatalf("lost creation: sessions %d, slots %d, lookups %d", f.fake.aliveSessions(),
			f.store.Held(a.QuotaKey, core.RecordBrowser), f.fake.count("find"))
	}

	// 3. Only one replica sweeps at a time: r still holds the lease.
	f.start(a, "x")
	f.advance(9 * time.Hour)

	if n := NewReaper(f.svc, time.Second).Sweep(context.Background()); n != 0 {
		t.Fatalf("a second reaper swept %d records while the first holds the lease", n)
	}

	if n := r.Sweep(context.Background()); n == 0 || f.fake.aliveSessions() != 0 {
		t.Fatalf("the lease holder swept %d records and left %d sessions", n, f.fake.aliveSessions())
	}
}

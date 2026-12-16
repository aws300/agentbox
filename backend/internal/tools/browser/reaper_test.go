package browser

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

// state reads the stored state of a browser.
func (f *fixture) state(p *core.Principal, id string) core.State {
	f.t.Helper()

	rec, err := f.store.Get(context.Background(), p.OwnerKey, core.RecordBrowser, id)
	if err != nil {
		f.t.Fatalf("get record: %v", err)
	}

	return rec.State
}

func (f *fixture) slots(p *core.Principal) int { return f.store.Held(p.QuotaKey, core.RecordBrowser) }

// A browser of an environment that names no idle timeout is not kept until
// its eight hours are over: left alone for 15 minutes it is stopped at AWS
// and its slot released, by the maintenance role.
func TestReaperStopsAnIdleBrowserByDefault(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	r := NewReaper(f.svc, 24*time.Hour)
	b := f.start(a, "")
	principalCalls := f.aws.Calls

	f.advance(14 * time.Minute)
	r.Sweep(context.Background())

	if f.state(a, b.ID) != core.StateReady || f.fake.aliveSessions() != 1 {
		t.Fatal("a browser was stopped before its idle timeout")
	}

	f.advance(2 * time.Minute)
	r.Sweep(context.Background())

	if f.state(a, b.ID) != core.StateStopped || f.fake.aliveSessions() != 0 || f.slots(a) != 0 {
		t.Fatalf("idle browser: state %s, sessions %d, slots %d", f.state(a, b.ID), f.fake.aliveSessions(), f.slots(a))
	}

	if f.aws.Calls != principalCalls {
		t.Fatal("the reaper used a principal's AWS session instead of the maintenance role")
	}

	var audited bool

	for _, ev := range f.auditor.All() {
		if ev.Background && ev.Reason == "idle" && ev.Action == core.ActionBrowserStop && ev.OwnerKey == a.OwnerKey {
			audited = true
		}
	}

	if !audited {
		t.Fatalf("no background audit record with reason idle: %+v", f.reasons())
	}

	// A second sweep releases nothing twice and purges after the retention.
	r.Sweep(context.Background())

	if f.slots(a) != 0 {
		t.Fatalf("slots = %d after a second sweep", f.slots(a))
	}

	f.advance(11 * time.Minute)
	r.Sweep(context.Background())

	_, err := f.svc.Get(coretest.Ctx(a), b.ID)
	wantCode(t, err, core.CodeNotFound)
}

// The environment's own idle timeout wins over the default, and is capped by
// the session lifetime.
func TestBrowserIdleTimeoutOfTheEnvironment(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.cfg.Environments[0].DefaultIdleTimeout = 2 * 60 * 60 * 1_000_000_000 // 2h
	f.cfg.Environments[0].MaxSessionTTL = 60 * 60 * 1_000_000_000          // 1h
	a := agent("alice")
	b := f.start(a, "")

	rec, err := f.store.Get(context.Background(), a.OwnerKey, core.RecordBrowser, b.ID)
	if err != nil || rec.IdleTimeout != time.Hour {
		t.Fatalf("idle timeout = %v, %v; want the session lifetime", rec.IdleTimeout, err)
	}
}

// Using a browser resets its idle clock: asking for the CDP address, and
// what a connected client sends. What the page sends does not.
func TestBrowserActivityIsWhatTheClientDoes(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.svc.touchEvery = 20 * time.Millisecond
	f.up.chatter.Store(true)

	a := agent("alice")
	r := NewReaper(f.svc, 24*time.Hour)
	b := f.start(a, "")

	// 1. A control call is activity.
	f.advance(14 * time.Minute)

	_, _, err := f.svc.Connect(coretest.Ctx(a), b.ID)
	if err != nil {
		t.Fatal(err)
	}

	f.advance(14 * time.Minute)
	r.Sweep(context.Background())

	if f.state(a, b.ID) != core.StateReady {
		t.Fatal("a browser that was just used was stopped as idle")
	}

	// 2. A connected client that keeps sending keeps the browser.
	c, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(a))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", status)
	}

	lastActive := func() time.Time {
		rec, gerr := f.store.Get(context.Background(), a.OwnerKey, core.RecordBrowser, b.ID)
		if gerr != nil {
			t.Fatal(gerr)
		}

		return rec.LastActive
	}

	f.advance(14 * time.Minute)

	mark := f.svc.now()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	eventually(t, "client traffic to reset the idle clock", func() bool {
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"id":1,"method":"Page.reload"}`))

		return !lastActive().Before(mark)
	})

	f.advance(14 * time.Minute)
	r.Sweep(context.Background())

	if f.state(a, b.ID) != core.StateReady {
		t.Fatal("a browser with an active CDP client was stopped as idle")
	}

	// 3. The connection stays open but the client goes quiet. The page
	// keeps sending events; they are not activity, so the browser goes.
	go func() {
		for {
			if _, _, rerr := c.Read(context.Background()); rerr != nil {
				return
			}
		}
	}()

	time.Sleep(100 * time.Millisecond) // several touch intervals of page events only
	f.advance(16 * time.Minute)

	// Nothing the page sent in the meantime moved the clock.
	time.Sleep(100 * time.Millisecond)

	if got := lastActive(); f.svc.now().Sub(got) < 15*time.Minute {
		t.Fatalf("page events reset the idle clock: last active %s ago", f.svc.now().Sub(got))
	}

	r.Sweep(context.Background())

	if f.state(a, b.ID) != core.StateStopped || f.fake.aliveSessions() != 0 || f.slots(a) != 0 {
		t.Fatalf("idle connection: state %s, sessions %d, slots %d", f.state(a, b.ID), f.fake.aliveSessions(), f.slots(a))
	}

	eventually(t, "the idle connection to be closed", func() bool { return f.up.active.Load() == 0 })
}

// The lifetime ends a browser under human control too.
func TestHumanControlDoesNotOutliveTheLifetime(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b, bot, _, handle := takeover(t, f)

	_, err := f.svc.SetBrowserControl(coretest.Ctx(person("alice")), handle, ControlHuman)
	if err != nil {
		t.Fatal(err)
	}

	f.advance(9 * time.Hour)
	NewReaper(f.svc, 24*time.Hour).Sweep(context.Background())

	if f.state(bot, b.ID) != core.StateStopped || f.slots(bot) != 0 {
		t.Fatal("a browser under human control outlived its lifetime")
	}
}

// A stop that AWS never confirms keeps the record stopping and its slot
// held, and is tried again on every sweep, until the session has certainly
// ended by itself. Then the record is written off.
func TestReaperWritesOffAStopThatIsNeverConfirmed(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	r := NewReaper(f.svc, 24*time.Hour)
	b := f.start(a, "")

	for range 50 {
		f.fake.stopErrs = append(f.fake.stopErrs, &DownstreamError{Kind: ErrorRejected, Err: errors.New("denied")})
	}

	f.advance(16 * time.Minute)
	r.Sweep(context.Background())
	r.Sweep(context.Background())

	if f.state(a, b.ID) != core.StateStopping || f.slots(a) != 1 || f.fake.count("stop") != 2 {
		t.Fatalf("unconfirmed stop: state %s, slots %d, stops %d", f.state(a, b.ID), f.slots(a), f.fake.count("stop"))
	}

	// The browser is refused meanwhile.
	_, _, err := f.svc.Connect(coretest.Ctx(a), b.ID)
	wantCode(t, err, core.CodeUnsupported)

	f.advance(8*time.Hour + createWindow + 2*callTimeout)
	r.Sweep(context.Background())

	if f.state(a, b.ID) != core.StateStopped || f.slots(a) != 0 {
		t.Fatalf("after the lifetime: state %s, slots %d", f.state(a, b.ID), f.slots(a))
	}

	var written bool

	for _, ev := range f.auditor.All() {
		written = written || (ev.Background && ev.Reason == "written_off")
	}

	if !written {
		t.Fatal("the write-off was not audited")
	}
}

// A session AWS ended behind the record is noticed when its stream cannot be
// reached: the browser is recorded as stopped and its slot is free at once.
func TestSessionEndedAtAWSIsNoticedOnConnect(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "")
	url, tok := f.wsURL(f.svc.cdpURL(b.ID)), f.token(a)

	// The stream fails but the session is alive: nothing changes.
	f.up.refuse.Store(true)

	_, status := f.dial(url, tok)
	if status != http.StatusServiceUnavailable || f.state(a, b.ID) != core.StateReady || f.slots(a) != 1 {
		t.Fatalf("stream failure of a live session: status %d, state %s", status, f.state(a, b.ID))
	}

	// AWS ended the session.
	f.fake.mu.Lock()
	for id := range f.fake.alive {
		f.fake.alive[id] = false
	}
	f.fake.mu.Unlock()

	_, status = f.dial(url, tok)
	if status == http.StatusSwitchingProtocols || status == http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want the browser reported as ended", status)
	}

	if f.state(a, b.ID) != core.StateStopped || f.slots(a) != 0 {
		t.Fatalf("ended session: state %s, slots %d", f.state(a, b.ID), f.slots(a))
	}

	got, err := f.svc.Get(coretest.Ctx(a), b.ID)
	if err != nil || got.State != core.StateStopped {
		t.Fatalf("get = %+v, %v", got, err)
	}
}

// Explicit stop in every state ends the session and frees the slot once.
func TestStopInEveryState(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	ctx := coretest.Ctx(a)

	// Expired but not reaped.
	b := f.start(a, "")
	f.advance(9 * time.Hour)

	got, err := f.svc.Stop(ctx, b.ID, "")
	if err != nil || got.State != core.StateStopped || f.slots(a) != 0 || f.fake.aliveSessions() != 0 {
		t.Fatalf("stop of an expired browser: %+v, %v, slots %d", got, err, f.slots(a))
	}

	// Already gone at AWS.
	b = f.start(a, "")

	f.fake.mu.Lock()
	for id := range f.fake.alive {
		f.fake.alive[id] = false
	}
	f.fake.mu.Unlock()

	got, err = f.svc.Stop(ctx, b.ID, "")
	if err != nil || got.State != core.StateStopped || f.slots(a) != 0 {
		t.Fatalf("stop of a browser that is gone at AWS: %+v, %v, slots %d", got, err, f.slots(a))
	}

	// Stopped: a repeat succeeds and frees nothing twice.
	other := f.start(a, "")

	got, err = f.svc.Stop(ctx, b.ID, "")
	if err != nil || got.State != core.StateStopped || f.slots(a) != 1 {
		t.Fatalf("repeated stop: %+v, %v, slots %d", got, err, f.slots(a))
	}

	_, err = f.svc.Stop(ctx, other.ID, "")
	if err != nil || f.slots(a) != 0 {
		t.Fatalf("stop: %v, slots %d", err, f.slots(a))
	}
}

// Shutting the process down closes its CDP connections cleanly and frees
// their leases, and stops no browser.
func TestCloseEndsConnectionsAndKeepsBrowsers(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "")
	url, tok := f.wsURL(f.svc.cdpURL(b.ID)), f.token(a)

	c, status := f.dial(url, tok)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", status)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan struct{})

	go func() {
		defer close(done)

		_ = f.svc.Close(ctx)
	}()

	if code := closedWith(t, c); code != websocket.StatusGoingAway {
		t.Fatalf("close status = %d, want 1001", code)
	}

	<-done

	if ctx.Err() != nil {
		t.Fatal("Close did not return when the connection had ended")
	}

	// Another replica can take the connection at once.
	free, err := f.store.AcquireLease(context.Background(), leaseKey(b.ID), "another-replica", time.Second)
	if err != nil || !free {
		t.Fatalf("the connection lease was not released: %v, %v", free, err)
	}

	if f.state(a, b.ID) != core.StateReady || f.fake.aliveSessions() != 1 || f.slots(a) != 1 {
		t.Fatal("shutting down stopped a browser")
	}

	// This replica takes no new connection.
	_, status = f.dial(url, tok)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status after Close = %d, want 503", status)
	}
}

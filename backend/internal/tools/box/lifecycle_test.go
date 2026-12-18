package box

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

// The reaper acts with the maintenance role only, for both backends, and an
// idle box of either is stopped downstream with its slot released.
func TestReaperUsesTheMaintenanceRoleForBothBackends(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	r := NewReaper(f.svc)
	code := mustCreate(t, f, "a", CreateRequest{Environment: "code", IdleTimeout: time.Minute})
	tools := mustCreate(t, f, "a", CreateRequest{Environment: "tools", IdleTimeout: time.Minute})
	principalCalls := f.aws.Calls

	f.clock.Add(2 * time.Minute)

	if n := sweep(t, r); n != 2 {
		t.Fatalf("handled %d records, want both idle boxes", n)
	}

	if f.aws.Calls != principalCalls {
		t.Fatal("the reaper used a principal's AWS session")
	}

	for _, id := range []string{code.ID, tools.ID} {
		if rec := f.record(t, "a", id); rec.State != core.StateStopped || rec.QuotaHeld {
			t.Fatalf("box %s: state %s, quota held %v", id, rec.State, rec.QuotaHeld)
		}
	}

	if f.held() != 0 || f.be.live() != 0 || f.rt.live() != 0 {
		t.Fatalf("held = %d, live = %d and %d", f.held(), f.be.live(), f.rt.live())
	}
}

// A box of an environment that names no timeouts still ends: idle after the
// default 15 minutes, and at eight hours whatever happens.
func TestDefaultsWhenTheEnvironmentNamesNothing(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	r := NewReaper(f.svc)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "tools"})

	rec := f.record(t, "a", b.ID)
	if rec.IdleTimeout != 15*time.Minute || rec.ExpiresAt.Sub(rec.CreatedAt) != 8*time.Hour {
		t.Fatalf("idle = %v, lifetime = %v", rec.IdleTimeout, rec.ExpiresAt.Sub(rec.CreatedAt))
	}

	f.clock.Add(14 * time.Minute)
	sweep(t, r)

	if f.record(t, "a", b.ID).State != core.StateReady {
		t.Fatal("stopped before the default idle timeout")
	}

	f.clock.Add(2 * time.Minute)
	sweep(t, r)

	if f.record(t, "a", b.ID).State != core.StateStopped || f.rt.live() != 0 || f.held() != 0 {
		t.Fatal("an idle box outlived the default idle timeout")
	}
}

// A stop that cannot be confirmed (the case of a runtime with JWT inbound
// authentication, which the maintenance role cannot stop) keeps the record
// stopping and its slot held, with fewer and fewer attempts, until the
// session has certainly ended by itself. Then it is written off.
func TestReaperWritesOffAStopThatCannotBeConfirmed(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	r := NewReaper(f.svc)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "tools", IdleTimeout: time.Minute})
	f.rt.stopErr = errors.New("AccessDeniedException: Authorization method mismatch")

	f.clock.Add(2 * time.Minute)

	if n := sweep(t, r); n != 0 {
		t.Fatalf("handled = %d, want the record left for later", n)
	}

	rec := f.record(t, "a", b.ID)
	if rec.State != core.StateStopping || !rec.QuotaHeld || f.held() != 1 {
		t.Fatalf("state = %s, held = %d", rec.State, f.held())
	}

	// The box takes no work meanwhile.
	err := f.svc.ExecuteCommand(f.ctx("a"), b.ID, CommandRequest{Command: "true"}, discard)
	wantCode(t, err, core.CodeUnsupported)

	// Sweeps in quick succession do not hammer AWS.
	f.rt.mu.Lock()
	stops := f.rt.stops
	f.rt.mu.Unlock()

	sweep(t, r)
	sweep(t, r)

	f.rt.mu.Lock()
	again := f.rt.stops
	f.rt.mu.Unlock()

	if again != stops {
		t.Fatalf("%d more stops within the retry pause", again-stops)
	}

	// Within the eight hours a session can live, nothing is written off.
	f.clock.Add(7 * time.Hour)
	sweep(t, r)

	if f.record(t, "a", b.ID).State != core.StateStopping || f.held() != 1 {
		t.Fatal("written off while the session may still run")
	}

	f.clock.Add(2 * time.Hour)
	sweep(t, r)

	rec = f.record(t, "a", b.ID)
	if rec.State != core.StateStopped || rec.QuotaHeld || f.held() != 0 {
		t.Fatalf("after the longest lifetime: state = %s, held = %d", rec.State, f.held())
	}

	var written bool

	for _, ev := range f.auditor.All() {
		written = written || (ev.Background && strings.HasSuffix(ev.Reason, "written_off") && ev.OwnerKey == "owner-a")

		if strings.Contains(ev.Reason, "AccessDenied") {
			t.Fatalf("an audit record quotes the downstream error: %q", ev.Reason)
		}
	}

	if !written {
		t.Fatal("the write-off was not audited")
	}

	// A second sweep frees nothing twice.
	sweep(t, r)

	if f.held() != 0 {
		t.Fatalf("held = %d", f.held())
	}
}

// Explicit stop ends the session and frees the slot once, whatever state
// the box is in.
func TestStopInEveryState(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	// Over, and the reaper has not come by.
	expired := mustCreate(t, f, "a", CreateRequest{Environment: "code", IdleTimeout: time.Minute})
	f.clock.Add(2 * time.Minute)

	b, err := f.svc.Stop(f.ctx("a"), expired.ID)
	if err != nil || b.State != core.StateStopped || f.held() != 0 || f.be.live() != 0 {
		t.Fatalf("stop of an idle box: %+v, %v, held %d, live %d", b, err, f.held(), f.be.live())
	}

	// Left stopping by a replica that died.
	half := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	rec := f.record(t, "a", half.ID)
	rec.State = core.StateStopping

	err = f.store.Update(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}

	b, err = f.svc.Stop(f.ctx("a"), half.ID)
	if err != nil || b.State != core.StateStopped || f.held() != 0 || f.be.live() != 0 {
		t.Fatalf("stop of a stopping box: %+v, %v, held %d, live %d", b, err, f.held(), f.be.live())
	}

	// The session is already gone downstream: the backend's stop is a
	// success, the record ends, the slot is freed.
	gone := mustCreate(t, f, "a", CreateRequest{Environment: "code"})

	f.be.mu.Lock()
	for _, id := range f.be.sessions {
		f.be.stopped[id] = true
	}
	f.be.mu.Unlock()

	b, err = f.svc.Stop(f.ctx("a"), gone.ID)
	if err != nil || b.State != core.StateStopped || f.held() != 0 {
		t.Fatalf("stop of a box that is gone downstream: %+v, %v, held %d", b, err, f.held())
	}

	// Stopped: a repeat succeeds and frees nothing twice.
	other := mustCreate(t, f, "a", CreateRequest{Environment: "code"})

	b, err = f.svc.Stop(f.ctx("a"), gone.ID)
	if err != nil || b.State != core.StateStopped || f.held() != 1 {
		t.Fatalf("repeated stop: %+v, %v, held %d", b, err, f.held())
	}

	// A stop the downstream refuses is reported, and the slot stays held:
	// the session may still be running.
	f.be.stopErr = errors.New("throttled")

	_, err = f.svc.Stop(f.ctx("a"), other.ID)
	wantCode(t, err, core.CodeUnavailable)

	if f.record(t, "a", other.ID).State != core.StateStopping || f.held() != 1 {
		t.Fatal("a refused stop released the slot")
	}

	f.be.stopErr = nil

	b, err = f.svc.Stop(f.ctx("a"), other.ID)
	if err != nil || b.State != core.StateStopped || f.held() != 0 || f.be.live() != 0 {
		t.Fatalf("retried stop: %+v, %v, held %d", b, err, f.held())
	}
}

// A command that runs longer than the idle timeout keeps its box: the box
// is in use for as long as the call runs, and idle counts from its end.
func TestLongCommandKeepsTheBoxActive(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	r := NewReaper(f.svc)
	// Three seconds: activity is then recorded every second.
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code", IdleTimeout: 3 * time.Second})

	f.be.opHook = func() {
		// The command runs for "five seconds": longer than the idle limit.
		for range 2 {
			f.clock.Add(2500 * time.Millisecond)
			time.Sleep(1200 * time.Millisecond) // a touch tick

			if n := sweep(t, r); n != 0 {
				t.Errorf("the reaper handled %d records while a command was running", n)
			}
		}
	}

	err := f.svc.ExecuteCommand(f.ctx("a"), b.ID, CommandRequest{Command: "make"}, discard)
	if err != nil {
		t.Fatalf("the command of a busy box: %v", err)
	}

	f.be.opHook = nil

	if f.record(t, "a", b.ID).State != core.StateReady {
		t.Fatal("a box was stopped as idle while its command was running")
	}

	// Idle counts from the end of the command.
	f.clock.Add(2 * time.Second)
	sweep(t, r)

	if f.record(t, "a", b.ID).State != core.StateReady {
		t.Fatal("idle was not counted from the end of the command")
	}

	f.clock.Add(2 * time.Second)
	sweep(t, r)

	if f.record(t, "a", b.ID).State != core.StateStopped {
		t.Fatal("the box was not stopped after it went idle")
	}
}

// An open shell on which nothing is typed or printed keeps its box: somebody
// is attached. Idle counts from the moment the shell is closed, and an
// abandoned box is then stopped as before.
func TestSilentShellKeepsTheBoxActive(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	r := NewReaper(f.svc)
	sh := newPipeShell()
	f.rt.shell = func() ShellConn { return sh }
	// Three seconds: activity is then recorded every second.
	b := mustCreate(t, f, "a", CreateRequest{Environment: "tools", IdleTimeout: 3 * time.Second})

	conn, err := f.svc.Shell(f.ctx("a"), b.ID, TermSize{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}

	// "Five seconds" of an open terminal with no traffic at all.
	for range 2 {
		f.clock.Add(2500 * time.Millisecond)
		time.Sleep(1200 * time.Millisecond) // a touch tick

		if n := sweep(t, r); n != 0 {
			t.Fatalf("the reaper handled %d records under an open shell", n)
		}
	}

	if sh.reads.Load() != 0 || len(sh.in) != 0 {
		t.Fatal("the test's shell was not silent")
	}

	if err = conn.Close(); err != nil {
		t.Fatal(err)
	}

	// Closing twice is harmless.
	_ = conn.Close()

	// Idle counts from the close.
	f.clock.Add(2 * time.Second)
	sweep(t, r)

	if f.record(t, "a", b.ID).State != core.StateReady {
		t.Fatal("idle was not counted from the close of the shell")
	}

	f.clock.Add(2 * time.Second)
	sweep(t, r)

	if f.record(t, "a", b.ID).State != core.StateStopped {
		t.Fatal("the box was not stopped after its shell was closed and it went idle")
	}
}

type chunked struct {
	chunks int
	each   func()
}

func (c *chunked) Read(p []byte) (int, error) {
	if c.chunks == 0 {
		return 0, io.EOF
	}

	c.chunks--
	c.each()

	return copy(p, "data"), nil
}

func (*chunked) Close() error { return nil }

type duplex struct {
	chunked
}

func (*duplex) Write(p []byte) (int, error) { return len(p), nil }

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// What goes through a port or the daemon is activity while it is in use: a
// request, a response still being read, what the client writes on an
// upgraded connection. What the box pushes on an upgraded connection is not.
func TestStreamsAreActivityWhileInUse(t *testing.T) {
	t.Parallel()

	marks := 0
	mark := func() { marks++ }

	// An ordinary response: every chunk read counts.
	resp := &http.Response{Body: &chunked{chunks: 3, each: func() {}}}
	withActivity(resp, mark)

	_, err := io.ReadAll(resp.Body)
	if err != nil || marks != 3 {
		t.Fatalf("reading a body: %d marks, %v", marks, err)
	}

	// An upgraded connection: writes count, reads do not, and the body is
	// still writable for the reverse proxy.
	marks = 0
	resp = &http.Response{StatusCode: http.StatusSwitchingProtocols, Body: &duplex{chunked{chunks: 3, each: func() {}}}}
	withActivity(resp, mark)

	rwc, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		t.Fatal("the body of an upgraded connection lost its Write")
	}

	_, _ = io.ReadAll(rwc)

	if marks != 0 {
		t.Fatalf("what the box pushed counted as activity %d times", marks)
	}

	_, _ = rwc.Write([]byte("ping"))

	if marks != 1 {
		t.Fatalf("a client write: %d marks", marks)
	}

	// No body, no wrapper.
	withActivity(nil, mark)
	withActivity(&http.Response{}, mark)
	withActivity(&http.Response{Body: http.NoBody}, mark)
}

// End to end through the port transport: a download that lasts longer than
// the idle timeout keeps the box, and an idle box whose port nobody uses is
// stopped.
func TestPortDownloadKeepsTheBoxActive(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	r := NewReaper(f.svc)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "tools", IdleTimeout: 3 * time.Second})

	pt, err := f.svc.Port(f.ctx("a"), b.ID, 8080)
	if err != nil {
		t.Fatal(err)
	}

	at, ok := pt.Transport.(*activeTransport)
	if !ok {
		t.Fatalf("transport is %T", pt.Transport)
	}

	// The box serves a slow download.
	at.next = roundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: &chunked{chunks: 2, each: func() {
			f.clock.Add(2500 * time.Millisecond)
			time.Sleep(1200 * time.Millisecond)
		}}}, nil
	})

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, pt.BaseURL+"/big", nil)

	resp, err := pt.Transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	sweep(t, r)

	if f.record(t, "a", b.ID).State != core.StateReady {
		t.Fatal("a box was stopped as idle during a download from its port")
	}

	f.clock.Add(4 * time.Second)
	sweep(t, r)

	if f.record(t, "a", b.ID).State != core.StateStopped || f.rt.live() != 0 {
		t.Fatal("an idle box with a port was not stopped")
	}
}

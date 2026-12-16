package browser

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
)

// beat sends one heartbeat as alice and returns the answer.
func (f *fixture) beat(handle string) *ViewStatus {
	f.t.Helper()

	st, err := f.svc.Heartbeat(coretest.Ctx(person("alice")), handle)
	if err != nil {
		f.t.Fatalf("heartbeat: %v", err)
	}

	return st
}

func (f *fixture) rec(p *core.Principal, id string) *core.Record {
	f.t.Helper()

	rec, err := f.store.Get(context.Background(), p.OwnerKey, core.RecordBrowser, id)
	if err != nil {
		f.t.Fatalf("get record: %v", err)
	}

	return rec
}

// background reports whether the reaper audited reason for action.
func (f *fixture) background(action core.Action, reason string) bool {
	for _, ev := range f.auditor.All() {
		if ev.Background && ev.Action == action && ev.Reason == reason {
			return true
		}
	}

	return false
}

// A heartbeat is accepted from the signed-in user of the view request and
// from nobody else; everyone else learns nothing.
func TestHeartbeatOnlyTheViewingUser(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b, bot, _, handle := takeover(t, f)

	st := f.beat(handle)
	if st.Ended || st.Control != ControlAgent || !st.ExpiresAt.Equal(f.rec(bot, b.ID).ExpiresAt) {
		t.Fatalf("heartbeat = %+v", st)
	}

	for name, p := range map[string]*core.Principal{
		"the agent acting for the user": bot, "another user": person("bob"), "a workload": workload("ci"),
	} {
		_, err := f.svc.Heartbeat(coretest.Ctx(p), handle)
		if !core.IsCode(err, core.CodeNotFound) {
			t.Fatalf("%s sent a heartbeat: %v", name, err)
		}
	}

	for _, bad := range []string{"", "nope", core.NewID(), handle + "0"} {
		_, err := f.svc.Heartbeat(coretest.Ctx(person("alice")), bad)
		wantCode(t, err, core.CodeNotFound)
	}

	// Policy and scope apply to every heartbeat.
	_, err := f.svc.Heartbeat(coretest.Ctx(person("alice", core.ScopeBrowserUse)), handle)
	wantCode(t, err, core.CodeForbidden)

	// The transport reports the same.
	resp, err := ViewServer(f.svc).Heartbeat(coretest.Ctx(person("alice")),
		&agentboxv1.HeartbeatRequest{ControlHandle: handle})
	if err != nil || resp.GetEnded() || resp.GetControl() != agentboxv1.ViewControl_VIEW_CONTROL_AGENT ||
		resp.GetExpireTime() == nil {
		t.Fatalf("rpc heartbeat: %v, %v", err, resp)
	}
}

// Someone watching without control keeps the browser alive like a client
// that uses it, but never beyond its lifetime; and the handle lives as long
// as its heartbeats and ten minutes more.
func TestWatchingIsActivityUntilTheLifetimeEnds(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b, bot, c, handle := takeover(t, f)
	r := NewReaper(f.svc, 24*time.Hour)
	expires := f.rec(bot, b.ID).ExpiresAt

	_ = c.CloseNow()

	// Far beyond the idle limit, with a heartbeat every nine minutes.
	for range 10 {
		f.advance(9 * time.Minute)

		if st := f.beat(handle); st.Ended || st.Control != ControlAgent {
			t.Fatalf("heartbeat while watching = %+v", st)
		}

		r.Sweep(context.Background())
	}

	if f.state(bot, b.ID) != core.StateReady {
		t.Fatal("a browser somebody is watching was stopped as idle")
	}

	if got := f.rec(bot, b.ID); !got.ExpiresAt.Equal(expires) || got.IdleTimeout != defaultIdleTimeout {
		t.Fatalf("heartbeats changed the lifetime or the idle limit: %v, %v", got.ExpiresAt, got.IdleTimeout)
	}

	// Up to the absolute lifetime and no further.
	ended := false

	for range 60 {
		f.advance(9 * time.Minute)

		st, err := f.svc.Heartbeat(coretest.Ctx(person("alice")), handle)
		if err != nil || st.Ended {
			ended = true

			break
		}
	}

	r.Sweep(context.Background())

	if !ended || f.state(bot, b.ID) != core.StateStopped || !f.background(core.ActionBrowserStop, reasonExpired) {
		t.Fatalf("watched browser at its lifetime: ended %v, state %s, %v", ended, f.state(bot, b.ID), f.reasons())
	}
}

func TestHandleExpiresWithoutHeartbeats(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	_, _, _, handle := takeover(t, f)
	alice := coretest.Ctx(person("alice"))

	// Renewed by each use.
	for range 3 {
		f.advance(controlHandleTTL - time.Minute)
		f.beat(handle)
	}

	f.advance(controlHandleTTL + time.Second)

	_, err := f.svc.Heartbeat(alice, handle)
	wantCode(t, err, core.CodeNotFound)

	_, err = f.svc.SetBrowserControl(alice, handle, ControlHuman)
	wantCode(t, err, core.CodeNotFound)
}

// A browser under human control stays with the person while the view page
// sends heartbeats, however long, and goes back to the agent when it stops.
func TestReaperReturnsControlWhenTheViewPageIsGone(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b, bot, _, handle := takeover(t, f)
	alice := coretest.Ctx(person("alice"))
	session := f.fake.byName[f.fake.starts[0].Name]
	r := NewReaper(f.svc, 24*time.Hour)
	url, tok := f.wsURL(f.svc.cdpURL(b.ID)), f.token(bot)

	_, err := f.svc.SetBrowserControl(alice, handle, ControlHuman)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Twenty minutes with heartbeats: longer than the idle limit.
	for range 48 {
		f.advance(25 * time.Second)

		if st := f.beat(handle); st.Control != ControlHuman {
			t.Fatalf("heartbeat under human control = %+v", st)
		}

		r.Sweep(context.Background())
	}

	if got := f.rec(bot, b.ID); got.State != core.StateReady || got.Meta[metaControl] != controlHuman {
		t.Fatalf("with heartbeats: state %s, control %s", got.State, got.Meta[metaControl])
	}

	// 2. The page is gone. Within the grace nothing happens.
	f.advance(viewGrace - 5*time.Second)
	r.Sweep(context.Background())

	if got := f.rec(bot, b.ID); got.Meta[metaControl] != controlHuman {
		t.Fatal("control was returned before the grace was over")
	}

	awsCalls, automation := f.aws.Calls, f.fake.count("automation")

	f.advance(10 * time.Second)
	r.Sweep(context.Background())

	got := f.rec(bot, b.ID)
	if got.State != core.StateReady || got.Meta[metaControl] != controlAgent || got.Meta[metaControlHandle] != "" ||
		got.IdleTimeout != defaultIdleTimeout || got.Meta[metaResume] == "" {
		t.Fatalf("after the grace: state %s, meta %v, idle %s", got.State, got.Meta, got.IdleTimeout)
	}

	if !f.background(core.ActionBrowserControl, "control_returned_view_gone") {
		t.Fatalf("the return of control was not audited: %v", f.reasons())
	}

	// The reaper called nothing at AWS: it may not resume a stream.
	if f.aws.Calls != awsCalls || f.fake.count("automation") != automation || f.fake.automationOf(session) {
		t.Fatal("the reaper called AWS to return control")
	}

	// A second sweep changes nothing, and the idle limit runs from the return.
	f.advance(14 * time.Minute)
	r.Sweep(context.Background())

	if f.state(bot, b.ID) != core.StateReady {
		t.Fatal("the idle limit did not start at the return of control")
	}

	// 3. The page comes back: it is told, and may take the browser again.
	// (Its handle is ten minutes old by now; a page that was hidden for less
	// than that still holds a valid one, which is the next test.)
	_, err = f.svc.Heartbeat(alice, handle)
	wantCode(t, err, core.CodeNotFound)

	// 4. The agent connects: its session resumes the stream first.
	view, err := f.svc.Get(coretest.Ctx(bot), b.ID)
	if err != nil || view.Control != ControlAgent {
		t.Fatalf("get: %v, %+v", err, view)
	}

	f.fake.mu.Lock()
	f.fake.automationErrs = []error{&DownstreamError{Kind: ErrorUnknown, Err: errors.New("timeout")}}
	f.fake.mu.Unlock()

	if _, status := f.dial(url, tok); status != http.StatusServiceUnavailable {
		t.Fatalf("upgrade when the resume failed: status %d, want 503", status)
	}

	conn, status := f.dial(url, tok)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade after the return of control: status %d", status)
	}

	echo(t, conn, "back")

	if !f.fake.automationOf(session) || f.rec(bot, b.ID).Meta[metaResume] != "" {
		t.Fatal("the automation stream was not resumed by the connecting agent")
	}

	// 5. Left alone again, the browser ends as idle.
	_ = conn.CloseNow()

	f.advance(16 * time.Minute)
	r.Sweep(context.Background())

	if f.state(bot, b.ID) != core.StateStopped || !f.background(core.ActionBrowserStop, reasonIdle) {
		t.Fatalf("after the return: state %s, %v", f.state(bot, b.ID), f.reasons())
	}
}

// The person comes back to a page whose control was returned: the heartbeat
// says so, and the same handle takes the browser again or hands it back
// properly.
func TestThePageLearnsThatControlWasReturned(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b, bot, _, handle := takeover(t, f)
	alice := coretest.Ctx(person("alice"))
	session := f.fake.byName[f.fake.starts[0].Name]
	r := NewReaper(f.svc, 24*time.Hour)

	_, err := f.svc.SetBrowserControl(alice, handle, ControlHuman)
	if err != nil {
		t.Fatal(err)
	}

	f.advance(viewGrace + time.Second)
	r.Sweep(context.Background())

	if st := f.beat(handle); st.Ended || st.Control != ControlAgent {
		t.Fatalf("heartbeat after the return = %+v", st)
	}

	// Handing back from the page resumes the stream the reaper could not.
	got, err := f.svc.SetBrowserControl(alice, handle, ControlAgent)
	if err != nil || got != ControlAgent || !f.fake.automationOf(session) || f.rec(bot, b.ID).Meta[metaResume] != "" {
		t.Fatalf("hand back after the return: %v, %s, meta %v", err, got, f.rec(bot, b.ID).Meta)
	}

	// Taking it again works, with the grace in force again.
	got, err = f.svc.SetBrowserControl(alice, handle, ControlHuman)
	if err != nil || got != ControlHuman || f.fake.automationOf(session) {
		t.Fatalf("take over again: %v, %s", err, got)
	}

	if rec := f.rec(bot, b.ID); rec.IdleTimeout != viewGrace || rec.Meta[metaIdle] != defaultIdleTimeout.String() {
		t.Fatalf("under human control: idle %s, meta %v", rec.IdleTimeout, rec.Meta)
	}

	// The owner stops the browser: the page is told that it has ended.
	_, err = f.svc.Stop(coretest.Ctx(bot), b.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	if st := f.beat(handle); !st.Ended || st.Control != "" {
		t.Fatalf("heartbeat on a stopped browser = %+v", st)
	}

	resp, err := ViewServer(f.svc).Heartbeat(alice, &agentboxv1.HeartbeatRequest{ControlHandle: handle})
	if err != nil || !resp.GetEnded() || resp.GetControl() != agentboxv1.ViewControl_VIEW_CONTROL_UNSPECIFIED ||
		resp.GetExpireTime() != nil {
		t.Fatalf("rpc heartbeat on a stopped browser: %v, %v", err, resp)
	}
}

// A pause AWS never confirmed does not shut automation out for good either:
// without a view page it is undone like a takeover.
func TestUnconfirmedPauseIsReturnedWithoutAViewPage(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b, bot, _, handle := takeover(t, f)
	r := NewReaper(f.svc, 24*time.Hour)

	f.fake.mu.Lock()
	f.fake.automationErrs = []error{&DownstreamError{Kind: ErrorUnknown, Err: errors.New("timeout")}}
	f.fake.mu.Unlock()

	_, err := f.svc.SetBrowserControl(coretest.Ctx(person("alice")), handle, ControlHuman)
	wantCode(t, err, core.CodeUnavailable)

	f.advance(viewGrace + time.Second)
	r.Sweep(context.Background())

	conn, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(bot))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade after an abandoned pause: status %d", status)
	}

	echo(t, conn, "back")
}

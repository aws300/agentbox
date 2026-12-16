package browser

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

// requestView has the agent ask for a view and returns the reference of the
// link.
func (f *fixture) requestView(p *core.Principal, browserID string) string {
	f.t.Helper()

	page, expires, err := f.svc.RequestLiveView(coretest.Ctx(p), browserID)
	if err != nil {
		f.t.Fatalf("request live view: %v", err)
	}

	ref, ok := strings.CutPrefix(page, testView+"/view/")
	if !ok || len(ref) != 32 || strings.ContainsAny(ref, "?&=") {
		f.t.Fatalf("view page link = %q", page)
	}

	if ttl := time.Until(expires); ttl > viewRequestTTL || ttl < 4*time.Minute {
		f.t.Fatalf("view request ttl = %s, want about 5m", ttl)
	}

	return ref
}

func TestLiveViewDelegatedRequestsAndTheSameUserRedeems(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	bot := agent("alice")
	b := f.start(bot, "shop")
	ref := f.requestView(bot, b.ID)
	alice := coretest.Ctx(person("alice"))

	// The page describes the request to the user. Looking consumes nothing,
	// however often it happens (GET, link preview, reload).
	for range 3 {
		info, err := f.svc.GetLiveViewRequest(alice, ref)
		if err != nil || info.BrowserName != "shop" || info.Environment != "browser" {
			t.Fatalf("peek: %v, %+v", err, info)
		}
	}

	lv, err := f.svc.RedeemLiveView(alice, ref)
	if err != nil {
		t.Fatalf("redeem: %v", err)
	}

	u, err := url.Parse(lv.URL)
	if err != nil {
		t.Fatal(err)
	}

	q := u.Query()
	session := f.fake.byName[f.fake.starts[0].Name]

	if u.Path != "/browser-streams/aws.browser.v1/sessions/"+session+"/live-view" ||
		q.Get("X-Amz-Expires") != "60" || q.Get("X-Amz-Signature") == "" ||
		q.Get("X-Amz-Security-Token") != "session-token" ||
		!strings.HasPrefix(q.Get("X-Amz-Credential"), "AKIDEXAMPLE/") ||
		!strings.HasSuffix(q.Get("X-Amz-Credential"), "/us-west-2/bedrock-agentcore/aws4_request") {
		t.Fatalf("presigned address is not as expected: path %s, query keys %v", u.Path, keys(q))
	}

	if lv.ViewportWidth != 1456 || lv.ViewportHeight != 819 || lv.ControlHandle == "" ||
		time.Until(lv.ExpiresAt) > liveViewDefaultTTL {
		t.Fatalf("redeem result: %dx%d, handle %q, expires in %s",
			lv.ViewportWidth, lv.ViewportHeight, lv.ControlHandle, time.Until(lv.ExpiresAt))
	}

	// Spent: nobody redeems or even sees it again.
	_, err = f.svc.RedeemLiveView(alice, ref)
	wantCode(t, err, core.CodeNotFound)

	_, err = f.svc.GetLiveViewRequest(alice, ref)
	wantCode(t, err, core.CodeNotFound)

	// The audit trail has the request and the redemption, attributed to the
	// user's own AWS session, and never the address or the reference.
	var requested, redeemed bool

	for _, ev := range f.auditor.All() {
		for _, field := range []string{ev.Reason, ev.Policy, ev.Resource.ID, ev.Resource.Ref, ev.AWSRequestID, ev.SourceIdentity} {
			if strings.Contains(field, "X-Amz") || strings.Contains(field, ref) ||
				strings.Contains(field, lv.ControlHandle) || strings.Contains(field, q.Get("X-Amz-Signature")) {
				t.Fatalf("an audit record holds a capability: %+v", ev)
			}
		}

		requested = requested || (ev.Reason == "view_requested" && ev.Principal.OwnerKey == bot.OwnerKey)
		redeemed = redeemed || (ev.Reason == "view_redeemed" && ev.Principal.Kind == core.KindUser &&
			ev.SourceIdentity == "src-owner-self-alice" && ev.Resource.Ref == b.ID)
	}

	if !requested || !redeemed {
		t.Fatalf("audit: requested %v, redeemed %v: %v", requested, redeemed, f.reasons())
	}
}

func keys(q url.Values) []string {
	out := make([]string, 0, len(q))
	for k := range q {
		out = append(out, k)
	}

	return out
}

func TestLiveViewOnlyTheRequestingUserRedeems(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	bot := agent("alice")
	b := f.start(bot, "")
	ref := f.requestView(bot, b.ID)
	awsBefore := f.aws.Calls

	strangers := map[string]*core.Principal{
		"another user":            person("bob"),
		"another user's agent":    agent("bob"),
		"the agent that asked":    bot, // delegated, not the person
		"a workload":              workload("ci"),
		"a workload with the key": func() *core.Principal { p := workload("ci"); p.UserKey = "user-alice"; return p }(),
		"a user without a key":    func() *core.Principal { p := person("alice"); p.UserKey = ""; return p }(),
	}

	for name, p := range strangers {
		_, err := f.svc.GetLiveViewRequest(coretest.Ctx(p), ref)
		if !core.IsCode(err, core.CodeNotFound) {
			t.Fatalf("%s peeked: %v", name, err)
		}

		_, err = f.svc.RedeemLiveView(coretest.Ctx(p), ref)
		if !core.IsCode(err, core.CodeNotFound) {
			t.Fatalf("%s redeemed: %v", name, err)
		}
	}

	// No principal at all (a link preview, a bare GET): nothing.
	_, err := f.svc.RedeemLiveView(context.Background(), ref)
	wantCode(t, err, core.CodeUnauthenticated)

	// The right user, but the token lacks browser:view, or policy says no.
	_, err = f.svc.RedeemLiveView(coretest.Ctx(person("alice", core.ScopeBrowserUse, core.ScopeBrowserCDP)), ref)
	wantCode(t, err, core.CodeForbidden)

	f.authz.Deny[core.ActionBrowserView] = true

	_, err = f.svc.RedeemLiveView(coretest.Ctx(person("alice")), ref)
	wantCode(t, err, core.CodeForbidden)

	f.authz.Deny[core.ActionBrowserView] = false

	if f.aws.Calls != awsBefore {
		t.Fatal("AWS credentials were requested for a refused redemption")
	}

	// None of that spent the reference.
	_, err = f.svc.RedeemLiveView(coretest.Ctx(person("alice")), ref)
	if err != nil {
		t.Fatalf("the user could not redeem after others tried: %v", err)
	}

	// An unknown reference, and an expired one.
	_, err = f.svc.RedeemLiveView(coretest.Ctx(person("alice")), core.NewID())
	wantCode(t, err, core.CodeNotFound)

	ref = f.requestView(bot, b.ID)
	f.advance(viewRequestTTL + time.Second)

	_, err = f.svc.RedeemLiveView(coretest.Ctx(person("alice")), ref)
	wantCode(t, err, core.CodeNotFound)
}

func TestLiveViewWhoMayAsk(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	// A workload has no user who could confirm.
	ci := workload("ci")
	b := f.start(ci, "")

	_, _, err := f.svc.RequestLiveView(coretest.Ctx(ci), b.ID)
	wantCode(t, err, core.CodeForbidden)

	// A user asks for their own browser and redeems it themself.
	alice := person("alice")
	own := f.start(alice, "")

	_, err = f.svc.RedeemLiveView(coretest.Ctx(alice), f.requestView(alice, own.ID))
	if err != nil {
		t.Fatalf("user redeems their own request: %v", err)
	}

	// The browser stopped between the request and the confirmation.
	ref := f.requestView(alice, own.ID)

	_, err = f.svc.Stop(coretest.Ctx(alice), own.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	_, err = f.svc.RedeemLiveView(coretest.Ctx(alice), ref)
	wantCode(t, err, core.CodeNotFound)

	// Live View switched off.
	f.cfg.Server.ViewPageURL = ""
	other := f.start(alice, "")

	_, _, err = f.svc.RequestLiveView(coretest.Ctx(alice), other.ID)
	wantCode(t, err, core.CodeUnsupported)
}

func TestLiveViewDoubleRedeemIssuesOneAddress(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	bot := agent("alice")
	b := f.start(bot, "")
	ref := f.requestView(bot, b.ID)

	// Two replicas share the store and handle the same confirmation.
	second := NewService(f.cfg, f.gate, f.authz, f.aws, f.auditor,
		WithAgentCore(func(aws.Config) AgentCore { return f.fake }))

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		urls []string
	)

	for i := range 8 {
		svc := f.svc
		if i%2 == 1 {
			svc = second
		}

		wg.Go(func() {
			lv, err := svc.RedeemLiveView(coretest.Ctx(person("alice")), ref)
			if err != nil {
				if !core.IsCode(err, core.CodeNotFound) {
					t.Errorf("loser got %v, want NotFound", err)
				}

				return
			}

			mu.Lock()
			urls = append(urls, lv.URL)
			mu.Unlock()
		})
	}

	wg.Wait()

	if len(urls) != 1 {
		t.Fatalf("%d addresses were issued for one request", len(urls))
	}
}

func TestLiveViewLifetimeIsCapped(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	bot := agent("alice")
	b := f.start(bot, "")

	// By the user's token.
	alice := person("alice")
	alice.ExpiresAt = time.Now().Add(20 * time.Second)

	lv, err := f.svc.RedeemLiveView(coretest.Ctx(alice), f.requestView(bot, b.ID))
	if err != nil || time.Until(lv.ExpiresAt) > 20*time.Second {
		t.Fatalf("address outlives the user's token: %v", err)
	}

	// By AWS's maximum, whatever the environment asks for.
	f.cfg.Environments[0].Browser.LiveViewTTL = 3_600_000_000_000 // 1h, not accepted by config validation

	long := person("alice")
	long.ExpiresAt = time.Now().Add(time.Hour)

	lv, err = f.svc.RedeemLiveView(coretest.Ctx(long), f.requestView(bot, b.ID))
	if err != nil || !strings.Contains(lv.URL, "X-Amz-Expires=300") {
		t.Fatalf("address lifetime is not capped at 300s: %v", err)
	}

	// By what is left of the browser.
	f.advance(8*time.Hour - 30*time.Second)

	ref, _, err := f.svc.RequestLiveView(coretest.Ctx(bot), b.ID)
	if err != nil {
		t.Fatal(err)
	}

	long.ExpiresAt = f.svc.now().Add(time.Hour)

	lv, err = f.svc.RedeemLiveView(coretest.Ctx(long), strings.TrimPrefix(ref, testView+"/view/"))
	if err != nil || f.svc.now().Add(31*time.Second).Before(lv.ExpiresAt) {
		t.Fatalf("address outlives the browser: %v", err)
	}

	_, err = presignLiveView(context.Background(), aws.Credentials{AccessKeyID: "a", SecretAccessKey: "b"},
		"us-west-2", "https://example.test/x", 301*time.Second, time.Now())
	if err == nil {
		t.Fatal("presign accepted more than 300s")
	}
}

// takeover starts a browser for alice's agent, connects a CDP client and has
// alice redeem a view.
func takeover(t *testing.T, f *fixture) (b *Browser, bot *core.Principal, c *websocket.Conn, handle string) {
	t.Helper()

	bot = agent("alice")
	b = f.start(bot, "")

	c, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(bot))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", status)
	}

	echo(t, c, "before")

	lv, err := f.svc.RedeemLiveView(coretest.Ctx(person("alice")), f.requestView(bot, b.ID))
	if err != nil {
		t.Fatalf("redeem: %v", err)
	}

	return b, bot, c, lv.ControlHandle
}

func TestHumanTakeoverDropsAndRefusesAutomation(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b, bot, c, handle := takeover(t, f)
	alice := coretest.Ctx(person("alice"))
	session := f.fake.byName[f.fake.starts[0].Name]
	url, tok := f.wsURL(f.svc.cdpURL(b.ID)), f.token(bot)

	got, err := f.svc.SetBrowserControl(alice, handle, ControlHuman)
	if err != nil || got != ControlHuman {
		t.Fatalf("take over: %v, %s", err, got)
	}

	if f.fake.automationOf(session) {
		t.Fatal("the automation stream was not paused at AWS")
	}

	if code := closedWith(t, c); code != websocket.StatusPolicyViolation {
		t.Fatalf("close status = %d, want 1008", code)
	}

	eventually(t, "upstream to close", func() bool { return f.up.active.Load() == 0 })

	// Everything automation is refused while the person holds the browser.
	if _, status := f.dial(url, tok); status != http.StatusUnprocessableEntity {
		t.Fatalf("upgrade during takeover: status %d, want 422", status)
	}

	_, _, err = f.svc.Connect(coretest.Ctx(bot), b.ID)
	wantCode(t, err, core.CodeUnsupported)

	_, _, err = f.svc.CreateTicket(coretest.Ctx(bot), b.ID)
	wantCode(t, err, core.CodeUnsupported)

	view, err := f.svc.Get(coretest.Ctx(bot), b.ID)
	if err != nil || view.Control != ControlHuman {
		t.Fatalf("get: %v, %+v", err, view)
	}

	// The agent cannot hand the browser back to itself, nor can anyone else.
	for name, p := range map[string]*core.Principal{
		"the agent": bot, "another user": person("bob"), "a workload": workload("ci"),
	} {
		_, err = f.svc.SetBrowserControl(coretest.Ctx(p), handle, ControlAgent)
		if !core.IsCode(err, core.CodeNotFound) {
			t.Fatalf("%s used the control handle: %v", name, err)
		}
	}

	_, err = f.svc.SetBrowserControl(coretest.Ctx(person("alice", core.ScopeBrowserUse)), handle, ControlAgent)
	wantCode(t, err, core.CodeForbidden)

	// The handle outlives its Live View address (at most five minutes).
	f.advance(6 * time.Minute)

	got, err = f.svc.SetBrowserControl(alice, handle, ControlAgent)
	if err != nil || got != ControlAgent || !f.fake.automationOf(session) {
		t.Fatalf("hand back: %v, %s, automation %v", err, got, f.fake.automationOf(session))
	}

	c2, status := f.dial(url, tok)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade after handing back: status %d", status)
	}

	echo(t, c2, "after")

	// The handle expires ten minutes after its last use, whatever it did.
	f.advance(controlHandleTTL + time.Second)

	_, err = f.svc.SetBrowserControl(alice, handle, ControlHuman)
	wantCode(t, err, core.CodeNotFound)
}

func TestTakeoverOnAnotherReplicaDropsTheConnection(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	_, _, c, handle := takeover(t, f)

	// The replica that serves the view page's call is not the one that
	// holds the CDP connection: only the store connects them.
	second := NewService(f.cfg, f.gate, f.authz, f.aws, f.auditor,
		WithAgentCore(func(aws.Config) AgentCore { return f.fake }))

	got, err := second.SetBrowserControl(coretest.Ctx(person("alice")), handle, ControlHuman)
	if err != nil || got != ControlHuman {
		t.Fatalf("take over: %v, %s", err, got)
	}

	if code := closedWith(t, c); code != websocket.StatusPolicyViolation {
		t.Fatalf("close status = %d, want 1008", code)
	}
}

func TestUnconfirmedPauseKeepsRefusingAutomation(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b, bot, c, handle := takeover(t, f)
	alice := coretest.Ctx(person("alice"))
	url, tok := f.wsURL(f.svc.cdpURL(b.ID)), f.token(bot)

	f.fake.mu.Lock()
	f.fake.automationErrs = []error{&DownstreamError{Kind: ErrorUnknown, Err: errors.New("timeout")}}
	f.fake.mu.Unlock()

	_, err := f.svc.SetBrowserControl(alice, handle, ControlHuman)
	wantCode(t, err, core.CodeUnavailable)

	// Not reported as taken over, but closed to automation all the same.
	view, err := f.svc.Get(coretest.Ctx(bot), b.ID)
	if err != nil || view.Control != ControlAgent {
		t.Fatalf("an unconfirmed pause is reported as human control: %v, %+v", err, view)
	}

	if code := closedWith(t, c); code != websocket.StatusPolicyViolation {
		t.Fatalf("close status = %d, want 1008", code)
	}

	if _, status := f.dial(url, tok); status != http.StatusUnprocessableEntity {
		t.Fatalf("upgrade after an unconfirmed pause: status %d, want 422", status)
	}

	_, _, err = f.svc.CreateTicket(coretest.Ctx(bot), b.ID)
	wantCode(t, err, core.CodeUnsupported)

	// It stays that way for as long as nothing gives control back, and the
	// same handle can still finish the takeover.
	f.advance(5 * time.Minute)

	if _, status := f.dial(url, tok); status != http.StatusUnprocessableEntity {
		t.Fatalf("upgrade later: status %d, want 422", status)
	}

	got, err := f.svc.SetBrowserControl(alice, handle, ControlHuman)
	if err != nil || got != ControlHuman {
		t.Fatalf("retry: %v, %s", err, got)
	}

	// A resume that is not confirmed changes nothing either.
	f.fake.mu.Lock()
	f.fake.automationErrs = []error{&DownstreamError{Kind: ErrorUnknown, Err: errors.New("timeout")}}
	f.fake.mu.Unlock()

	_, err = f.svc.SetBrowserControl(alice, handle, ControlAgent)
	wantCode(t, err, core.CodeUnavailable)

	if _, status := f.dial(url, tok); status != http.StatusUnprocessableEntity {
		t.Fatalf("upgrade after an unconfirmed resume: status %d, want 422", status)
	}

	// The owner can always stop the browser.
	stopped, err := f.svc.Stop(coretest.Ctx(bot), b.ID, "")
	if err != nil || stopped.State != core.StateStopped {
		t.Fatalf("stop under human control: %v, %+v", err, stopped)
	}
}

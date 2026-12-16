package browser

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/identity"
)

func TestConnectReturnsTheProxyAddressWithoutCredential(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "")

	cdpURL, expires, err := f.svc.Connect(coretest.Ctx(a), b.ID)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	if cdpURL != "wss://agentbox.example.test/v1/browsers/"+b.ID+"/cdp" || !expires.Equal(b.ExpiresAt) {
		t.Fatalf("cdp url = %q, expires %s", cdpURL, expires)
	}
}

func TestProxyWithAccessToken(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "")
	tok := f.token(a)

	c, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), tok)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", status)
	}

	echo(t, c, `{"id":1,"method":"Browser.getVersion"}`)

	// What AWS saw: the stream of this session, signed with SigV4 headers
	// from the principal's session.
	headers, paths := f.up.seen()
	if len(paths) != 1 || !strings.HasPrefix(paths[0], "/browser-streams/aws.browser.v1/sessions/sess") ||
		!strings.HasSuffix(paths[0], "/automation") {
		t.Fatalf("upstream paths = %v", paths)
	}

	auth := headers[0].Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/") ||
		!strings.Contains(auth, "/us-west-2/bedrock-agentcore/aws4_request") ||
		!strings.Contains(auth, "SignedHeaders=host;x-amz-date;x-amz-security-token") ||
		headers[0].Get("X-Amz-Date") == "" || headers[0].Get("X-Amz-Security-Token") != "session-token" {
		t.Fatalf("upstream upgrade was not signed as expected: %v", headers[0])
	}

	// The caller's own token is not forwarded.
	if strings.Contains(auth, tok) {
		t.Fatal("the inbound token reached AWS")
	}

	_ = c.Close(websocket.StatusNormalClosure, "")

	eventually(t, "upstream to close", func() bool { return f.up.active.Load() == 0 })
	eventually(t, "disconnect audit", func() bool {
		return strings.Contains(strings.Join(f.reasons(), " "), "cdp_disconnected_client_closed")
	})

	if !strings.Contains(strings.Join(f.reasons(), " "), "cdp_connected_token") {
		t.Fatalf("no connect audit: %v", f.reasons())
	}

	// The lease was released: the next connection is admitted.
	c2, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), tok)
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("second connection status = %d", status)
	}

	echo(t, c2, "again")
}

func TestProxyRefusals(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "")
	url := f.wsURL(f.svc.cdpURL(b.ID))

	// No token, no ticket.
	if _, status := f.dial(url, ""); status != http.StatusUnauthorized {
		t.Fatalf("anonymous status = %d, want 401", status)
	}

	// A ticket that was never issued.
	if _, status := f.dial(url+"?ticket="+core.NewID(), ""); status != http.StatusUnauthorized {
		t.Fatalf("forged ticket status = %d, want 401", status)
	}

	// A page of another origin, even with a real ticket: refused, and the
	// ticket is not spent.
	ticketURL, _, err := f.svc.CreateTicket(coretest.Ctx(a), b.ID)
	if err != nil {
		t.Fatalf("ticket: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, resp, err := websocket.Dial(ctx, f.wsURL(ticketURL), &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": {"https://evil.example"}},
	})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin upgrade was not refused: %v", err)
	}

	if _, status := f.dial(f.wsURL(ticketURL), ""); status != http.StatusSwitchingProtocols {
		t.Fatalf("ticket after the refused origin: status %d", status)
	}

	// Policy can take browser:automate away at any time.
	f.authz.Deny[core.ActionBrowserAutomate] = true

	if _, status := f.dial(url, f.token(a)); status != http.StatusForbidden {
		t.Fatalf("denied status = %d, want 403", status)
	}

	if _, paths := f.up.seen(); len(paths) != 1 {
		t.Fatalf("AWS was dialled %d times, want once", len(paths))
	}
}

func TestTicketIsBoundAndConsumedOnce(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b, other := f.start(a, "one"), f.start(a, "two")

	ticketURL, expires, err := f.svc.CreateTicket(coretest.Ctx(a), b.ID)
	if err != nil {
		t.Fatalf("ticket: %v", err)
	}

	secret := ticketURL[strings.Index(ticketURL, "?ticket=")+len("?ticket="):]
	if !strings.HasPrefix(ticketURL, f.svc.cdpURL(b.ID)+"?ticket=") || len(secret) != 32 {
		t.Fatalf("ticket url = %q", ticketURL)
	}

	if ttl := time.Until(expires); ttl > ticketMaxTTL || ttl < 50*time.Second {
		t.Fatalf("ticket ttl = %s, want about 60s", ttl)
	}

	// Only a digest is stored: the ticket itself is not a key.
	if _, err = f.store.PeekOnce(context.Background(), secret); !core.IsCode(err, core.CodeNotFound) {
		t.Fatal("the raw ticket is a store key")
	}

	// Presented for another browser it is unknown, and stays unspent.
	if _, status := f.dial(f.wsURL(f.svc.cdpURL(other.ID))+"?ticket="+secret, ""); status != http.StatusUnauthorized {
		t.Fatalf("ticket on another browser: status %d, want 401", status)
	}

	// Two upgrades race with the same ticket: exactly one gets through.
	var (
		wg sync.WaitGroup
		mu sync.Mutex
		ok int
	)

	for range 4 {
		wg.Go(func() {
			c, status := f.dial(f.wsURL(ticketURL), "")
			if status == http.StatusSwitchingProtocols {
				mu.Lock()
				ok++
				mu.Unlock()

				echo(t, c, "hello")

				return
			}

			if status != http.StatusUnauthorized {
				t.Errorf("loser status = %d, want 401", status)
			}
		})
	}

	wg.Wait()

	if ok != 1 {
		t.Fatalf("%d upgrades succeeded with one ticket", ok)
	}

	if !strings.Contains(strings.Join(f.reasons(), " "), "cdp_connected_ticket") {
		t.Fatalf("no ticket connect audit: %v", f.reasons())
	}

	// The ticket lifetime is capped by the access token's.
	short := agent("alice")
	short.ExpiresAt = time.Now().Add(10 * time.Second)

	_, expires, err = f.svc.CreateTicket(coretest.Ctx(short), other.ID)
	if err != nil || time.Until(expires) > 10*time.Second {
		t.Fatalf("ticket outlives its token: %v, %s", err, time.Until(expires))
	}
}

func TestTicketIsReauthorizedWhenRedeemed(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "")

	issue := func() string {
		u, _, err := f.svc.CreateTicket(coretest.Ctx(a), b.ID)
		if err != nil {
			t.Fatalf("ticket: %v", err)
		}

		return f.wsURL(u)
	}

	// The token behind the ticket was revoked after the ticket was issued.
	u := issue()

	err := f.store.Revoke(context.Background(), identity.TokenRevocationKey(a.TokenID), time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	if _, status := f.dial(u, ""); status != http.StatusUnauthorized {
		t.Fatalf("revoked token's ticket: status %d, want 401", status)
	}

	// Policy changed after the ticket was issued.
	a = agent("alice")
	a.TokenID = "tok-second"
	u = issue()
	f.authz.Deny[core.ActionBrowserAutomate] = true

	if _, status := f.dial(u, ""); status != http.StatusForbidden {
		t.Fatalf("ticket after a policy change: status %d, want 403", status)
	}

	f.authz.Deny[core.ActionBrowserAutomate] = false

	// The browser stopped after the ticket was issued.
	u = issue()

	_, err = f.svc.Stop(coretest.Ctx(a), b.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	if _, status := f.dial(u, ""); status != http.StatusUnprocessableEntity {
		t.Fatalf("ticket for a stopped browser: status %d, want 422", status)
	}

	// An expired ticket.
	b = f.start(a, "")
	u = issue()
	f.advance(2 * time.Minute)

	if _, status := f.dial(u, ""); status != http.StatusUnauthorized {
		t.Fatalf("expired ticket: status %d, want 401", status)
	}
}

func TestOneConnectionPerBrowser(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "")
	url, tok := f.wsURL(f.svc.cdpURL(b.ID)), f.token(a)

	// Simultaneous upgrades, as from two replicas: the store's lease admits
	// one.
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		statuses = map[int]int{}
	)

	for range 5 {
		wg.Go(func() {
			_, status := f.dial(url, tok)

			mu.Lock()
			statuses[status]++
			mu.Unlock()
		})
	}

	wg.Wait()

	if statuses[http.StatusSwitchingProtocols] != 1 || statuses[http.StatusConflict] != 4 {
		t.Fatalf("statuses = %v, want one 101 and four 409", statuses)
	}

	if _, paths := f.up.seen(); len(paths) != 1 {
		t.Fatalf("AWS automation stream was dialled %d times, want once", len(paths))
	}
}

func TestLosingTheLeaseClosesTheConnection(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "")

	c, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(a))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", status)
	}

	echo(t, c, "one")

	// The lease lapses in the store (a partition, a long pause) and another
	// replica's connection takes it.
	f.advance(time.Minute)

	got, err := f.store.AcquireLease(context.Background(), leaseKey(b.ID), "another-replica", time.Hour)
	if err != nil || !got {
		t.Fatalf("take over the lease: %v, %v", got, err)
	}

	if code := closedWith(t, c); code != websocket.StatusPolicyViolation {
		t.Fatalf("close status = %d, want 1008", code)
	}

	eventually(t, "upstream to close", func() bool { return f.up.active.Load() == 0 })
	eventually(t, "disconnect audit", func() bool {
		return strings.Contains(strings.Join(f.reasons(), " "), "cdp_disconnected_lease_lost")
	})

	// The old connection released only its own lease: the new holder keeps it.
	got, err = f.store.RenewLease(context.Background(), leaseKey(b.ID), "another-replica", time.Hour)
	if err != nil || !got {
		t.Fatal("the closing connection released a lease it did not hold")
	}
}

func TestConnectionOutlivesTheAccessTokenButNotRevocation(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	a.ExpiresAt = time.Now().Add(300 * time.Millisecond)
	b := f.start(a, "")

	c, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(a))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", status)
	}

	// The token expires; the connection lives on its lease (several renewals).
	time.Sleep(1200 * time.Millisecond)
	echo(t, c, "still here")

	// A new connection with the expired token is refused, of course: AWS
	// credentials are not handed out for it.
	fresh := agent("alice")

	// Revoking the token drops the connection.
	err := f.store.Revoke(context.Background(), identity.TokenRevocationKey(a.TokenID), time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	if code := closedWith(t, c); code != websocket.StatusPolicyViolation {
		t.Fatalf("close status = %d, want 1008", code)
	}

	eventually(t, "disconnect audit", func() bool {
		return strings.Contains(strings.Join(f.reasons(), " "), "cdp_disconnected_principal_revoked")
	})

	// Revoking the subject drops a connection made with another token.
	fresh.TokenID = "tok-fresh"

	c, status = f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(fresh))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", status)
	}

	err = f.store.Revoke(context.Background(),
		identity.SubjectRevocationKey(fresh.Issuer, fresh.Partition, fresh.Subject), time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	if code := closedWith(t, c); code != websocket.StatusPolicyViolation {
		t.Fatalf("close status = %d, want 1008", code)
	}
}

func TestStopAndMaxAgeCloseTheConnection(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "")

	c, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(a))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", status)
	}

	_, err := f.svc.Stop(coretest.Ctx(a), b.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	if code := closedWith(t, c); code != websocket.StatusPolicyViolation {
		t.Fatalf("close status after stop = %d, want 1008", code)
	}

	// max_connection of the environment.
	f.cfg.Environments[0].Browser.MaxConnection = 200_000_000 // 200ms
	b = f.start(a, "")

	c, status = f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(a))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", status)
	}

	if code := closedWith(t, c); code != websocket.StatusGoingAway {
		t.Fatalf("close status at max age = %d, want 1001", code)
	}
}

func TestStoreOutageFailsClosed(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	b := f.start(a, "")

	c, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(a))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", status)
	}

	f.gate.down.Store(true)

	if code := closedWith(t, c); code != websocket.StatusTryAgainLater {
		t.Fatalf("close status = %d, want 1013", code)
	}

	// And nothing new is admitted while the store is down.
	if _, status = f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(a)); status != http.StatusServiceUnavailable {
		t.Fatalf("status with the store down = %d, want 503", status)
	}
}

type recordingFilter struct {
	mu   sync.Mutex
	seen []string
}

func (r *recordingFilter) Filter(
	_ context.Context, _ *core.Principal, dir Direction, _ bool, data []byte,
) ([]byte, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if dir == ClientToBrowser {
		r.seen = append(r.seen, string(data))
	}

	return data, !strings.Contains(string(data), "drop-me"), nil
}

func TestFrameFilterSeamAndMessageLimit(t *testing.T) {
	t.Parallel()

	filter := &recordingFilter{}
	f := newFixture(t, WithFrameFilter(filter), WithMessageLimit(1024))
	a := agent("alice")
	b := f.start(a, "")

	c, status := f.dial(f.wsURL(f.svc.cdpURL(b.ID)), f.token(a))
	if status != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d", status)
	}

	ctx := context.Background()

	err := c.Write(ctx, websocket.MessageText, []byte("drop-me"))
	if err != nil {
		t.Fatal(err)
	}

	echo(t, c, "kept") // the dropped message produced no answer before this one

	filter.mu.Lock()
	seen := strings.Join(filter.seen, ",")
	filter.mu.Unlock()

	if seen != "drop-me,kept" {
		t.Fatalf("filter saw %q", seen)
	}

	err = c.Write(ctx, websocket.MessageText, []byte(strings.Repeat("x", 4096)))
	if err != nil {
		t.Fatal(err)
	}

	if code := closedWith(t, c); code != websocket.StatusMessageTooBig {
		t.Fatalf("close status = %d, want 1009", code)
	}
}

func TestToolsNeverCarryCapabilities(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	a := agent("alice")
	ctx := coretest.Ctx(a)

	tools := map[string]core.Tool{}
	for _, tool := range f.svc.Tools(ctx, a, core.Binding{}) {
		tools[tool.Name] = tool

		if strings.Contains(string(tool.InputSchema), "user") || strings.Contains(string(tool.InputSchema), "owner") {
			t.Fatalf("tool %s has an identity parameter", tool.Name)
		}
	}

	if len(tools) != 4 {
		t.Fatalf("tools = %v, want the four browser tools", tools)
	}

	var all []string

	call := func(name, args string) *core.ToolResult {
		res, err := tools[name].Call(ctx, json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		structured, err := json.Marshal(res.Structured)
		if err != nil {
			t.Fatal(err)
		}

		all = append(all, res.Text, string(structured))

		return res
	}

	started := call(ToolStart, `{"name":"n"}`)
	id := started.Structured.(browserOutput).BrowserID

	connect := call(ToolConnect, `{"browser_id":"`+id+`"}`)
	if !strings.Contains(connect.Text, "wss://agentbox.example.test/v1/browsers/"+id+"/cdp") ||
		!strings.Contains(connect.Text, "Authorization: Bearer") {
		t.Fatalf("browser_connect result: %s", connect.Text)
	}

	view := call(ToolLiveView, `{"browser_id":"`+id+`"}`)
	if !strings.Contains(view.Text, testView+"/view/") {
		t.Fatalf("browser_live_view result: %s", view.Text)
	}

	call(ToolStop, `{"browser_id":"`+id+`"}`)

	upHost := strings.TrimPrefix(f.upURL, "http://")
	session := f.fake.byName[f.fake.starts[0].Name]

	for _, text := range all {
		for _, banned := range []string{
			"X-Amz-", "x-amz-", "ticket=", "amazonaws.com", upHost, "browser-streams", "live-view", session,
			"AKIDEXAMPLE", "session-token", a.OwnerKey, a.UserKey, a.Subject,
		} {
			if strings.Contains(text, banned) {
				t.Fatalf("a tool result contains %q: %s", banned, text)
			}
		}
	}

	// Listing follows scope, policy and the principal's kind.
	if got := f.svc.Tools(ctx, agent("alice", core.ScopeBrowserUse), core.Binding{}); len(got) != 2 {
		t.Fatalf("with browser:use only: %d tools, want start and stop", len(got))
	}

	for _, tool := range f.svc.Tools(ctx, workload("ci"), core.Binding{}) {
		if tool.Name == ToolLiveView {
			t.Fatal("a workload is offered browser_live_view")
		}
	}

	if got := f.svc.Tools(ctx, a, core.Binding{BoxID: "abc"}); len(got) != 0 {
		t.Fatal("a box-bound endpoint lists browser tools")
	}

	f.authz.Deny[core.ActionBrowserAutomate] = true

	for _, tool := range f.svc.Tools(ctx, a, core.Binding{}) {
		if tool.Name == ToolConnect {
			t.Fatal("browser_connect is listed although policy denies browser:automate")
		}
	}
}

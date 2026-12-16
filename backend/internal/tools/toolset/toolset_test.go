package toolset_test

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/tools/toolset"
)

const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`

// gateway is a fake AgentCore Gateway that records what it receives.
type gateway struct {
	*httptest.Server

	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	respond  func(w http.ResponseWriter, r *http.Request)
}

func newGateway(t *testing.T) *gateway {
	t.Helper()

	g := &gateway{}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		g.mu.Lock()
		g.requests = append(g.requests, r.Clone(context.Background()))
		g.bodies = append(g.bodies, string(body))
		respond := g.respond
		g.mu.Unlock()

		if respond != nil {
			respond(w, r)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", "gw-session")
		w.Header().Set("X-Amzn-Requestid", "aws-req")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	t.Cleanup(g.Close)

	return g
}

func (g *gateway) calls() int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return len(g.requests)
}

func (g *gateway) last(t *testing.T) *http.Request {
	t.Helper()

	g.mu.Lock()
	defer g.mu.Unlock()

	if len(g.requests) == 0 {
		t.Fatal("the gateway was not called")
	}

	return g.requests[len(g.requests)-1]
}

type fixture struct {
	gw      *gateway
	authz   *coretest.Authorizer
	relay   *coretest.Relay
	store   *coretest.Store
	auditor *coretest.Auditor
	svc     *toolset.Service
	handler http.Handler
}

func newFixture(t *testing.T, mutate func(*config.Toolset)) *fixture {
	t.Helper()

	f := &fixture{
		gw:      newGateway(t),
		authz:   &coretest.Authorizer{},
		relay:   &coretest.Relay{},
		store:   coretest.NewStore(),
		auditor: &coretest.Auditor{},
	}

	ts := config.Toolset{
		Name:        "crm",
		Description: "CRM tools",
		URL:         f.gw.URL + "/mcp",
		Audience:    "gateway-crm",
		Attributes:  []string{"department"},
	}
	if mutate != nil {
		mutate(&ts)
	}

	cfg := &config.Config{Toolsets: []config.Toolset{ts, {
		Name: "hr", URL: f.gw.URL + "/mcp", Audience: "gateway-hr",
	}}}

	f.svc = toolset.NewService(cfg, f.authz, f.relay, f.store, f.auditor)
	f.handler = f.svc.Handler()

	return f
}

func (f *fixture) post(t *testing.T, p *core.Principal, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()

	return f.do(t, http.MethodPost, p, path, body, hdr)
}

func (f *fixture) do(
	t *testing.T, method string, p *core.Principal, path, body string, hdr map[string]string,
) *httptest.ResponseRecorder {
	t.Helper()

	ctx := context.Background()
	if p != nil {
		ctx = coretest.Ctx(p)
	}

	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	for k, v := range hdr {
		req.Header.Set(k, v)
	}

	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)

	return rec
}

// noGatewayAddress fails when a response reveals where the gateway is.
func (f *fixture) noGatewayAddress(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()

	host := strings.TrimPrefix(f.gw.URL, "http://")
	dump := rec.Body.String()

	for k, vs := range rec.Header() {
		dump += "\n" + k + ": " + strings.Join(vs, ",")
	}

	if strings.Contains(dump, host) || strings.Contains(dump, "127.0.0.1") {
		t.Fatalf("the response reveals the gateway address:\n%s", dump)
	}
}

func TestForwardUsesRelayTokenAndDropsCallerHeaders(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	p := coretest.Principal("alice")

	rec := f.post(t, p, "/mcp/toolsets/crm", initialize, map[string]string{
		"Authorization":             "Bearer caller-token",
		"Cookie":                    "session=caller",
		"X-Amzn-Trace-Id":           "caller-trace",
		"X-Forwarded-For":           "203.0.113.9",
		"X-Custom":                  "x",
		"Accept":                    "application/json, text/event-stream",
		"MCP-Protocol-Version":      "2026-07-28",
		"Mcp-Session-Id":            "sess-1",
		"Last-Event-ID":             "7",
		toolset.PolicySessionHeader: "caller-chosen",
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}

	got := f.gw.last(t)

	if auth := got.Header.Get("Authorization"); auth != "Bearer relay.gateway-crm."+p.OwnerKey {
		t.Fatalf("gateway Authorization = %q, want the relay token", auth)
	}

	for _, name := range []string{"Cookie", "X-Amzn-Trace-Id", "X-Forwarded-For", "X-Custom", toolset.PolicySessionHeader} {
		if v := got.Header.Get(name); v != "" {
			t.Errorf("caller header %s reached the gateway: %q", name, v)
		}
	}

	want := map[string]string{
		"Content-Type":         "application/json",
		"Accept":               "application/json, text/event-stream",
		"MCP-Protocol-Version": "2026-07-28",
		"Mcp-Session-Id":       "sess-1",
		"Last-Event-ID":        "7",
	}
	for name, v := range want {
		if got.Header.Get(name) != v {
			t.Errorf("gateway header %s = %q, want %q", name, got.Header.Get(name), v)
		}
	}

	if f.gw.bodies[0] != initialize {
		t.Errorf("gateway body = %q", f.gw.bodies[0])
	}

	// Of the gateway's response headers only the MCP ones come back.
	if rec.Header().Get("Mcp-Session-Id") != "gw-session" {
		t.Errorf("Mcp-Session-Id was not passed back")
	}

	if rec.Header().Get("X-Amzn-Requestid") != "" {
		t.Errorf("an X-Amzn header was passed back")
	}

	hops := f.relay.Hops
	if len(hops) != 1 || hops[0].Audience != "gateway-crm" ||
		len(hops[0].Scopes) != 1 || hops[0].Scopes[0] != "toolset:call" ||
		len(hops[0].Attributes) != 1 || hops[0].Attributes[0] != "department" {
		t.Fatalf("relay hop = %+v", hops)
	}

	// The audit record names the audience and never holds the token.
	evs := f.auditor.All()
	if len(evs) != 1 {
		t.Fatalf("audit events = %d, want 1", len(evs))
	}

	ev := evs[0]
	if ev.AWSTarget != "gateway-crm" || ev.Outcome != core.OutcomeOK || ev.Resource.ID != "crm" ||
		ev.Resource.Ref != "initialize" || ev.Action != core.ActionToolsetCall || ev.AWSRequestID != "aws-req" {
		t.Fatalf("audit event = %+v", ev)
	}

	if strings.Contains(ev.Reason+ev.Policy+ev.AWSRequestID+ev.SourceIdentity+ev.Resource.Ref, "relay.") {
		t.Fatal("the audit record holds the relay token")
	}
}

func TestDenyMakesNoDownstreamCall(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	f.authz.Deny = map[core.Action]bool{core.ActionToolsetCall: true}

	rec := f.post(t, coretest.Principal("alice"), "/mcp/toolsets/crm", initialize, nil)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}

	if f.gw.calls() != 0 || len(f.relay.Hops) != 0 {
		t.Fatalf("a denied call reached downstream: gateway %d, relay %d", f.gw.calls(), len(f.relay.Hops))
	}

	f.noGatewayAddress(t, rec)
}

func TestUnknownToolsetAndMissingPrincipal(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)

	rec := f.post(t, coretest.Principal("alice"), "/mcp/toolsets/nope", initialize, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown toolset: status = %d, want 404", rec.Code)
	}

	rec = f.post(t, nil, "/mcp/toolsets/crm", initialize, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no principal: status = %d, want 401", rec.Code)
	}

	rec = f.post(t, coretest.Principal("alice"), "/mcp/toolsets/crm", "not json", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad body: status = %d, want 400", rec.Code)
	}

	if f.gw.calls() != 0 {
		t.Fatalf("the gateway was called %d times", f.gw.calls())
	}
}

func TestGetAndDeleteAreNotOffered(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)

	for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPut} {
		rec := f.do(t, method, coretest.Principal("alice"), "/mcp/toolsets/crm", "", nil)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
			t.Errorf("%s: status = %d, Allow = %q", method, rec.Code, rec.Header().Get("Allow"))
		}
	}

	if f.gw.calls() != 0 {
		t.Fatal("the gateway was called")
	}
}

func TestUpstreamErrorsAreGeneric(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		status   int
		body     string
		want     int
		wantBody string
	}{
		{"rejected relay token", http.StatusUnauthorized, `{"message":"bad token"}`, http.StatusBadGateway, ""},
		{"refused", http.StatusForbidden, `{"message":"no"}`, http.StatusForbidden, ""},
		{"server error", http.StatusInternalServerError, "boom", http.StatusBadGateway, ""},
		{"redirect", http.StatusFound, "", http.StatusBadGateway, ""},
		{"session expired", http.StatusNotFound, `{"jsonrpc":"2.0","error":{"code":-32001,"message":"session not found"}}`,
			http.StatusNotFound, "session not found"},
		{"client error naming the gateway", http.StatusBadRequest, `{"message":"bad call to GATEWAYHOST"}`,
			http.StatusBadRequest, "the toolset rejected the request"},
		{"throttled", http.StatusTooManyRequests, "", http.StatusTooManyRequests, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t, nil)
			host := strings.TrimPrefix(f.gw.URL, "http://")

			f.gw.respond = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="http://`+host+`/.well-known/oauth-protected-resource"`)
				w.Header().Set("Location", "http://elsewhere.invalid/mcp")
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(strings.ReplaceAll(tc.body, "GATEWAYHOST", host)))
			}

			rec := f.post(t, coretest.Principal("alice"), "/mcp/toolsets/crm", initialize, nil)

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tc.want, rec.Body)
			}

			if rec.Header().Get("WWW-Authenticate") != "" || rec.Header().Get("Location") != "" {
				t.Fatalf("a gateway challenge or redirect was passed back: %v", rec.Header())
			}

			if tc.wantBody != "" && !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("body = %s, want it to contain %q", rec.Body, tc.wantBody)
			}

			if tc.status == http.StatusTooManyRequests && rec.Header().Get("Retry-After") != "7" {
				t.Fatalf("Retry-After = %q", rec.Header().Get("Retry-After"))
			}

			f.noGatewayAddress(t, rec)

			// A redirect is never followed: exactly one request was made.
			if f.gw.calls() != 1 {
				t.Fatalf("gateway calls = %d, want 1", f.gw.calls())
			}

			evs := f.auditor.All()
			if len(evs) != 1 || evs[0].Outcome != core.OutcomeError {
				t.Fatalf("audit = %+v", evs)
			}
		})
	}
}

func TestUnreachableGatewayDoesNotLeakItsAddress(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	f.gw.Close()

	rec := f.post(t, coretest.Principal("alice"), "/mcp/toolsets/crm", initialize, nil)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}

	f.noGatewayAddress(t, rec)
}

func TestStreamIsRelayedAsItArrives(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	release := make(chan struct{})

	f.gw.respond = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: one\n\n"))
		w.(http.Flusher).Flush()

		<-release

		_, _ = w.Write([]byte("data: two\n\n"))
	}

	// A real server in front of the handler, so that flushing is observable.
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(coretest.Ctx(coretest.Principal("alice"))))
	}))
	defer front.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, front.URL+"/mcp/toolsets/crm",
		strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"lookup"}}`))
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q", ct)
	}

	lines := make(chan string, 8)

	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if sc.Text() != "" {
				lines <- sc.Text()
			}
		}

		close(lines)
	}()

	// The first event must arrive while the gateway still holds the second.
	select {
	case line := <-lines:
		if line != "data: one" {
			t.Fatalf("first line = %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first event was buffered")
	}

	close(release)

	if line := <-lines; line != "data: two" {
		t.Fatalf("second line = %q", line)
	}

	if _, more := <-lines; more {
		t.Fatal("unexpected extra line")
	}

	deadline := time.Now().Add(5 * time.Second)
	for len(f.auditor.All()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	evs := f.auditor.All()
	if len(evs) != 1 || evs[0].Resource.Ref != "tools/call:lookup" || evs[0].Outcome != core.OutcomeOK {
		t.Fatalf("audit = %+v", evs)
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	cfg := &config.Config{Toolsets: []config.Toolset{{Name: "crm", URL: f.gw.URL, Audience: "gateway-crm"}}}
	f.svc = toolset.NewService(cfg, f.authz, f.relay, f.store, f.auditor, toolset.WithLimits(64, 16, time.Minute))
	f.handler = f.svc.Handler()

	big := `{"jsonrpc":"2.0","id":1,"method":"x","params":{"pad":"` + strings.Repeat("a", 100) + `"}}`

	rec := f.post(t, coretest.Principal("alice"), "/mcp/toolsets/crm", big, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}

	if f.gw.calls() != 0 {
		t.Fatal("an oversized request reached the gateway")
	}

	// The default answer of the fake gateway is longer than 16 bytes.
	rec = f.post(t, coretest.Principal("alice"), "/mcp/toolsets/crm", initialize, nil)
	if rec.Body.Len() > 16 {
		t.Fatalf("response of %d bytes passed a 16 byte limit", rec.Body.Len())
	}

	evs := f.auditor.All()
	if len(evs) != 1 || evs[0].Reason != "response_too_large" {
		t.Fatalf("audit = %+v", evs)
	}
}

func TestPolicySessionIsPerPrincipalAndToolset(t *testing.T) {
	t.Parallel()

	f := newFixture(t, func(ts *config.Toolset) { ts.PolicySession = true })
	alice, bob := coretest.Principal("alice"), coretest.Principal("bob")

	session := func(p *core.Principal, path string) string {
		rec := f.post(t, p, path, initialize, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}

		id := f.gw.last(t).Header.Get(toolset.PolicySessionHeader)

		// The id stays between agentbox and the gateway.
		if id != "" && (strings.Contains(rec.Body.String(), id) || rec.Header().Get(toolset.PolicySessionHeader) != "") {
			t.Fatal("the policy session id was returned to the caller")
		}

		return id
	}

	a1 := session(alice, "/mcp/toolsets/crm")
	a2 := session(alice, "/mcp/toolsets/crm")
	b1 := session(bob, "/mcp/toolsets/crm")

	if a1 == "" || a1 != a2 {
		t.Fatalf("alice's session id is not stable: %q then %q", a1, a2)
	}

	if b1 == "" || b1 == a1 {
		t.Fatalf("bob shares alice's policy session: %q", b1)
	}

	// A toolset without policy_session sends none.
	if id := session(alice, "/mcp/toolsets/hr"); id != "" {
		t.Fatalf("policy session id %q sent to a toolset that has it off", id)
	}
}

// A gateway ends every policy session when its policies change and then
// refuses the calls that name one. The call is repeated once in a new session,
// and later calls stay in it.
func TestEndedPolicySessionIsReplaced(t *testing.T) {
	t.Parallel()

	f := newFixture(t, func(ts *config.Toolset) { ts.PolicySession = true })
	alice := coretest.Principal("alice")

	if rec := f.post(t, alice, "/mcp/toolsets/crm", initialize, nil); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}

	ended := f.gw.last(t).Header.Get(toolset.PolicySessionHeader)

	f.gw.mu.Lock()
	f.gw.respond = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Header.Get(toolset.PolicySessionHeader) == ended {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"Policies were updated after the session started. Start a new session and retry."}}`))

			return
		}

		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
	}
	f.gw.mu.Unlock()

	before := f.gw.calls()

	rec := f.post(t, alice, "/mcp/toolsets/crm", initialize, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}

	renewed := f.gw.last(t).Header.Get(toolset.PolicySessionHeader)
	if f.gw.calls() != before+2 || renewed == "" || renewed == ended {
		t.Fatalf("calls = %d, session %q then %q", f.gw.calls()-before, ended, renewed)
	}

	// The next call starts in the new session: one gateway call.
	f.post(t, alice, "/mcp/toolsets/crm", initialize, nil)

	if f.gw.calls() != before+3 || f.gw.last(t).Header.Get(toolset.PolicySessionHeader) != renewed {
		t.Fatal("the new policy session was not kept")
	}

	// A gateway that keeps refusing is not called a third time.
	f.gw.mu.Lock()
	f.gw.respond = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32005,"message":"ended"}}`))
	}
	f.gw.mu.Unlock()

	rec = f.post(t, alice, "/mcp/toolsets/crm", initialize, nil)
	if f.gw.calls() != before+5 || !strings.Contains(rec.Body.String(), "-32005") {
		t.Fatalf("calls = %d, body = %s", f.gw.calls()-before, rec.Body)
	}
}

func TestExpiredPrincipalIsRefusedBeforeTheGateway(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	p := coretest.Principal("alice")
	p.ExpiresAt = time.Now().Add(-time.Second)

	rec := f.post(t, p, "/mcp/toolsets/crm", initialize, nil)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}

	if f.gw.calls() != 0 {
		t.Fatal("the gateway was called with an expired principal")
	}
}

func TestListOnlyAllowedToolsets(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)

	infos, err := f.svc.List(coretest.Ctx(coretest.Principal("alice")))
	if err != nil {
		t.Fatal(err)
	}

	if len(infos) != 2 || infos[0].Name != "crm" || infos[0].MCPPath != "/mcp/toolsets/crm" {
		t.Fatalf("list = %+v", infos)
	}

	f.authz.Deny = map[core.Action]bool{core.ActionToolsetCall: true}

	infos, err = f.svc.List(coretest.Ctx(coretest.Principal("alice")))
	if err != nil || len(infos) != 0 {
		t.Fatalf("list under deny = %+v, %v", infos, err)
	}

	_, err = f.svc.List(context.Background())
	if !core.IsCode(err, core.CodeUnauthenticated) {
		t.Fatalf("list without a principal: %v", err)
	}
}

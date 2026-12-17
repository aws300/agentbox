package ports_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/entry/ports"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

const (
	boxID   = "0123456789abcdef0123456789abcdef"
	domain  = "sandbox.test"
	appHost = "8081-" + boxID + "." + domain
)

// upstream is the application inside the box, as the port target reaches it.
type upstream struct {
	server *httptest.Server

	mu       sync.Mutex
	requests []*http.Request
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()

	u := &upstream{}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.requests = append(u.requests, r.Clone(context.Background()))
		u.mu.Unlock()

		if r.Header.Get("Upgrade") != "" {
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}

			defer func() { _ = conn.CloseNow() }()

			typ, data, err := conn.Read(r.Context())
			if err == nil {
				_ = conn.Write(r.Context(), typ, append([]byte("echo:"), data...))
			}

			_ = conn.Close(websocket.StatusNormalClosure, "")

			return
		}

		body, _ := io.ReadAll(r.Body)

		w.Header().Add("Set-Cookie", "app=1; Path=/")
		w.Header().Add("Set-Cookie", "wide=1; Domain="+domain+"; Path=/")
		w.Header().Add("Set-Cookie", ports.CookieName+"=forged; Path=/; Secure")
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Referrer-Policy", "unsafe-url")

		if r.URL.Path == "/framing" {
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Content-Security-Policy", "default-src 'self'")
		}
		_, _ = w.Write([]byte("app " + r.Method + " " + r.URL.RequestURI() + " " + string(body)))
	}))
	t.Cleanup(u.server.Close)

	return u
}

func (u *upstream) last() *http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()

	if len(u.requests) == 0 {
		return nil
	}

	return u.requests[len(u.requests)-1]
}

func (u *upstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()

	return len(u.requests)
}

// fakeAPI is a box.API that only has ports. It serves one box, owned by
// "owner-bob", with port 8081 declared.
type fakeAPI struct {
	box.API

	target string

	mu    sync.Mutex
	calls []string
	err   error
}

func (a *fakeAPI) Port(ctx context.Context, id string, port int) (*box.PortTarget, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	a.calls = append(a.calls, p.OwnerKey)

	if a.err != nil {
		return nil, a.err
	}

	if id != boxID || p.OwnerKey != "owner-bob" {
		return nil, core.NotFound("box")
	}

	if port != 8081 {
		return nil, core.NotFound("port")
	}

	return &box.PortTarget{BaseURL: a.target, Transport: http.DefaultTransport}, nil
}

func (a *fakeAPI) seen() []string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return append([]string(nil), a.calls...)
}

func (a *fakeAPI) fail(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.err = err
}

type ticket struct {
	boxID string
	port  int
	p     *core.Principal
}

type fakeTickets struct {
	mu      sync.Mutex
	tickets map[string]ticket
}

func (f *fakeTickets) put(name string, t ticket) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.tickets[name] = t
}

func (f *fakeTickets) Redeem(_ context.Context, tk, purpose, id string, port int) (*core.Principal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	t, ok := f.tickets[tk]
	delete(f.tickets, tk)

	if !ok || purpose != ports.PurposePort || t.boxID != id || t.port != port {
		return nil, core.Unauthenticated("invalid or expired ticket")
	}

	return t.p, nil
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

type fixture struct {
	app     *upstream
	api     *fakeAPI
	tickets *fakeTickets
	store   *coretest.Store
	server  *httptest.Server
	logs    *lockedBuffer
}

// newFixture serves the handler behind a stand-in for the identity
// middleware in optional mode: "Authorization: Bearer <owner>" becomes that
// principal.
func newFixture(t *testing.T, sessions bool, opts ...ports.Option) *fixture {
	t.Helper()

	f := &fixture{
		app:     newUpstream(t),
		tickets: &fakeTickets{tickets: map[string]ticket{}},
		store:   coretest.NewStore(),
		logs:    &lockedBuffer{},
	}
	f.api = &fakeAPI{target: f.app.server.URL}

	opts = append(opts, ports.WithLogger(slog.New(slog.NewTextHandler(f.logs, nil))))
	if sessions {
		opts = append(opts, ports.WithSessions(f.store))
	}

	h := ports.NewHandler(f.api, f.tickets, domain, opts...)

	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if owner, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			r = r.WithContext(core.WithPrincipal(r.Context(), coretest.Principal(owner)))
		}

		h.ServeHTTP(w, r)
	}))
	t.Cleanup(f.server.Close)

	return f
}

type reply struct {
	status int
	header http.Header
	body   string
}

// cookie returns the value of the session cookie the reply set, or "".
func (r reply) cookie() *http.Cookie {
	for _, line := range r.header.Values("Set-Cookie") {
		c, err := http.ParseSetCookie(line)
		if err == nil && c.Name == ports.CookieName {
			return c
		}
	}

	return nil
}

func (f *fixture) do(t *testing.T, method, host, target string, header http.Header, body string) reply {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, f.server.URL+target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	req.Host = host

	for k, v := range header {
		req.Header[k] = v
	}

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	raw, _ := io.ReadAll(resp.Body)

	return reply{status: resp.StatusCode, header: resp.Header, body: string(raw)}
}

func bob() *core.Principal { return coretest.Principal("bob") }

// The suffix form of sandbox hosts, <port>-<box id>-abx.<parent>, is served
// by the same handler and parsed as strictly.
func TestPortsSuffixHosts(t *testing.T) {
	t.Parallel()

	const suffix = "-abx.example.com"

	f := newFixture(t, true)
	hosts := (&config.Server{SandboxSuffix: suffix}).SandboxHosts()
	h := ports.NewHostHandler(f.api, f.tickets, hosts, ports.WithSessions(f.store))

	serve := func(host string) int {
		req := httptest.NewRequest(http.MethodGet, "http://placeholder/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req.WithContext(core.WithPrincipal(req.Context(), bob())))

		return rec.Code
	}

	good := hosts.Format(8081, boxID)
	if good != "8081-"+boxID+suffix {
		t.Fatalf("Format = %q", good)
	}

	for _, host := range []string{good, strings.ToUpper(good), good + ":443"} {
		if code := serve(host); code != http.StatusOK {
			t.Errorf("host %q: status %d", host, code)
		}
	}

	before := len(f.api.seen())

	for _, host := range []string{
		good + ".evil.com",                  // the pattern as a prefix
		"x" + good,                          // not a port
		good + ".",                          // a trailing dot
		"8081-" + boxID + ".example.com",    // the dot form
		"8081-" + boxID + "abx.example.com", // no separator
		"8081-" + boxID[:31] + suffix,       // not a box id
		"99999-" + boxID + suffix,           // not a port
		"agentbox.example.com",              // the main domain
		"anything" + suffix,                 // under the suffix, not a box
		appHost,                             // the form that is not configured
	} {
		if code := serve(host); code != http.StatusNotFound {
			t.Errorf("host %q: status %d", host, code)
		}
	}

	if len(f.api.seen()) != before {
		t.Fatal("a request for a foreign host reached the box")
	}
}

func TestPortsRejectHostsOutsideTheSandboxDomain(t *testing.T) {
	t.Parallel()

	f := newFixture(t, true)
	auth := http.Header{"Authorization": {"Bearer bob"}}

	for _, host := range []string{
		"agentbox.example.com",                    // the main domain
		domain,                                    // the bare sandbox domain
		"api." + domain,                           // reserved for the E2B layer
		"8081-" + boxID + ".evil.test",            // another domain
		"8081-" + boxID + "." + domain + ".evil",  // the domain as a prefix
		"8081-" + boxID + "x" + domain,            // not a label boundary
		"x.8081-" + boxID + "." + domain,          // an extra label
		"8081-short." + domain,                    // not a box id
		"0-" + boxID + "." + domain,               // not a port
		"99999-" + boxID + "." + domain,           // not a port
		"8081-" + strings.ToUpper(boxID) + ".bad", // nothing matches
		appHost + ".",                             // a trailing dot
		"x" + appHost,                             // not a port
		"",
	} {
		got := f.do(t, http.MethodGet, host, "/", auth, "")
		if got.status != http.StatusNotFound {
			t.Errorf("host %q: status %d", host, got.status)
		}
	}

	if len(f.api.seen()) != 0 || f.app.count() != 0 {
		t.Fatal("a request for a foreign host reached the box")
	}

	// Case and an explicit port in the host do not matter.
	got := f.do(t, http.MethodGet, strings.ToUpper("8081-"+boxID)+"."+strings.ToUpper(domain)+":443", "/", auth, "")
	if got.status != http.StatusOK {
		t.Fatalf("upper case host: status %d", got.status)
	}

	// With no sandbox domain configured, nothing is served.
	off := ports.NewHandler(f.api, f.tickets, "")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://"+appHost+"/", nil)
	off.ServeHTTP(rec, req.WithContext(core.WithPrincipal(req.Context(), bob())))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("no sandbox domain: status %d", rec.Code)
	}
}

func TestPortsBearer(t *testing.T) {
	t.Parallel()

	f := newFixture(t, true)

	got := f.do(t, http.MethodPost, appHost, "/api/items?q=1&ticket=stale", http.Header{
		"Authorization": {"Bearer bob"},
		"Cookie":        {"theme=dark; " + ports.CookieName + "=whatever; other=1"},
		"X-App":         {"kept"},
	}, "payload")

	if got.status != http.StatusOK || got.body != "app POST /api/items?q=1 payload" {
		t.Fatalf("reply %d %q", got.status, got.body)
	}

	// What authenticated the caller to agentbox does not reach the box.
	up := f.app.last()
	if up.Header.Get("Authorization") != "" || up.URL.Query().Has("ticket") {
		t.Fatalf("credentials were forwarded: %v %s", up.Header, up.URL.RawQuery)
	}

	if up.Header.Get("Cookie") != "theme=dark; other=1" || up.Header.Get("X-App") != "kept" {
		t.Fatalf("upstream headers: %v", up.Header)
	}

	// Isolation headers; no session for a token client; and the cookies an
	// application may not set are dropped.
	if got.header.Get("X-Content-Type-Options") != "nosniff" || got.header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("isolation headers: %v", got.header)
	}

	if cookies := got.header.Values("Set-Cookie"); len(cookies) != 1 || cookies[0] != "app=1; Path=/" {
		t.Fatalf("Set-Cookie = %v", cookies)
	}

	// Another principal's box, an undeclared port, a missing credential.
	if r := f.do(t, http.MethodGet, appHost, "/", http.Header{"Authorization": {"Bearer mallory"}}, ""); r.status != http.StatusNotFound {
		t.Fatalf("another principal: %d", r.status)
	}

	if r := f.do(t, http.MethodGet, "9000-"+boxID+"."+domain, "/", http.Header{"Authorization": {"Bearer bob"}}, ""); r.status != http.StatusNotFound {
		t.Fatalf("undeclared port: %d", r.status)
	}

	r := f.do(t, http.MethodGet, appHost, "/", nil, "")
	if r.status != http.StatusUnauthorized || r.header.Get("WWW-Authenticate") == "" {
		t.Fatalf("no credential: %d", r.status)
	}

	// Policy says no: 403, and nothing is proxied.
	before := f.app.count()
	f.api.fail(core.Forbidden())

	if r = f.do(t, http.MethodGet, appHost, "/", http.Header{"Authorization": {"Bearer bob"}}, ""); r.status != http.StatusForbidden {
		t.Fatalf("denied: %d", r.status)
	}

	if f.app.count() != before {
		t.Fatal("a denied request reached the box")
	}
}

func TestPortsTicketStartsASession(t *testing.T) {
	t.Parallel()

	f := newFixture(t, true)
	f.tickets.put("tk-1", ticket{boxID: boxID, port: 8081, p: bob()})

	// First use: the ticket is exchanged for a cookie and taken out of the
	// address.
	got := f.do(t, http.MethodGet, appHost, "/app/index.html?x=1&ticket=tk-1", nil, "")
	if got.status != http.StatusSeeOther || got.header.Get("Location") != "/app/index.html?x=1" {
		t.Fatalf("exchange: %d Location %q", got.status, got.header.Get("Location"))
	}

	if f.app.count() != 0 {
		t.Fatal("the request with the ticket was proxied")
	}

	c := got.cookie()
	if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" ||
		c.MaxAge <= 0 || c.MaxAge > 15*60 {
		t.Fatalf("session cookie %+v", c)
	}

	if len(c.Value) < 64 || strings.Contains(c.Value, "tk-1") || strings.Contains(c.Value, "bob") {
		t.Fatalf("cookie value %q", c.Value)
	}

	cookie := http.Header{"Cookie": {ports.CookieName + "=" + c.Value + "; app=1"}}

	// The session serves any number of requests, each authorized as the
	// principal the ticket was issued to.
	for range 3 {
		r := f.do(t, http.MethodGet, appHost, "/app/index.html?x=1", cookie, "")
		if r.status != http.StatusOK || r.body != "app GET /app/index.html?x=1 " {
			t.Fatalf("session request: %d %q", r.status, r.body)
		}
	}

	if calls := f.api.seen(); len(calls) != 3 || calls[0] != "owner-bob" {
		t.Fatalf("calls %v", calls)
	}

	if up := f.app.last(); up.Header.Get("Cookie") != "app=1" {
		t.Fatalf("upstream Cookie %q", up.Header.Get("Cookie"))
	}

	// The ticket is spent: without the cookie it opens nothing.
	if r := f.do(t, http.MethodGet, appHost, "/?ticket=tk-1", nil, ""); r.status != http.StatusUnauthorized {
		t.Fatalf("second use of the ticket: %d", r.status)
	}

	// A reload of the ticket address with the session still works.
	if r := f.do(t, http.MethodGet, appHost, "/?ticket=tk-1", cookie, ""); r.status != http.StatusOK || f.app.last().URL.Query().Has("ticket") {
		t.Fatalf("reload with a spent ticket: %d", r.status)
	}

	// The session is bound to its host: another port, another box, or a
	// made-up value are refused.
	for name, tc := range map[string]struct{ host, value string }{
		"another port": {"8082-" + boxID + "." + domain, c.Value},
		"another box":  {"8081-" + strings.Repeat("a", 32) + "." + domain, c.Value},
		"forged value": {appHost, strings.Repeat("0", 64)},
		"empty value":  {appHost, ""},
	} {
		r := f.do(t, http.MethodGet, tc.host, "/", http.Header{"Cookie": {ports.CookieName + "=" + tc.value}}, "")
		if r.status != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, r.status)
		}
	}

	// The store holds a digest, never the cookie value, and no token.
	if _, err := f.store.PeekOnce(t.Context(), c.Value); err == nil {
		t.Fatal("the session is stored under the cookie value itself")
	}

	// The session ends by itself.
	f.store.Now = func() time.Time { return time.Now().Add(16 * time.Minute) }

	if r := f.do(t, http.MethodGet, appHost, "/", cookie, ""); r.status != http.StatusUnauthorized {
		t.Fatalf("expired session: %d", r.status)
	}

	// Nothing logged names a ticket or a cookie.
	if logs := f.logs.String(); strings.Contains(logs, "tk-1") || strings.Contains(logs, c.Value) {
		t.Fatalf("a credential was logged: %s", logs)
	}
}

func TestPortsTicketIsBoundAndSingleUse(t *testing.T) {
	t.Parallel()

	f := newFixture(t, true)

	f.tickets.put("tk-port", ticket{boxID: boxID, port: 9000, p: bob()})
	f.tickets.put("tk-box", ticket{boxID: strings.Repeat("a", 32), port: 8081, p: bob()})

	for _, tk := range []string{"tk-port", "tk-box", "tk-unknown"} {
		r := f.do(t, http.MethodGet, appHost, "/?ticket="+tk, nil, "")
		if r.status != http.StatusUnauthorized || r.cookie() != nil {
			t.Errorf("%s: %d, cookie %v", tk, r.status, r.cookie())
		}
	}

	// A session never outlives the access token its ticket was issued for.
	short := bob()
	short.ExpiresAt = time.Now().Add(40 * time.Second)
	f.tickets.put("tk-short", ticket{boxID: boxID, port: 8081, p: short})

	r := f.do(t, http.MethodGet, appHost, "/?ticket=tk-short", nil, "")
	if c := r.cookie(); c == nil || c.MaxAge > 40 {
		t.Fatalf("cookie %+v", c)
	}

	expired := bob()
	expired.ExpiresAt = time.Now().Add(-time.Second)
	f.tickets.put("tk-expired", ticket{boxID: boxID, port: 8081, p: expired})

	if r = f.do(t, http.MethodGet, appHost, "/?ticket=tk-expired", nil, ""); r.status != http.StatusUnauthorized || r.cookie() != nil {
		t.Fatalf("expired principal: %d", r.status)
	}

	// A ticket on a request that is not a navigation authorizes it and
	// starts the session without a redirect.
	f.tickets.put("tk-post", ticket{boxID: boxID, port: 8081, p: bob()})

	r = f.do(t, http.MethodPost, appHost, "/submit?ticket=tk-post", nil, "data")
	if r.status != http.StatusOK || r.body != "app POST /submit data" || r.cookie() == nil {
		t.Fatalf("POST with a ticket: %d %q", r.status, r.body)
	}

	// When the store is down, fail closed.
	f.tickets.put("tk-down", ticket{boxID: boxID, port: 8081, p: bob()})
	f.store.Fail = true

	if r = f.do(t, http.MethodGet, appHost, "/?ticket=tk-down", nil, ""); r.status != http.StatusServiceUnavailable {
		t.Fatalf("store down: %d", r.status)
	}
}

func TestPortsWithoutSessionsATicketIsOneRequest(t *testing.T) {
	t.Parallel()

	f := newFixture(t, false)
	f.tickets.put("tk-1", ticket{boxID: boxID, port: 8081, p: bob()})

	r := f.do(t, http.MethodGet, appHost, "/page?ticket=tk-1", nil, "")
	if r.status != http.StatusOK || r.body != "app GET /page " || r.cookie() != nil {
		t.Fatalf("first use: %d %q cookie %v", r.status, r.body, r.cookie())
	}

	if r = f.do(t, http.MethodGet, appHost, "/page?ticket=tk-1", nil, ""); r.status != http.StatusUnauthorized {
		t.Fatalf("second use: %d", r.status)
	}

	if r = f.do(t, http.MethodGet, appHost, "/page", http.Header{"Cookie": {ports.CookieName + "=x"}}, ""); r.status != http.StatusUnauthorized {
		t.Fatalf("cookie without sessions: %d", r.status)
	}
}

func TestPortsSessionRefusesOtherOrigins(t *testing.T) {
	t.Parallel()

	f := newFixture(t, true)
	f.tickets.put("tk", ticket{boxID: boxID, port: 8081, p: bob()})

	c := f.do(t, http.MethodGet, appHost, "/?ticket=tk", nil, "").cookie()
	if c == nil {
		t.Fatal("no session")
	}

	otherBox := "https://8081-" + strings.Repeat("a", 32) + "." + domain

	for name, tc := range map[string]struct {
		method string
		header http.Header
		want   int
	}{
		"same origin fetch":         {http.MethodPost, http.Header{"Sec-Fetch-Site": {"same-origin"}}, http.StatusOK},
		"typed address":             {http.MethodGet, http.Header{"Sec-Fetch-Site": {"none"}}, http.StatusOK},
		"link from another box":     {http.MethodGet, http.Header{"Sec-Fetch-Site": {"same-site"}, "Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"document"}}, http.StatusOK},
		"link from another site":    {http.MethodGet, http.Header{"Sec-Fetch-Site": {"cross-site"}, "Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"document"}}, http.StatusOK},
		"fetch from another box":    {http.MethodGet, http.Header{"Sec-Fetch-Site": {"same-site"}, "Sec-Fetch-Mode": {"cors"}, "Sec-Fetch-Dest": {"empty"}}, http.StatusForbidden},
		"image from another box":    {http.MethodGet, http.Header{"Sec-Fetch-Site": {"same-site"}, "Sec-Fetch-Mode": {"no-cors"}, "Sec-Fetch-Dest": {"image"}}, http.StatusForbidden},
		"frame in another box":      {http.MethodGet, http.Header{"Sec-Fetch-Site": {"same-site"}, "Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"iframe"}}, http.StatusForbidden},
		"form post from a box":      {http.MethodPost, http.Header{"Sec-Fetch-Site": {"same-site"}, "Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"document"}}, http.StatusForbidden},
		"post from another site":    {http.MethodPost, http.Header{"Sec-Fetch-Site": {"cross-site"}, "Sec-Fetch-Mode": {"cors"}}, http.StatusForbidden},
		"old browser, own origin":   {http.MethodPost, http.Header{"Origin": {"https://" + appHost}}, http.StatusOK},
		"old browser, other box":    {http.MethodPost, http.Header{"Origin": {otherBox}}, http.StatusForbidden},
		"old browser, other site":   {http.MethodPost, http.Header{"Origin": {"https://evil.test"}}, http.StatusForbidden},
		"not a browser":             {http.MethodPost, http.Header{}, http.StatusOK},
		"websocket from other box":  {http.MethodGet, http.Header{"Sec-Fetch-Site": {"same-site"}, "Sec-Fetch-Mode": {"websocket"}, "Upgrade": {"websocket"}, "Connection": {"Upgrade"}}, http.StatusForbidden},
		"websocket, old, other box": {http.MethodGet, http.Header{"Origin": {otherBox}, "Upgrade": {"websocket"}, "Connection": {"Upgrade"}}, http.StatusForbidden},
	} {
		before := f.app.count()

		tc.header.Set("Cookie", ports.CookieName+"="+c.Value)

		r := f.do(t, tc.method, appHost, "/act", tc.header, "")
		if r.status != tc.want {
			t.Errorf("%s: status %d, want %d", name, r.status, tc.want)
		}

		if tc.want == http.StatusForbidden && f.app.count() != before {
			t.Errorf("%s: reached the box", name)
		}
	}

	// A token client is not subject to this: it carries no ambient
	// credential.
	r := f.do(t, http.MethodPost, appHost, "/act", http.Header{
		"Authorization": {"Bearer bob"}, "Origin": {"https://evil.test"}, "Sec-Fetch-Site": {"cross-site"},
	}, "")
	if r.status != http.StatusOK {
		t.Fatalf("bearer with a foreign origin: %d", r.status)
	}
}

// TestPortsFrameAncestors covers the option that lets named origins embed a
// port: the navigation of a frame passes, the response names who may frame
// it, and everything else another origin starts stays refused.
func TestPortsFrameAncestors(t *testing.T) {
	t.Parallel()

	const console = "https://console.example.com"

	frame := func(site string) http.Header {
		return http.Header{"Sec-Fetch-Site": {site}, "Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"iframe"}}
	}

	// Off, the default: no policy header, and a frame is refused.
	off := newFixture(t, true)
	off.tickets.put("tk", ticket{boxID: boxID, port: 8081, p: bob()})

	first := off.do(t, http.MethodGet, appHost, "/?ticket=tk", frame("same-site"), "")
	if first.status != http.StatusSeeOther || first.header.Get("Content-Security-Policy") != "" {
		t.Fatalf("off, ticket: %d %v", first.status, first.header)
	}

	cookie := http.Header{"Cookie": {ports.CookieName + "=" + first.cookie().Value}}
	if r := off.do(t, http.MethodGet, appHost, "/", cookie, ""); r.status != http.StatusOK ||
		r.header.Get("Content-Security-Policy") != "" {
		t.Fatalf("off, own request: %d %v", r.status, r.header)
	}

	h := frame("same-site")
	h.Set("Cookie", cookie.Get("Cookie"))

	if r := off.do(t, http.MethodGet, appHost, "/", h, ""); r.status != http.StatusForbidden {
		t.Fatalf("off, framed: %d", r.status)
	}

	// On.
	f := newFixture(t, true, ports.WithFrameAncestors([]string{console, "https://other.example.com"}))
	f.tickets.put("tk", ticket{boxID: boxID, port: 8081, p: bob()})

	const policy = "frame-ancestors " + console + " https://other.example.com"

	first = f.do(t, http.MethodGet, appHost, "/?ticket=tk", frame("same-site"), "")
	if first.status != http.StatusSeeOther || first.header.Get("Content-Security-Policy") != policy {
		t.Fatalf("ticket in a frame: %d %v", first.status, first.header)
	}

	c := first.cookie()
	if c == nil {
		t.Fatal("no session")
	}

	with := func(h http.Header) http.Header {
		h.Set("Cookie", ports.CookieName+"="+c.Value)

		return h
	}

	for name, tc := range map[string]struct {
		method string
		header http.Header
		want   int
	}{
		"frame, same site":         {http.MethodGet, frame("same-site"), http.StatusOK},
		"frame, cross site":        {http.MethodGet, frame("cross-site"), http.StatusOK},
		"inside the frame":         {http.MethodPost, http.Header{"Sec-Fetch-Site": {"same-origin"}}, http.StatusOK},
		"form post into the frame": {http.MethodPost, frame("same-site"), http.StatusForbidden},
		"fetch from the embedder":  {http.MethodGet, http.Header{"Sec-Fetch-Site": {"same-site"}, "Sec-Fetch-Mode": {"cors"}, "Sec-Fetch-Dest": {"empty"}}, http.StatusForbidden},
		"image from the embedder":  {http.MethodGet, http.Header{"Sec-Fetch-Site": {"same-site"}, "Sec-Fetch-Mode": {"no-cors"}, "Sec-Fetch-Dest": {"image"}}, http.StatusForbidden},
		"embed, not a frame":       {http.MethodGet, http.Header{"Sec-Fetch-Site": {"same-site"}, "Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"embed"}}, http.StatusForbidden},
		"websocket from embedder":  {http.MethodGet, http.Header{"Sec-Fetch-Site": {"same-site"}, "Sec-Fetch-Mode": {"websocket"}, "Upgrade": {"websocket"}, "Connection": {"Upgrade"}}, http.StatusForbidden},
		"frame with an upgrade":    {http.MethodGet, http.Header{"Sec-Fetch-Site": {"same-site"}, "Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"iframe"}, "Upgrade": {"websocket"}, "Connection": {"Upgrade"}}, http.StatusForbidden},
	} {
		before := f.app.count()

		r := f.do(t, tc.method, appHost, "/act", with(tc.header), "")
		if r.status != tc.want {
			t.Errorf("%s: status %d, want %d", name, r.status, tc.want)
		}

		if tc.want == http.StatusForbidden && f.app.count() != before {
			t.Errorf("%s: reached the box", name)
		}

		if tc.want == http.StatusOK && r.header.Get("Content-Security-Policy") != policy {
			t.Errorf("%s: policy %q", name, r.header.Values("Content-Security-Policy"))
		}
	}

	// The application's own policy stays, next to ours, and its
	// X-Frame-Options goes: frame-ancestors is the rule now.
	r := f.do(t, http.MethodGet, appHost, "/framing", with(frame("same-site")), "")
	if got := r.header.Values("Content-Security-Policy"); r.status != http.StatusOK || len(got) != 2 ||
		got[0] != "default-src 'self'" || got[1] != policy || r.header.Get("X-Frame-Options") != "" {
		t.Fatalf("application policy: %d %q %q", r.status, got, r.header.Get("X-Frame-Options"))
	}

	// A token client gets the header too; it changes nothing for it.
	r = f.do(t, http.MethodGet, appHost, "/", http.Header{"Authorization": {"Bearer bob"}}, "")
	if r.status != http.StatusOK || r.header.Get("Content-Security-Policy") != policy {
		t.Fatalf("bearer: %d %v", r.status, r.header)
	}
}

func TestPortsWebSocket(t *testing.T) {
	t.Parallel()

	f := newFixture(t, true)
	f.tickets.put("tk", ticket{boxID: boxID, port: 8081, p: bob()})

	c := f.do(t, http.MethodGet, appHost, "/?ticket=tk", nil, "").cookie()

	for name, header := range map[string]http.Header{
		"bearer":  {"Authorization": {"Bearer bob"}},
		"session": {"Cookie": {ports.CookieName + "=" + c.Value}, "Origin": {"https://" + appHost}},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)

		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.server.URL, "http")+"/live?ticket=old", &websocket.DialOptions{ //nolint:bodyclose // Dial closes it
			Host:       appHost,
			HTTPHeader: header,
		})
		if err != nil {
			cancel()
			t.Fatalf("%s: dial: %v", name, err)
		}

		_ = conn.Write(ctx, websocket.MessageText, []byte("hi"))

		_, data, err := conn.Read(ctx)
		if err != nil || string(data) != "echo:hi" {
			t.Fatalf("%s: echo %q, %v", name, data, err)
		}

		_ = conn.CloseNow()

		cancel()

		up := f.app.last()
		if up.Header.Get("Authorization") != "" || strings.Contains(up.Header.Get("Cookie"), ports.CookieName) || up.URL.Query().Has("ticket") {
			t.Fatalf("%s: credentials were forwarded on the upgrade: %v %s", name, up.Header, up.URL.RawQuery)
		}
	}

	// Without a credential the upgrade is refused.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.server.URL, "http")+"/live", &websocket.DialOptions{Host: appHost}) //nolint:bodyclose // Dial closes it
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no credential: %v", err)
	}
}

func TestPortsUpstreamFailure(t *testing.T) {
	t.Parallel()

	f := newFixture(t, true)
	f.app.server.Close() // nothing listens on the port

	r := f.do(t, http.MethodGet, appHost, "/secret-path?token=abc", http.Header{"Authorization": {"Bearer bob"}}, "")
	if r.status != http.StatusServiceUnavailable {
		t.Fatalf("status %d", r.status)
	}

	if strings.Contains(r.body, "127.0.0.1") || strings.Contains(f.logs.String(), "token=abc") || strings.Contains(f.logs.String(), "secret-path") {
		t.Fatalf("an address leaked: body %q logs %s", r.body, f.logs.String())
	}
}

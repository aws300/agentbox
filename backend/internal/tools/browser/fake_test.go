package browser

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

// fakeAgentCore stands in for AgentCore. It keeps sessions and profiles in
// memory and counts every call.
type fakeAgentCore struct {
	mu sync.Mutex

	calls map[string]int
	// Errors returned by the next calls, first in first out.
	startErrs, stopErrs, automationErrs []error
	// startHook runs inside StartSession, without the lock.
	startHook func()

	byToken    map[string]string // client token -> session id
	byName     map[string]string // session name -> session id
	alive      map[string]bool
	automation map[string]bool
	starts     []StartSessionInput
	profiles   map[string]string // profile name -> profile id
	saved      []string          // profile ids saved
	// lost makes StartSession create the session and then report an
	// unknown result, once.
	lost bool
}

func newFake() *fakeAgentCore {
	return &fakeAgentCore{
		calls:      map[string]int{},
		byToken:    map[string]string{},
		byName:     map[string]string{},
		alive:      map[string]bool{},
		automation: map[string]bool{},
		profiles:   map[string]string{},
	}
}

func pop(q *[]error) error {
	if len(*q) == 0 {
		return nil
	}

	err := (*q)[0]
	*q = (*q)[1:]

	return err
}

func (f *fakeAgentCore) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls[name]
}

func (f *fakeAgentCore) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	n := 0
	for _, c := range f.calls {
		n += c
	}

	return n
}

func (f *fakeAgentCore) StartSession(_ context.Context, in StartSessionInput) (StartSessionOutput, error) {
	f.mu.Lock()
	hook := f.startHook
	f.mu.Unlock()

	if hook != nil {
		hook()
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls["start"]++
	f.starts = append(f.starts, in)

	if err := pop(&f.startErrs); err != nil {
		return StartSessionOutput{}, err
	}

	id, ok := f.byToken[in.ClientToken]
	if !ok {
		id = "sess" + strings.Repeat("0", 8) + string(rune('a'+len(f.byToken)))
		f.byToken[in.ClientToken] = id
		f.byName[in.Name] = id
		f.alive[id] = true
		f.automation[id] = true
	}

	if f.lost {
		f.lost = false

		return StartSessionOutput{}, &DownstreamError{Kind: ErrorUnknown, Err: errors.New("timeout")}
	}

	return StartSessionOutput{SessionID: id, RequestID: "req-start"}, nil
}

func (f *fakeAgentCore) FindSession(_ context.Context, _, name string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls["find"]++

	id, ok := f.byName[name]

	return id, ok && f.alive[id], nil
}

func (f *fakeAgentCore) SessionEnded(_ context.Context, _, sessionID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls["get"]++

	return !f.alive[sessionID], nil
}

func (f *fakeAgentCore) StopSession(_ context.Context, _, sessionID, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls["stop"]++

	if err := pop(&f.stopErrs); err != nil {
		return "", err
	}

	if !f.alive[sessionID] {
		return "", &DownstreamError{Kind: ErrorNotFound, Err: errors.New("no such session")}
	}

	f.alive[sessionID] = false

	return "req-stop", nil
}

func (f *fakeAgentCore) SetAutomation(_ context.Context, _, sessionID string, enabled bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls["automation"]++

	if err := pop(&f.automationErrs); err != nil {
		return "", err
	}

	f.automation[sessionID] = enabled

	return "req-stream", nil
}

func (f *fakeAgentCore) SaveProfile(_ context.Context, _, _, profileID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls["save_profile"]++
	f.saved = append(f.saved, profileID)

	return nil
}

func (f *fakeAgentCore) FindProfile(_ context.Context, name string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls["find_profile"]++

	id, ok := f.profiles[name]

	return id, ok, nil
}

func (f *fakeAgentCore) CreateProfile(_ context.Context, name, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls["create_profile"]++
	f.profiles[name] = name + "-0123456789"

	return f.profiles[name], nil
}

func (f *fakeAgentCore) aliveSessions() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	n := 0

	for _, ok := range f.alive {
		if ok {
			n++
		}
	}

	return n
}

func (f *fakeAgentCore) automationOf(sessionID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.automation[sessionID]
}

// upstream stands in for the AWS automation stream: it accepts a WebSocket
// on the stream path and answers every message with "echo:" + message.
type upstream struct {
	mu      sync.Mutex
	headers []http.Header
	paths   []string
	active  atomic.Int32
	// refuse makes the stream answer 404, as for a session that has ended.
	refuse atomic.Bool
	// chatter makes the stream send an event of its own every few
	// milliseconds, like a page that keeps working.
	chatter atomic.Bool
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	u.headers = append(u.headers, r.Header.Clone())
	u.paths = append(u.paths, r.URL.Path)
	u.mu.Unlock()

	if r.Header.Get("Authorization") == "" {
		http.Error(w, "unsigned", http.StatusForbidden)

		return
	}

	if u.refuse.Load() {
		http.Error(w, "no such session", http.StatusNotFound)

		return
	}

	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}

	u.active.Add(1)
	defer u.active.Add(-1)
	defer c.CloseNow() //nolint:errcheck // test

	if u.chatter.Load() {
		go func() {
			for r.Context().Err() == nil {
				if c.Write(r.Context(), websocket.MessageText, []byte(`{"method":"Network.dataReceived"}`)) != nil {
					return
				}

				time.Sleep(5 * time.Millisecond)
			}
		}()
	}

	for {
		typ, data, err := c.Read(r.Context())
		if err != nil {
			return
		}

		err = c.Write(r.Context(), typ, append([]byte("echo:"), data...))
		if err != nil {
			return
		}
	}
}

func (u *upstream) seen() ([]http.Header, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()

	return append([]http.Header(nil), u.headers...), append([]string(nil), u.paths...)
}

// gatedStore is the in-memory store with a switch that makes the calls of
// the proxy fail, to test failing closed while connections are open.
type gatedStore struct {
	*coretest.Store

	down atomic.Bool
}

func (g *gatedStore) err() error {
	if g.down.Load() {
		return core.Unavailable("state store unavailable", time.Second, nil)
	}

	return nil
}

func (g *gatedStore) Get(ctx context.Context, ownerKey, kind, id string) (*core.Record, error) {
	if err := g.err(); err != nil {
		return nil, err
	}

	return g.Store.Get(ctx, ownerKey, kind, id)
}

func (g *gatedStore) Revoked(ctx context.Context, key string) (bool, error) {
	if err := g.err(); err != nil {
		return false, err
	}

	return g.Store.Revoked(ctx, key)
}

func (g *gatedStore) RenewLease(ctx context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if err := g.err(); err != nil {
		return false, err
	}

	return g.Store.RenewLease(ctx, key, holder, ttl)
}

func (g *gatedStore) AcquireLease(ctx context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if err := g.err(); err != nil {
		return false, err
	}

	return g.Store.AcquireLease(ctx, key, holder, ttl)
}

const (
	testPublic = "https://agentbox.example.test"
	testView   = "https://view.example.test"
)

type fixture struct {
	t       *testing.T
	cfg     *config.Config
	store   *coretest.Store
	gate    *gatedStore
	authz   *coretest.Authorizer
	aws     *coretest.AWS
	auditor *coretest.Auditor
	fake    *fakeAgentCore
	up      *upstream
	upURL   string
	svc     *Service
	proxy   *httptest.Server
	// clock is added to the real time by the service clock and the store.
	clock atomic.Int64

	mu         sync.Mutex
	principals map[string]*core.Principal
}

// scopeTable mirrors internal/authz: the scope each browser action needs.
var scopeTable = map[core.Action]string{
	core.ActionBrowserStart:    core.ScopeBrowserUse,
	core.ActionBrowserStop:     core.ScopeBrowserUse,
	core.ActionBrowserProfile:  core.ScopeBrowserUse,
	core.ActionBrowserAutomate: core.ScopeBrowserCDP,
	core.ActionBrowserDirect:   core.ScopeBrowserCDP,
	core.ActionBrowserView:     core.ScopeBrowserView,
	core.ActionBrowserControl:  core.ScopeBrowserView,
}

func newFixture(t *testing.T, opts ...Option) *fixture {
	t.Helper()

	f := &fixture{
		t:          t,
		store:      coretest.NewStore(),
		authz:      &coretest.Authorizer{Scopes: scopeTable, Deny: map[core.Action]bool{}},
		auditor:    &coretest.Auditor{},
		fake:       newFake(),
		up:         &upstream{},
		principals: map[string]*core.Principal{},
	}

	now := func() time.Time { return time.Now().Add(time.Duration(f.clock.Load())) }
	f.store.Now = now
	f.gate = &gatedStore{Store: f.store}

	upSrv := httptest.NewServer(f.up)
	t.Cleanup(upSrv.Close)

	f.upURL = upSrv.URL

	f.cfg = &config.Config{
		Server: config.Server{PublicURL: testPublic, ViewPageURL: testView},
		AWS: config.AWS{
			Region: "us-west-2", Endpoint: upSrv.URL,
			DataPlaneRoleARN: "arn:aws:iam::111122223333:role/agentbox-data-plane",
		},
		Environments: []config.Environment{
			{Name: "browser", Backend: config.BackendBrowser, Version: "1"},
			{Name: "code", Backend: config.BackendCodeInterpreter},
		},
		Quotas: config.Quotas{MaxBrowsers: 3, CreateWait: config.Duration(2 * time.Second)},
	}

	f.aws = &coretest.AWS{Cfg: aws.Config{
		Region: "us-west-2",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret", SessionToken: "session-token"}, nil
		}),
	}}

	all := append([]Option{
		WithAgentCore(func(aws.Config) AgentCore { return f.fake }),
		WithClock(now),
		WithLease(900*time.Millisecond, 30*time.Millisecond),
	}, opts...)

	f.svc = NewService(f.cfg, f.gate, f.authz, f.aws, f.auditor, all...)
	f.svc.pollInterval = 10 * time.Millisecond

	// The integrator's token middleware in optional mode: a known bearer
	// puts its principal in the context, anything else passes through.
	f.proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			f.mu.Lock()
			p := f.principals[tok]
			f.mu.Unlock()

			if p != nil {
				r = r.WithContext(core.WithPrincipal(r.Context(), p))
			}
		}

		f.svc.CDPHandler().ServeHTTP(w, r)
	}))
	t.Cleanup(f.proxy.Close)

	return f
}

// advance moves the clock of the service and the store forward.
func (f *fixture) advance(d time.Duration) { f.clock.Add(int64(d)) }

// token registers p as the principal of a bearer token and returns it.
func (f *fixture) token(p *core.Principal) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	tok := "tok-" + core.NewID()
	f.principals[tok] = p

	return tok
}

// agent is a delegated principal: an agent acting for user.
func agent(user string, scopes ...string) *core.Principal { return coretest.Principal(user, scopes...) }

// person is the user themself, signed in: same user key as agent(user),
// another owner key.
func person(user string, scopes ...string) *core.Principal {
	p := coretest.Principal(user, scopes...)
	p.Kind = core.KindUser
	p.Actor = ""
	p.OwnerKey = "owner-self-" + user
	p.TokenID = "tok-self-" + user

	return p
}

// workload is an unattended workload: no user key.
func workload(name string) *core.Principal {
	p := coretest.Principal(name)
	p.Kind = core.KindWorkload
	p.Actor = ""
	p.UserKey = ""

	return p
}

func (f *fixture) start(p *core.Principal, name string) *Browser {
	f.t.Helper()

	b, err := f.svc.Start(coretest.Ctx(p), StartRequest{Name: name})
	if err != nil {
		f.t.Fatalf("start: %v", err)
	}

	return b
}

// wsURL turns a public CDP address into one that reaches the test proxy.
func (f *fixture) wsURL(cdpURL string) string {
	f.t.Helper()

	rest, ok := strings.CutPrefix(cdpURL, "wss://agentbox.example.test")
	if !ok {
		f.t.Fatalf("cdp url %q is not on the public host", cdpURL)
	}

	return "ws" + strings.TrimPrefix(f.proxy.URL, "http") + rest
}

// dial upgrades to the proxy. bearer may be "". It returns the connection,
// or the HTTP status of the refusal.
func (f *fixture) dial(url, bearer string) (*websocket.Conn, int) {
	f.t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	opts := &websocket.DialOptions{HTTPHeader: http.Header{}}
	if bearer != "" {
		opts.HTTPHeader.Set("Authorization", "Bearer "+bearer)
	}

	c, resp, err := websocket.Dial(ctx, url, opts)
	if err != nil {
		if resp == nil {
			f.t.Fatalf("dial: %v", err)
		}

		return nil, resp.StatusCode
	}

	f.t.Cleanup(func() { _ = c.CloseNow() })

	return c, http.StatusSwitchingProtocols
}

// echo sends one message and expects the upstream's answer.
func echo(t *testing.T, c *websocket.Conn, msg string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := c.Write(ctx, websocket.MessageText, []byte(msg))
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	_, data, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if string(data) != "echo:"+msg {
		t.Fatalf("got %q, want echo of %q", data, msg)
	}
}

// closedWith waits for the proxy to close c and returns the close status.
func closedWith(t *testing.T, c *websocket.Conn) websocket.StatusCode {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for {
		_, _, err := c.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				t.Fatalf("connection was not closed: %v", err)
			}

			return websocket.CloseStatus(err)
		}
	}
}

// eventually polls cond for up to five seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

func wantCode(t *testing.T, err error, code core.Code) {
	t.Helper()

	if !core.IsCode(err, code) {
		t.Fatalf("got error %v, want code %d", err, code)
	}
}

func (f *fixture) reasons() []string {
	var out []string
	for _, ev := range f.auditor.All() {
		out = append(out, ev.Reason)
	}

	return out
}

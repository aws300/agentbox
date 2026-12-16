package e2b

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

// fakeDaemon records what reached the daemon of a box.
type fakeDaemon struct {
	mu       sync.Mutex
	requests []*http.Request
}

func (d *fakeDaemon) RoundTrip(r *http.Request) (*http.Response, error) {
	d.mu.Lock()
	d.requests = append(d.requests, r)
	d.mu.Unlock()

	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}},
		Body: io.NopCloser(strings.NewReader("from the daemon")),
	}, nil
}

func (d *fakeDaemon) seen() []*http.Request {
	d.mu.Lock()
	defer d.mu.Unlock()

	return slices.Clone(d.requests)
}

type dataFixture struct {
	*fixture

	dp     *DataPlane
	daemon *fakeDaemon
	p      *core.Principal
	id     string
	envd   string
	traf   string
}

func newDataFixture(t *testing.T) *dataFixture {
	t.Helper()

	f := &dataFixture{fixture: newFixture(t, nil, nil), daemon: &fakeDaemon{}, p: coretest.Principal("a")}
	f.api.daemon = f.daemon
	f.dp = NewDataPlane(f.cfg, f.api, f.store)

	m := createSandbox(t, f.fixture, f.p, `{"templateID":"base"}`)
	f.id, _ = m["sandboxID"].(string)
	f.envd, _ = m["envdAccessToken"].(string)
	f.traf, _ = m["trafficAccessToken"].(string)

	return f
}

// envdDo sends a request to the envd host of a sandbox.
func (f *dataFixture) envdDo(method, sandboxID, path string, header http.Header) (*http.Response, map[string]any) {
	req := httptest.NewRequest(method, "https://49983-"+sandboxID+"."+sandboxDomain+path, nil)
	for k, v := range header {
		req.Header[k] = v
	}

	rec := httptest.NewRecorder()
	f.dp.Envd().ServeHTTP(rec, req)

	resp := rec.Result()

	var body map[string]any

	_ = json.NewDecoder(resp.Body).Decode(&body)

	return resp, body
}

func token(v string) http.Header { return http.Header{HeaderAccessToken: {v}} }

func TestEnvdForwardsTheSubset(t *testing.T) {
	t.Parallel()

	f := newDataFixture(t)

	for _, c := range []struct {
		method, path, target string
	}{
		{http.MethodGet, "/health", "box:exec"},
		{http.MethodPost, "/process.Process/Start", "box:exec"},
		{http.MethodPost, "/process.Process/SendSignal", "box:exec"},
		{http.MethodGet, "/files?path=a.txt&username=user", "box:files"},
		{http.MethodPost, "/files?path=a.txt", "box:files"},
		{http.MethodPost, "/filesystem.Filesystem/ListDir", "box:files"},
	} {
		h := token(f.envd)
		h.Set("Authorization", "Basic dXNlcjo=")
		h.Set("E2b-Sandbox-Id", f.id)
		h.Set(HeaderTrafficToken, f.traf)
		h.Set("Connect-Protocol-Version", "1")

		before := len(f.daemon.seen())

		resp, _ := f.envdDo(c.method, f.id, c.path, h)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d", c.method, c.path, resp.StatusCode)
		}

		seen := f.daemon.seen()
		if len(seen) != before+1 {
			t.Fatalf("%s %s did not reach the daemon", c.method, c.path)
		}

		got := seen[len(seen)-1]
		if got.URL.Host != "daemon.invalid" || got.URL.RequestURI() != c.path || got.Method != c.method {
			t.Errorf("%s %s reached the daemon as %s %s", c.method, c.path, got.Method, got.URL)
		}

		// Nothing that authenticated the caller travels to the box.
		for _, name := range []string{HeaderAccessToken, HeaderTrafficToken, "Authorization", "E2b-Sandbox-Id"} {
			if got.Header.Get(name) != "" {
				t.Errorf("%s: the daemon received %s", c.path, name)
			}
		}

		if got.Header.Get("Connect-Protocol-Version") != "1" {
			t.Errorf("%s: protocol headers must pass", c.path)
		}

		// The request ran as the principal the token was issued to, for
		// the action of its path.
		if last := f.api.daemons[len(f.api.daemons)-1]; last != f.p.OwnerKey+" "+c.target {
			t.Errorf("%s: target %q, want action %s", c.path, last, c.target)
		}
	}
}

func TestEnvdRefusesWhatTheDaemonAlsoServes(t *testing.T) {
	t.Parallel()

	f := newDataFixture(t)

	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/init"},
		{http.MethodGet, "/shell"},
		{http.MethodGet, "/shell?cols=80&rows=24"},
		{http.MethodGet, "/envs"},
		{http.MethodGet, "/metrics"},
		{http.MethodGet, "/"},
		{http.MethodPost, "/process.Process"},
		{http.MethodGet, "/files/../init"},
		{http.MethodPost, "//init"},
	} {
		resp, body := f.envdDo(c.method, f.id, c.path, token(f.envd))
		if resp.StatusCode != http.StatusNotImplemented {
			t.Errorf("%s %s: %d %v, want 501", c.method, c.path, resp.StatusCode, body)
		}
	}

	if n := len(f.daemon.seen()); n != 0 || len(f.api.daemons) != 0 {
		t.Fatalf("%d requests reached the daemon", n)
	}
}

func TestEnvdAuthentication(t *testing.T) {
	t.Parallel()

	f := newDataFixture(t)
	other := createSandbox(t, f.fixture, coretest.Principal("b"), `{"templateID":"base"}`)
	otherID, _ := other["sandboxID"].(string)
	otherToken, _ := other["envdAccessToken"].(string)

	for name, c := range map[string]struct {
		id     string
		header http.Header
	}{
		"no token":                  {f.id, nil},
		"unknown token":             {f.id, token(strings.Repeat("0", 64))},
		"the traffic token":         {f.id, token(f.traf)},
		"another sandbox's token":   {f.id, token(otherToken)},
		"a token on another host":   {otherID, token(f.envd)},
		"two tokens":                {f.id, http.Header{HeaderAccessToken: {f.envd, f.envd}}},
		"a JWT instead of a token":  {f.id, http.Header{"Authorization": {"Bearer " + f.envd}}},
		"the token as an API key":   {f.id, http.Header{HeaderAPIKey: {f.envd}}},
		"the token as a query":      {f.id, nil},
		"an unknown sandbox":        {strings.Repeat("0", 32), token(f.envd)},
		"the traffic token header":  {f.id, http.Header{HeaderTrafficToken: {f.traf}}},
		"the envd token as traffic": {f.id, http.Header{HeaderTrafficToken: {f.envd}}},
	} {
		path := "/health"
		if name == "the token as a query" {
			path += "?access_token=" + f.envd + "&X-Access-Token=" + f.envd
		}

		resp, body := f.envdDo(http.MethodGet, c.id, path, c.header)
		if resp.StatusCode != http.StatusUnauthorized || body["code"] != float64(http.StatusUnauthorized) {
			t.Errorf("%s: %d %v, want 401", name, resp.StatusCode, body)
		}
	}

	// A procedure gets a Connect error.
	resp, body := f.envdDo(http.MethodPost, f.id, "/process.Process/Start", nil)
	if resp.StatusCode != http.StatusUnauthorized || body["code"] != "unauthenticated" {
		t.Errorf("connect: %d %v", resp.StatusCode, body)
	}

	// A signed file URL carries no token and is outside the subset.
	resp, _ = f.envdDo(http.MethodGet, f.id, "/files?path=a&signature=v1_x", nil)
	if resp.StatusCode != http.StatusNotImplemented {
		t.Errorf("signed URL: %d, want 501", resp.StatusCode)
	}

	if n := len(f.daemon.seen()); n != 0 {
		t.Fatalf("%d unauthenticated requests reached the daemon", n)
	}

	// A host that is not an envd host is not served here at all.
	req := httptest.NewRequest(http.MethodGet, "https://8081-"+f.id+"."+sandboxDomain+"/health", nil)
	req.Header.Set(HeaderAccessToken, f.envd)

	rec := httptest.NewRecorder()
	f.dp.Envd().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound || f.dp.IsEnvd(req) {
		t.Fatalf("a port host on the envd handler: %d", rec.Code)
	}
}

func TestEnvdSandboxGoneAndTokenExpiry(t *testing.T) {
	t.Parallel()

	f := newDataFixture(t)

	// The box API refuses: forbidden stays forbidden.
	f.api.daemonErr = core.Forbidden()

	if resp, _ := f.envdDo(http.MethodGet, f.id, "/files?path=a", token(f.envd)); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("policy refusal: %d", resp.StatusCode)
	}

	f.api.daemonErr = nil

	if resp := f.do(t, f.p, http.MethodDelete, "/sandboxes/"+f.id, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("kill: %d", resp.StatusCode)
	}

	// The SDKs read this as "the sandbox is not running".
	resp, body := f.envdDo(http.MethodGet, f.id, "/health", token(f.envd))
	if msg, _ := body["message"].(string); resp.StatusCode != http.StatusBadGateway || !strings.Contains(msg, "was not found") {
		t.Fatalf("health after kill: %d %v", resp.StatusCode, body)
	}

	resp, body = f.envdDo(http.MethodPost, f.id, "/process.Process/Start", token(f.envd))
	if msg, _ := body["message"].(string); resp.StatusCode != http.StatusBadGateway || body["code"] != "unavailable" ||
		!strings.Contains(msg, "was not found") {
		t.Fatalf("start after kill: %d %v", resp.StatusCode, body)
	}

	// Without the token nobody learns that the sandbox ended.
	if resp, _ = f.envdDo(http.MethodGet, f.id, "/health", token("nope")); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("health after kill with a bad token: %d", resp.StatusCode)
	}

	// A token ends with the access token that obtained it.
	g := newDataFixture(t)
	g.dp.tokens.now = func() time.Time { return g.p.ExpiresAt.Add(time.Second) }

	if resp, _ = g.envdDo(http.MethodGet, g.id, "/health", token(g.envd)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after the access token expired: %d", resp.StatusCode)
	}

	// Turning the layer off ends every token.
	h := newDataFixture(t)
	h.cfg.E2B.Enabled = false

	if resp, _ = h.envdDo(http.MethodGet, h.id, "/health", token(h.envd)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("disabled: %d", resp.StatusCode)
	}

	if n := len(f.daemon.seen()) + len(g.daemon.seen()) + len(h.daemon.seen()); n != 0 {
		t.Fatalf("%d requests reached a daemon", n)
	}
}

func TestTrafficToken(t *testing.T) {
	t.Parallel()

	f := newDataFixture(t)

	var got *http.Request

	ports := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r

		w.WriteHeader(http.StatusNoContent)
	})

	send := func(host, tok string) int {
		got = nil

		req := httptest.NewRequest(http.MethodGet, "https://"+host+"."+sandboxDomain+"/app", nil)
		req.Header.Set(HeaderTrafficToken, tok)
		req.Header.Set("Authorization", "Bearer something")

		if !HasTrafficToken(req) {
			t.Fatal("HasTrafficToken")
		}

		rec := httptest.NewRecorder()
		f.dp.Traffic(ports).ServeHTTP(rec, req)

		return rec.Code
	}

	if code := send("8081-"+f.id, f.traf); code != http.StatusNoContent || got == nil {
		t.Fatalf("traffic token: %d", code)
	}

	p, ok := core.PrincipalFrom(got.Context())
	if !ok || p.OwnerKey != f.p.OwnerKey || got.Header.Get(HeaderTrafficToken) != "" || got.Header.Get("Authorization") != "" {
		t.Fatalf("the ports handler saw principal %v, headers %v", p, got.Header)
	}

	for name, c := range map[string]struct{ host, tok string }{
		"the envd token":         {"8081-" + f.id, f.envd},
		"an unknown token":       {"8081-" + f.id, "nope"},
		"another sandbox":        {"8081-" + strings.Repeat("0", 32), f.traf},
		"the daemon's envd port": {"49983-" + f.id, f.traf},
	} {
		if code := send(c.host, c.tok); (code != http.StatusUnauthorized && code != http.StatusNotFound) || got != nil {
			t.Errorf("%s: %d, reached the ports handler: %v", name, code, got != nil)
		}
	}

	if resp := f.do(t, f.p, http.MethodDelete, "/sandboxes/"+f.id, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("kill: %d", resp.StatusCode)
	}

	if code := send("8081-"+f.id, f.traf); code != http.StatusBadGateway || got != nil {
		t.Fatalf("after kill: %d", code)
	}
}

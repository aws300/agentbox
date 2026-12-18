package e2b

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

const (
	openAPIPath = "../../../../reference/sources/e2b/spec/openapi.yml"
	subsetDoc   = "../../../../docs/e2b-subset.md"
)

// openAPIRoutes reads every (method, path) of the saved OpenAPI document.
func openAPIRoutes(t *testing.T) [][2]string {
	t.Helper()

	raw, err := os.ReadFile(openAPIPath)
	if err != nil {
		t.Fatal(err)
	}

	pathRe := regexp.MustCompile(`^  (/\S*):\s*$`)
	methodRe := regexp.MustCompile(`^    (get|post|put|patch|delete):\s*$`)

	var (
		out  [][2]string
		path string
	)

	for line := range strings.SplitSeq(string(raw), "\n") {
		if m := pathRe.FindStringSubmatch(line); m != nil {
			path = m[1]

			continue
		}

		if m := methodRe.FindStringSubmatch(line); m != nil && path != "" {
			out = append(out, [2]string{strings.ToUpper(m[1]), path})
		}
	}

	if len(out) < 100 {
		t.Fatalf("read only %d routes from %s", len(out), openAPIPath)
	}

	return out
}

var wantImplemented = []string{
	"DELETE /sandboxes/{sandboxID}",
	"GET /sandboxes",
	"GET /sandboxes/{sandboxID}",
	"GET /v2/sandboxes",
	"POST /sandboxes",
	"POST /sandboxes/{sandboxID}/connect",
	"POST /sandboxes/{sandboxID}/refreshes",
	"POST /sandboxes/{sandboxID}/timeout",
	"POST /v2/sandboxes",
	"POST /v2/sandboxes/{sandboxID}/connect",
}

var paramRe = regexp.MustCompile(`\{[^}]+\}`)

// Every route of the saved OpenAPI document is covered by a row of Routes
// other than the catch-all; exactly the expected ones are implemented, and
// every other one answers 501 through the handler.
func TestRouteTable(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")

	var implemented []string

	for _, rt := range openAPIRoutes(t) {
		method, path := rt[0], rt[1]
		row := RouteFor(method, path)

		if row.Path == "/**" {
			t.Errorf("%s %s is only covered by the catch-all; give it a row", method, path)
		}

		if row.Implemented() {
			implemented = append(implemented, method+" "+path)

			continue
		}

		resp := f.do(t, p, method, paramRe.ReplaceAllString(path, "x1"), "{}")

		var body apiError

		_ = json.NewDecoder(resp.Body).Decode(&body)

		if resp.StatusCode != http.StatusNotImplemented || body.Code != http.StatusNotImplemented ||
			!strings.Contains(body.Message, "outside the agentbox E2B subset") {
			t.Errorf("%s %s: %d %+v, want 501", method, path, resp.StatusCode, body)
		}
	}

	sort.Strings(implemented)

	if !slices.Equal(implemented, wantImplemented) {
		t.Errorf("implemented routes:\n got %v\nwant %v", implemented, wantImplemented)
	}

	// Every implemented row of Routes is an OpenAPI route.
	for _, r := range Routes {
		if r.Implemented() && !slices.Contains(wantImplemented, r.Method+" "+r.Path) {
			t.Errorf("row %s %s is implemented but not expected", r.Method, r.Path)
		}
	}

	// A route newer than the saved document is 501 too.
	resp := f.do(t, p, http.MethodPost, "/v9/sandboxes/x/teleport", "{}")
	if resp.StatusCode != http.StatusNotImplemented {
		t.Errorf("unknown route: %d, want 501", resp.StatusCode)
	}
}

// docs/e2b-subset.md is rendered from Routes.
func TestSubsetDoc(t *testing.T) {
	t.Parallel()

	want := SubsetMarkdown()

	if os.Getenv("AGENTBOX_UPDATE_DOCS") == "1" {
		err := os.WriteFile(subsetDoc, []byte(want), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	got, err := os.ReadFile(subsetDoc)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != want {
		t.Fatal("docs/e2b-subset.md is stale: run AGENTBOX_UPDATE_DOCS=1 go test ./internal/entry/e2b/")
	}
}

func decodeMap(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()

	var m map[string]any

	err := json.NewDecoder(resp.Body).Decode(&m)
	if err != nil {
		t.Fatal(err)
	}

	return m
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	sort.Strings(out)

	return out
}

func createSandbox(t *testing.T, f *fixture, p *core.Principal, body string) map[string]any {
	t.Helper()

	resp := f.do(t, p, http.MethodPost, "/v2/sandboxes", body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, decodeMap(t, resp))
	}

	return decodeMap(t, resp)
}

func TestCreateResponseShape(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")

	m := createSandbox(t, f, p, `{"templateID":"base","timeout":600,"metadata":{"app":"x"},"secure":true,"autoPause":false}`)

	// components.schemas.Sandbox: required templateID, sandboxID,
	// clientID, envdVersion.
	want := []string{
		"clientID", "cpuCount", "domain", "envdAccessToken", "envdVersion", "memoryMB",
		"sandboxID", "templateID", "trafficAccessToken",
	}
	if got := keys(m); !slices.Equal(got, want) {
		t.Fatalf("keys %v, want %v", got, want)
	}

	if m["templateID"] != "base" || m["domain"] != sandboxDomain || m["envdVersion"] != "0.5.7" ||
		m["cpuCount"] != float64(2) || m["memoryMB"] != float64(8192) {
		t.Fatalf("values: %v", m)
	}

	if len(f.api.created) != 1 || f.api.created[0].Environment != "dev" ||
		f.api.created[0].IdleTimeout != 600*time.Second || f.api.created[0].Name != "" {
		t.Fatalf("create request: %+v", f.api.created)
	}

	id := m["sandboxID"].(string)
	envd := m["envdAccessToken"].(string)
	traffic := m["trafficAccessToken"].(string)
	tokens := NewTokens(f.cfg, f.store)
	ctx := context.Background()

	g, err := tokens.Verify(ctx, PurposeEnvd, id, envd)
	if err != nil || g.Principal.OwnerKey != p.OwnerKey || g.SandboxID != id {
		t.Fatalf("envd token: %v %+v", err, g)
	}

	if _, err := tokens.Verify(ctx, PurposeTraffic, id, traffic); err != nil {
		t.Fatalf("traffic token: %v", err)
	}

	for _, c := range []struct {
		purpose Purpose
		id, tok string
	}{
		{PurposeEnvd, id, traffic}, {PurposeTraffic, id, envd}, {PurposeEnvd, "other", envd}, {PurposeEnvd, id, ""},
	} {
		if _, err := tokens.Verify(ctx, c.purpose, c.id, c.tok); !core.IsCode(err, core.CodeUnauthenticated) {
			t.Errorf("Verify(%s, %s): %v, want unauthenticated", c.purpose, c.id, err)
		}
	}

	// The store holds digests, never the token.
	for _, k := range []string{envd, traffic} {
		if _, err := f.store.PeekOnce(ctx, k); err == nil {
			t.Fatal("a token is stored under itself")
		}
	}

	// Default timeout, idempotency key, and an environment without ports.
	req := httptest.NewRequest(http.MethodPost, "/v2/sandboxes", strings.NewReader(`{"templateID":"quiet"}`))
	req.Header.Set("Idempotency-Key", "abc-1")

	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req.WithContext(core.WithPrincipal(req.Context(), p)))

	if rec.Code != http.StatusCreated {
		t.Fatalf("create quiet: %d %s", rec.Code, rec.Body)
	}

	var q map[string]any

	_ = json.Unmarshal(rec.Body.Bytes(), &q)
	if _, ok := q["trafficAccessToken"]; ok {
		t.Fatal("a traffic token for an environment without ports")
	}

	last := f.api.created[len(f.api.created)-1]
	if last.IdleTimeout != 300*time.Second || last.Name != "e2b-abc-1" {
		t.Fatalf("defaults: %+v", last)
	}
}

func TestCreateTemplateMapping(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")

	for _, c := range []struct {
		body string
		want int
	}{
		{`{"templateID":"base"}`, http.StatusCreated},
		{`{"templateID":"unknown"}`, http.StatusNotFound},
		{`{"templateID":"py"}`, http.StatusNotFound},  // Code Interpreter: no envd
		{`{"templateID":"cmd"}`, http.StatusNotFound}, // runtime without boxd
		{`{"templateID":"dev"}`, http.StatusNotFound}, // an environment name is not a template
		{`{}`, http.StatusBadRequest},
		{`not json`, http.StatusBadRequest},
		{`{"templateID":"base","timeout":0}`, http.StatusBadRequest},
	} {
		resp := f.do(t, p, http.MethodPost, "/v2/sandboxes", c.body)
		if resp.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", c.body, resp.StatusCode, c.want)
		}
	}
}

func TestCreateFieldsOutsideSubset(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")

	for _, c := range []struct {
		body string
		want int
	}{
		{`{"templateID":"base","cpuCount":4}`, http.StatusNotImplemented},
		{`{"templateID":"base","memoryMB":1024}`, http.StatusNotImplemented},
		{`{"templateID":"base","autoPause":true}`, http.StatusNotImplemented},
		{`{"templateID":"base","autoResume":{"enabled":true}}`, http.StatusNotImplemented},
		{`{"templateID":"base","network":{"denyOut":["0.0.0.0/0"]}}`, http.StatusNotImplemented},
		{`{"templateID":"base","allow_internet_access":true}`, http.StatusNotImplemented},
		{`{"templateID":"base","volumeMounts":[{"name":"v","path":"/v"}]}`, http.StatusNotImplemented},
		{`{"templateID":"base","mcp":{"x":{"k":"v"}}}`, http.StatusNotImplemented},
		{`{"templateID":"base","futureField":1}`, http.StatusNotImplemented},
		// Unset or zero values pass: the SDK sends what the caller set.
		{`{"templateID":"base","envVars":{},"autoResume":{"enabled":false},"network":null,"autoPauseMemory":true}`, http.StatusCreated},
	} {
		resp := f.do(t, p, http.MethodPost, "/v2/sandboxes", c.body)
		if resp.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", c.body, resp.StatusCode, c.want)
		}
	}
}

// TestCreateTakesNoWorkspaceGrant: the E2B layer creates boxes without a
// workspace. A grant in the body is a field outside the subset, and one in a
// header is not read: no creation ever carries one.
func TestCreateTakesNoWorkspaceGrant(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")

	for _, field := range []string{"workspaceGrant", "workspace_grant", "workspace"} {
		body := fmt.Sprintf(`{"templateID":"base",%q:"aaa.bbb.ccc"}`, field)

		resp := f.do(t, p, http.MethodPost, "/v2/sandboxes", body)
		if resp.StatusCode != http.StatusNotImplemented {
			t.Errorf("%s: %d, want 501", body, resp.StatusCode)
		}
	}

	createSandbox(t, f, p, `{"templateID":"base","metadata":{"workspaceGrant":"aaa.bbb.ccc"}}`)

	f.api.mu.Lock()
	defer f.api.mu.Unlock()

	if len(f.api.created) != 1 {
		t.Fatalf("%d creations, want the one without the field", len(f.api.created))
	}

	for _, req := range f.api.created {
		if req.WorkspaceGrant != "" {
			t.Fatalf("a creation of the E2B layer carries a grant: %+v", req)
		}
	}
}

func TestGetAndListShapes(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")

	id := createSandbox(t, f, p, `{"templateID":"base","metadata":{"app":"x"}}`)["sandboxID"].(string)

	resp := f.do(t, p, http.MethodGet, "/sandboxes/"+id, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get: %d", resp.StatusCode)
	}

	m := decodeMap(t, resp)

	// components.schemas.SandboxDetail, required: templateID, sandboxID,
	// clientID, startedAt, cpuCount, memoryMB, diskSizeMB, endAt, state,
	// envdVersion, pausedRetentionSeconds, expiresAt.
	want := []string{
		"clientID", "cpuCount", "diskSizeMB", "domain", "endAt", "envdVersion", "expiresAt", "memoryMB",
		"metadata", "pausedRetentionSeconds", "sandboxID", "startedAt", "state", "templateID",
	}
	if got := keys(m); !slices.Equal(got, want) {
		t.Fatalf("detail keys %v, want %v", got, want)
	}

	if m["state"] != "running" || m["expiresAt"] != nil || m["pausedRetentionSeconds"] != nil ||
		m["metadata"].(map[string]any)["app"] != "x" {
		t.Fatalf("detail: %v", m)
	}

	if _, err := time.Parse(time.RFC3339Nano, m["startedAt"].(string)); err != nil {
		t.Fatal(err)
	}

	resp = f.do(t, p, http.MethodGet, "/v2/sandboxes", "")

	var list []map[string]any

	_ = json.NewDecoder(resp.Body).Decode(&list)

	if resp.StatusCode != http.StatusOK || len(list) != 1 || resp.Header.Get("X-Total-Running") != "1" {
		t.Fatalf("list: %d %v", resp.StatusCode, list)
	}

	// components.schemas.ListedSandbox.
	want = []string{
		"clientID", "cpuCount", "diskSizeMB", "endAt", "envdVersion", "expiresAt", "memoryMB",
		"metadata", "pausedRetentionSeconds", "sandboxID", "startedAt", "state", "templateID",
	}
	if got := keys(list[0]); !slices.Equal(got, want) {
		t.Fatalf("listed keys %v, want %v", got, want)
	}
}

func TestListFiltersAndPages(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")

	var ids []string

	for _, app := range []string{"x", "y", "x"} {
		ids = append(ids, createSandbox(t, f, p, `{"templateID":"base","metadata":{"app":"`+app+`"}}`)["sandboxID"].(string))

		time.Sleep(2 * time.Millisecond)
	}

	// A box of an environment that is no template target is not a sandbox.
	_, _ = f.api.Create(coretest.Ctx(p), box.CreateRequest{Environment: "code"})

	get := func(q string) ([]string, http.Header) {
		resp := f.do(t, p, http.MethodGet, "/v2/sandboxes"+q, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list %s: %d", q, resp.StatusCode)
		}

		var list []listedJSON

		_ = json.NewDecoder(resp.Body).Decode(&list)

		var got []string
		for _, s := range list {
			got = append(got, s.SandboxID)
		}

		return got, resp.Header
	}

	if got, h := get(""); !slices.Equal(got, []string{ids[2], ids[1], ids[0]}) || h.Get("X-Total-Running") != "3" {
		t.Fatalf("default order: %v", got)
	}

	if got, _ := get("?order=asc"); !slices.Equal(got, ids) {
		t.Fatalf("asc: %v", got)
	}

	// The SDK encodes each key and value, then the query string.
	if got, _ := get("?metadata=app%3Dx"); !slices.Equal(got, []string{ids[2], ids[0]}) {
		t.Fatalf("metadata: %v", got)
	}

	if got, _ := get("?state=paused"); len(got) != 0 {
		t.Fatalf("paused: %v", got)
	}

	if got, _ := get("?template=other"); len(got) != 0 {
		t.Fatalf("template: %v", got)
	}

	page, h := get("?limit=2")
	if !slices.Equal(page, []string{ids[2], ids[1]}) || h.Get("X-Next-Token") == "" {
		t.Fatalf("page 1: %v %v", page, h)
	}

	page, h = get("?limit=2&nextToken=" + h.Get("X-Next-Token"))
	if !slices.Equal(page, []string{ids[0]}) || h.Get("X-Next-Token") != "" {
		t.Fatalf("page 2: %v", page)
	}

	for _, q := range []string{"?limit=0", "?limit=101", "?order=up", "?state=gone", "?nextToken=bm9wZQ", "?startedAfter=yesterday"} {
		if resp := f.do(t, p, http.MethodGet, "/v2/sandboxes"+q, ""); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", q, resp.StatusCode)
		}
	}

	// The deprecated list.
	resp := f.do(t, p, http.MethodGet, "/sandboxes?metadata=app%3Dy", "")

	var v1 []listedJSON

	_ = json.NewDecoder(resp.Body).Decode(&v1)

	if len(v1) != 1 || v1[0].SandboxID != ids[1] {
		t.Fatalf("v1 list: %v", v1)
	}
}

func TestKill(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")
	m := createSandbox(t, f, p, `{"templateID":"base"}`)
	id := m["sandboxID"].(string)

	if resp := f.do(t, p, http.MethodDelete, "/sandboxes/"+id, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("kill: %d", resp.StatusCode)
	}

	// The SDK reads 404 as "already gone".
	for _, method := range []string{http.MethodDelete, http.MethodGet} {
		if resp := f.do(t, p, method, "/sandboxes/"+id, ""); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s after kill: %d", method, resp.StatusCode)
		}
	}

	if _, err := NewTokens(f.cfg, f.store).Verify(context.Background(), PurposeEnvd, id,
		m["envdAccessToken"].(string)); err == nil {
		t.Fatal("a token outlived its sandbox")
	}
}

func TestForeignSandboxIsNotFound(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	owner, other := coretest.Principal("a"), coretest.Principal("b")
	id := createSandbox(t, f, owner, `{"templateID":"base"}`)["sandboxID"].(string)

	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/sandboxes/" + id, ""},
		{http.MethodDelete, "/sandboxes/" + id, ""},
		{http.MethodPost, "/v2/sandboxes/" + id + "/connect", "{}"},
		{http.MethodPost, "/sandboxes/" + id + "/connect", `{"timeout":60}`},
		{http.MethodPost, "/sandboxes/" + id + "/timeout", `{"timeout":60}`},
		{http.MethodPost, "/sandboxes/" + id + "/refreshes", `{}`},
	} {
		resp := f.do(t, other, c.method, c.path, c.body)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s by another principal: %d, want 404", c.method, c.path, resp.StatusCode)
		}
	}

	resp := f.do(t, other, http.MethodGet, "/v2/sandboxes", "")

	var list []listedJSON

	_ = json.NewDecoder(resp.Body).Decode(&list)

	if len(list) != 0 {
		t.Fatalf("another principal lists %v", list)
	}

	if len(f.api.stopped) != 0 {
		t.Fatal("another principal stopped the box")
	}
}

func TestDisabledIsNotFound(t *testing.T) {
	t.Parallel()

	f := newFixture(t, func(c *config.Config) { c.E2B.Enabled = false }, nil)

	for _, p := range []*core.Principal{coretest.Principal("a"), nil} {
		for _, c := range []struct{ method, path string }{
			{http.MethodPost, "/v2/sandboxes"}, {http.MethodGet, "/v2/sandboxes"},
			{http.MethodGet, "/sandboxes/x"}, {http.MethodPost, "/sandboxes/x/pause"}, {http.MethodGet, "/templates"},
		} {
			if resp := f.do(t, p, c.method, c.path, `{"templateID":"base"}`); resp.StatusCode != http.StatusNotFound {
				t.Errorf("disabled %s %s: %d, want 404", c.method, c.path, resp.StatusCode)
			}
		}
	}

	if len(f.api.created) != 0 {
		t.Fatal("disabled layer created a box")
	}
}

func TestNoPrincipalIsUnauthorized(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)

	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/v2/sandboxes"}, {http.MethodGet, "/v2/sandboxes"},
		{http.MethodGet, "/sandboxes/x"}, {http.MethodPost, "/sandboxes/x/pause"},
	} {
		resp := f.do(t, nil, c.method, c.path, `{"templateID":"base"}`)
		if resp.StatusCode != http.StatusUnauthorized || decodeMap(t, resp)["code"] != float64(401) {
			t.Errorf("%s %s without principal: %d, want 401", c.method, c.path, resp.StatusCode)
		}
	}
}

func TestIssuerGate(t *testing.T) {
	t.Parallel()

	f := newFixture(t, func(c *config.Config) { c.E2B.Issuers = []string{"other"} }, nil)

	if resp := f.do(t, coretest.Principal("a"), http.MethodGet, "/v2/sandboxes", ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("issuer outside e2b.issuers: %d, want 403", resp.StatusCode)
	}
}

func TestPolicyIsCheckedBeforeCreate(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	f.authz.Deny = map[core.Action]bool{core.ActionBoxExec: true}

	if resp := f.do(t, coretest.Principal("a"), http.MethodPost, "/v2/sandboxes", `{"templateID":"base"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("create without box:exec: %d, want 403", resp.StatusCode)
	}

	if len(f.api.created) != 0 {
		t.Fatal("a box was created before the policy check")
	}

	// Without box:port the sandbox works, without a traffic token.
	f.authz.Deny = map[core.Action]bool{core.ActionBoxPort: true}

	m := createSandbox(t, f, coretest.Principal("a"), `{"templateID":"base"}`)
	if _, ok := m["trafficAccessToken"]; ok {
		t.Fatal("traffic token without box:port")
	}
}

func TestConnectIssuesNewTokens(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")
	m := createSandbox(t, f, p, `{"templateID":"base","timeout":600}`)
	id := m["sandboxID"].(string)

	for _, c := range []struct{ path, body string }{
		{"/v2/sandboxes/" + id + "/connect", ""},
		{"/v2/sandboxes/" + id + "/connect", `{"timeout":60,"memory":false}`},
		{"/sandboxes/" + id + "/connect", `{"timeout":60}`},
	} {
		resp := f.do(t, p, http.MethodPost, c.path, c.body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("connect %s: %d", c.body, resp.StatusCode)
		}

		got := decodeMap(t, resp)
		if got["sandboxID"] != id || got["envdAccessToken"] == m["envdAccessToken"] || got["envdAccessToken"] == "" {
			t.Fatalf("connect: %v", got)
		}
	}

	if resp := f.do(t, p, http.MethodPost, "/sandboxes/"+id+"/connect", `{}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("deprecated connect without timeout: %d, want 400", resp.StatusCode)
	}
}

func TestTimeoutAndRefresh(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")
	id := createSandbox(t, f, p, `{"templateID":"base","timeout":600}`)["sandboxID"].(string)

	for _, c := range []struct {
		path, body string
		want       int
	}{
		{"/sandboxes/" + id + "/timeout", `{"timeout":600}`, http.StatusNoContent}, // unchanged
		{"/sandboxes/" + id + "/timeout", `{"timeout":3600}`, http.StatusNoContent},
		{"/sandboxes/" + id + "/timeout", `{"timeout":60}`, http.StatusNoContent}, // set: also shorter
		{"/sandboxes/" + id + "/timeout", `{}`, http.StatusBadRequest},
		{"/sandboxes/" + id + "/refreshes", ``, http.StatusNoContent},
		{"/sandboxes/" + id + "/refreshes", `{"duration":30}`, http.StatusNoContent}, // refresh: only longer
		{"/sandboxes/" + id + "/refreshes", `{"duration":120}`, http.StatusNoContent},
		{"/sandboxes/" + id + "/refreshes", `{"duration":3601}`, http.StatusBadRequest},
		{"/v2/sandboxes/" + id + "/connect", `{"timeout":30}`, http.StatusOK}, // connect: only longer
		{"/v2/sandboxes/" + id + "/connect", `{"timeout":900}`, http.StatusOK},
	} {
		if resp := f.do(t, p, http.MethodPost, c.path, c.body); resp.StatusCode != c.want {
			t.Errorf("%s %s: %d, want %d", c.path, c.body, resp.StatusCode, c.want)
		}
	}

	want := []time.Duration{time.Hour, time.Minute, 2 * time.Minute, 15 * time.Minute}
	if !slices.Equal(f.api.set, want) {
		t.Fatalf("SetIdleTimeout calls %v, want %v", f.api.set, want)
	}

	// Another principal's sandbox does not exist.
	if resp := f.do(t, coretest.Principal("b"), http.MethodPost, "/sandboxes/"+id+"/timeout",
		`{"timeout":3600}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign set-timeout: %d", resp.StatusCode)
	}
}

func TestCreateEnvVars(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")

	createSandbox(t, f, p, `{"templateID":"base","envVars":{"A":"1","B":""}}`)
	createSandbox(t, f, p, `{"templateID":"base","envVars":{}}`)
	createSandbox(t, f, p, `{"templateID":"base","envVars":null}`)

	if got := f.api.created[0].Env; len(got) != 2 || got["A"] != "1" {
		t.Fatalf("Env = %v", got)
	}

	if f.api.created[1].Env != nil || f.api.created[2].Env != nil {
		t.Fatalf("an empty envVars must be no Env: %+v", f.api.created[1:])
	}

	for _, body := range []string{
		`{"templateID":"base","envVars":{"A":1}}`, `{"templateID":"base","envVars":["A=1"]}`,
		`{"templateID":"base","envVars":"A=1"}`,
	} {
		if resp := f.do(t, p, http.MethodPost, "/v2/sandboxes", body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, resp.StatusCode)
		}
	}
}

func TestBearerFromE2BHeaders(t *testing.T) {
	t.Parallel()

	const jwt = "eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiJ4In0.c2ln"

	var got http.Header

	h := BearerFromE2BHeaders(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))

	for _, c := range []struct {
		name          string
		apiKey, authz string
		wantAuthz     string
	}{
		{"jwt in api key", jwt, "", "Bearer " + jwt},
		{"e2b api key is not identity", "e2b_0123456789abcdef", "", ""},
		{"authorization wins", jwt, "Bearer other", "Bearer other"},
		{"neither", "", "", ""},
		{"authorization only", "", "Bearer " + jwt, "Bearer " + jwt},
	} {
		req := httptest.NewRequest(http.MethodGet, "/v2/sandboxes", nil)
		if c.apiKey != "" {
			req.Header.Set("X-API-KEY", c.apiKey)
		}

		if c.authz != "" {
			req.Header.Set("Authorization", c.authz)
		}

		h.ServeHTTP(httptest.NewRecorder(), req)

		if got.Get("Authorization") != c.wantAuthz || got.Get(HeaderAPIKey) != "" {
			t.Errorf("%s: Authorization %q, X-API-Key %q", c.name, got.Get("Authorization"), got.Get(HeaderAPIKey))
		}
	}
}

func TestParseHost(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		host string
		port int
		id   string
		ok   bool
	}{
		{"49983-abc." + sandboxDomain, 49983, "abc", true},
		{"8081-abc." + sandboxDomain + ":443", 8081, "abc", true},
		{"api." + sandboxDomain, 0, "", false},
		{"49983-abc.evil.test", 0, "", false},
		{"x.49983-abc." + sandboxDomain, 0, "", false},
		{"049983-abc." + sandboxDomain, 0, "", false},
		{"70000-abc." + sandboxDomain, 0, "", false},
	} {
		port, id, ok := ParseHost(c.host, sandboxDomain)
		if port != c.port || id != c.id || ok != c.ok {
			t.Errorf("ParseHost(%q) = %d %q %v", c.host, port, id, ok)
		}
	}
}

func TestTokenEndsWithAccessToken(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil, nil)
	p := coretest.Principal("a")
	m := createSandbox(t, f, p, `{"templateID":"base"}`)

	tokens := NewTokens(f.cfg, f.store)
	tokens.now = func() time.Time { return p.ExpiresAt.Add(time.Second) }

	if _, err := tokens.Verify(context.Background(), PurposeEnvd, m["sandboxID"].(string),
		m["envdAccessToken"].(string)); err == nil {
		t.Fatal("a token outlived the access token that obtained it")
	}
}

func TestConfig(t *testing.T) {
	t.Parallel()

	base := "server: {public_url: https://agentbox.example.com, sandbox_domain: sandbox.example.test}\n" +
		"environments: [{name: dev, backend: runtime, runtime: " +
		"{arn: arn, daemon: boxd, daemon_port: 8000, allowed_ports: [8000]}}]\n"

	for _, c := range []struct {
		yaml string
		ok   bool
	}{
		{"", true},
		{"e2b: {enabled: true, templates: {base: dev}, envd_version: 0.5.7}\n", true},
		{"e2b: {enabled: true, templates: {base: dev}}\n", false},
		{"e2b: {enabled: true, templates: {base: dev}, envd_version: 0.0.9}\n", false},
		{"e2b: {enabled: true, envd_version: 0.5.7}\n", false},
		{"e2b: {enabled: false, envd_version: nonsense}\n", true},
	} {
		// Only the e2b section is under test; the rest of this minimal
		// file is incomplete on purpose.
		_, err := config.Parse([]byte(base + c.yaml))
		if err == nil || strings.Contains(err.Error(), "e2b") == c.ok {
			t.Errorf("%q: %v", c.yaml, err)
		}
	}

	cfg := testConfig()
	if err := cfg.E2B.CheckReferences(cfg); err == nil || !strings.Contains(err.Error(), `"py"`) ||
		!strings.Contains(err.Error(), `"cmd"`) || strings.Contains(err.Error(), `"base"`) {
		t.Fatalf("CheckReferences: %v", err)
	}
}

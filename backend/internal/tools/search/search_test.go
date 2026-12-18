package search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
)

// fakeClient records every InvokeWebSearch call.
type fakeClient struct {
	mu    sync.Mutex
	calls []*bedrockagentcore.InvokeWebSearchInput
	out   *bedrockagentcore.InvokeWebSearchOutput
	err   error
}

func (f *fakeClient) InvokeWebSearch(
	_ context.Context, in *bedrockagentcore.InvokeWebSearchInput, _ ...func(*bedrockagentcore.Options),
) (*bedrockagentcore.InvokeWebSearchOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, in)
	if f.err != nil {
		return nil, f.err
	}

	if f.out != nil {
		return f.out, nil
	}

	return &bedrockagentcore.InvokeWebSearchOutput{}, nil
}

func (f *fakeClient) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.calls)
}

func (f *fakeClient) last() *bedrockagentcore.InvokeWebSearchInput {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls[len(f.calls)-1]
}

type env struct {
	svc     *Service
	client  *fakeClient
	store   *coretest.Store
	authz   *coretest.Authorizer
	aws     *coretest.AWS
	auditor *coretest.Auditor
}

func baseConfig() *config.Config {
	return &config.Config{
		AWS:    config.AWS{Region: "us-west-2", DataPlaneRoleARN: "arn:aws:iam::111122223333:role/data-plane"},
		Search: config.Search{Enabled: true},
	}
}

func newEnv(t *testing.T, mutate func(*config.Config)) *env {
	t.Helper()

	cfg := baseConfig()
	if mutate != nil {
		mutate(cfg)
	}

	e := &env{
		client: &fakeClient{},
		store:  coretest.NewStore(),
		authz: &coretest.Authorizer{Scopes: map[core.Action]string{
			core.ActionSearchQuery: core.ScopeSearchUse,
		}},
		aws:     &coretest.AWS{},
		auditor: &coretest.Auditor{},
	}

	e.svc = NewService(cfg, e.store, e.authz, e.aws, e.auditor,
		WithClientFactory(func(aws.Config) Client { return e.client }),
		WithLogger(slog.New(slog.DiscardHandler)))

	return e
}

func codeOf(t *testing.T, err error, want core.Code) *core.Error {
	t.Helper()

	var ce *core.Error
	if !errors.As(err, &ce) {
		t.Fatalf("error %v is not a *core.Error", err)
	}

	if ce.Code != want {
		t.Fatalf("code = %v, want %v (%v)", ce.Code, want, err)
	}

	return ce
}

func TestScopeMissingIsForbiddenWithoutAWSCalls(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	p := coretest.Principal("a", core.ScopeBoxUse)
	ctx := coretest.Ctx(p)

	_, err := e.svc.Search(ctx, Request{Query: "golang"})
	codeOf(t, err, core.CodeForbidden)

	if e.client.n() != 0 || e.aws.Calls != 0 {
		t.Fatalf("AWS was called: client=%d sessions=%d", e.client.n(), e.aws.Calls)
	}

	if tools := e.svc.Tools(ctx, p, core.Binding{}); len(tools) != 0 {
		t.Fatalf("web_search listed without scope: %v", tools)
	}

	// A direct tools/call is checked again.
	full := e.svc.Tools(coretest.Ctx(coretest.Principal("b")), coretest.Principal("b"), core.Binding{})
	if len(full) != 1 {
		t.Fatalf("tools with scope = %d, want 1", len(full))
	}

	_, err = full[0].Call(ctx, json.RawMessage(`{"query":"golang"}`))
	codeOf(t, err, core.CodeForbidden)

	if e.client.n() != 0 {
		t.Fatal("AWS was called through the tool")
	}
}

func TestPolicyDeny(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	e.authz.Deny = map[core.Action]bool{core.ActionSearchQuery: true}
	p := coretest.Principal("a")
	ctx := coretest.Ctx(p)

	_, err := e.svc.Search(ctx, Request{Query: "golang"})
	codeOf(t, err, core.CodeForbidden)

	if e.client.n() != 0 || e.aws.Calls != 0 {
		t.Fatal("AWS was called after a policy deny")
	}

	if len(e.svc.Tools(ctx, p, core.Binding{})) != 0 {
		t.Fatal("web_search listed although policy denies")
	}

	if len(e.authz.Checks) != 1 || e.authz.Checks[0].Resource != (core.Resource{Type: core.ResourceSearch, ID: "web"}) {
		t.Fatalf("checks = %+v", e.authz.Checks)
	}
}

func TestNoPrincipalAndExpired(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)

	_, err := e.svc.Search(context.Background(), Request{Query: "x"})
	codeOf(t, err, core.CodeUnauthenticated)

	p := coretest.Principal("a")
	p.ExpiresAt = time.Now().Add(-time.Second)

	_, err = e.svc.Search(coretest.Ctx(p), Request{Query: "x"})
	codeOf(t, err, core.CodeUnauthenticated)

	if e.client.n() != 0 || e.aws.Calls != 0 {
		t.Fatal("AWS was called for an expired principal")
	}
}

func TestDisabled(t *testing.T) {
	t.Parallel()

	e := newEnv(t, func(c *config.Config) { c.Search.Enabled = false })
	p := coretest.Principal("a")
	ctx := coretest.Ctx(p)

	_, err := e.svc.Search(ctx, Request{Query: "x"})
	codeOf(t, err, core.CodeUnsupported)

	if len(e.svc.Tools(ctx, p, core.Binding{})) != 0 {
		t.Fatal("web_search listed while disabled")
	}

	if e.client.n() != 0 {
		t.Fatal("AWS was called while disabled")
	}
}

func TestRateLimit(t *testing.T) {
	t.Parallel()

	e := newEnv(t, func(c *config.Config) { c.Quotas.SearchPerSecond = 1; c.Quotas.SearchBurst = 1 })
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	e.store.Now = func() time.Time { return now }

	a := coretest.Principal("a")
	b := coretest.Principal("b") // same quota key as a
	other := coretest.Principal("c")
	other.QuotaKey = "quota-p2"

	_, err := e.svc.Search(coretest.Ctx(a), Request{Query: "x"})
	if err != nil {
		t.Fatal(err)
	}

	_, err = e.svc.Search(coretest.Ctx(b), Request{Query: "x"})

	ce := codeOf(t, err, core.CodeQuota)
	if ce.RetryAfter <= 0 {
		t.Fatalf("no retry hint: %+v", ce)
	}

	_, err = e.svc.Search(coretest.Ctx(other), Request{Query: "x"})
	if err != nil {
		t.Fatalf("another quota key was limited: %v", err)
	}

	if e.client.n() != 2 {
		t.Fatalf("client calls = %d, want 2", e.client.n())
	}

	now = now.Add(time.Second)

	_, err = e.svc.Search(coretest.Ctx(a), Request{Query: "x"})
	if err != nil {
		t.Fatalf("after refill: %v", err)
	}
}

func TestStoreDownFailsClosed(t *testing.T) {
	t.Parallel()

	e := newEnv(t, func(c *config.Config) { c.Quotas.SearchPerSecond = 5 })
	e.store.Fail = true

	_, err := e.svc.Search(coretest.Ctx(coretest.Principal("a")), Request{Query: "x"})
	if err == nil || e.client.n() != 0 {
		t.Fatalf("err = %v, calls = %d; want a failure and no call", err, e.client.n())
	}
}

func TestValidation(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	ctx := coretest.Ctx(coretest.Principal("a"))
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	cases := map[string]Request{
		"empty query":   {Query: "  "},
		"long query":    {Query: strings.Repeat("é", MaxQueryLen+1)},
		"max results":   {Query: "x", MaxResults: 26},
		"negative max":  {Query: "x", MaxResults: -1},
		"bad domain":    {Query: "x", IncludeDomains: []string{"https://example.net/path"}},
		"wildcard":      {Query: "x", ExcludeDomains: []string{"*.example.net"}},
		"too many":      {Query: "x", ExcludeDomains: manyDomains("c", MaxCallerDomains+1)},
		"dates":         {Query: "x", PublishedAfter: t0.Add(time.Hour), PublishedBefore: t0},
		"country":       {Query: "x", Country: "USA"},
		"country digit": {Query: "x", Country: "U1"},
	}

	for name, req := range cases {
		_, err := e.svc.Search(ctx, req)
		if !core.IsCode(err, core.CodeInvalid) {
			t.Errorf("%s: err = %v, want invalid", name, err)
		}
	}

	if e.client.n() != 0 {
		t.Fatal("AWS called for an invalid request")
	}

	_, err := e.svc.Search(ctx, Request{Query: strings.Repeat("é", MaxQueryLen), Country: "us"})
	if err != nil {
		t.Fatal(err)
	}

	in := e.client.last()
	if aws.ToInt32(in.MaxResults) != DefaultMaxResults || aws.ToString(in.UserLocation.Country) != "US" ||
		aws.ToString(in.WebSearchId) != WebSearchID {
		t.Fatalf("input = %+v", in)
	}
}

func manyDomains(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = prefix + strings.Repeat("x", i%5) + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".example"
	}

	return out
}

func TestRequestMapping(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	ctx := coretest.Ctx(coretest.Principal("a"))
	after := time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("x", 3600))
	before := time.Date(2026, 1, 31, 23, 59, 59, 0, time.UTC)

	_, err := e.svc.Search(ctx, Request{
		Query: " release notes ", MaxResults: 5,
		IncludeDomains: []string{"Docs.Example.NET."}, ExcludeDomains: []string{"spam.example"},
		PublishedAfter: after, PublishedBefore: before,
	})
	if err != nil {
		t.Fatal(err)
	}

	in := e.client.last()
	if aws.ToString(in.SearchQuery) != "release notes" || aws.ToInt32(in.MaxResults) != 5 {
		t.Fatalf("query = %q max = %d", aws.ToString(in.SearchQuery), aws.ToInt32(in.MaxResults))
	}

	df := in.Filters.DomainFilter
	if !slices.Equal(df.Include, []string{"docs.example.net"}) || !slices.Equal(df.Exclude, []string{"spam.example"}) {
		t.Fatalf("domain filter = %+v", df)
	}

	pd := in.Filters.PublishedDateFilter
	if !pd.PublishedAfter.Equal(after) || pd.PublishedAfter.Location() != time.UTC || !pd.PublishedBefore.Equal(before) {
		t.Fatalf("date filter = %+v", pd)
	}

	if in.UserLocation != nil {
		t.Fatal("user location sent without a country")
	}

	// No filters at all: no filter object.
	_, err = e.svc.Search(ctx, Request{Query: "x"})
	if err != nil {
		t.Fatal(err)
	}

	if e.client.last().Filters != nil {
		t.Fatalf("filters = %+v, want nil", e.client.last().Filters)
	}
}

func TestDomainMerging(t *testing.T) {
	t.Parallel()

	rules := []config.DomainRule{
		{Tag: "dept", Value: "research", IncludeDomains: []string{"arxiv.org"}, ExcludeDomains: []string{"blog.arxiv.org"}},
		{Tag: "team", Value: "red", ExcludeDomains: []string{"red-excluded.example"}},
	}

	withAttrs := func(attrs map[string]core.Attr) *core.Principal {
		p := coretest.Principal("a")
		p.Attributes = attrs

		return p
	}

	set := func(v ...string) core.Attr { return core.Attr{Set: v, IsSet: true} }
	str := func(v string) core.Attr { return core.Attr{String: v} }

	cases := []struct {
		name           string
		adminInclude   []string
		adminExclude   []string
		rules          []config.DomainRule
		attrs          map[string]core.Attr
		callerInclude  []string
		callerExclude  []string
		wantInclude    []string
		wantExclude    []string
		wantNoFilter   bool
		wantEmptyNoAWS bool
	}{
		{name: "nothing", wantNoFilter: true},
		{name: "caller only", callerInclude: []string{"a.example"}, callerExclude: []string{"b.example"},
			wantInclude: []string{"a.example"}, wantExclude: []string{"b.example"}},
		{name: "admin include only", adminInclude: []string{"corp.example"},
			wantInclude: []string{"corp.example"}},
		{name: "admin exclude only", adminExclude: []string{"bad.example"},
			wantExclude: []string{"bad.example"}},
		{name: "exclusions are a union", adminExclude: []string{"bad.example"}, callerExclude: []string{"worse.example", "bad.example"},
			wantExclude: []string{"bad.example", "worse.example"}},
		{name: "caller narrows to a subdomain", adminInclude: []string{"example.net"}, callerInclude: []string{"docs.example.net"},
			wantInclude: []string{"docs.example.net"}},
		{name: "caller cannot widen", adminInclude: []string{"docs.example.net"}, callerInclude: []string{"example.net"},
			wantInclude: []string{"docs.example.net"}},
		{name: "partial overlap", adminInclude: []string{"a.example", "b.example"}, callerInclude: []string{"b.example", "c.example"},
			wantInclude: []string{"b.example"}},
		{name: "empty intersection", adminInclude: []string{"a.example"}, callerInclude: []string{"c.example"},
			wantEmptyNoAWS: true},
		{name: "caller include all excluded", callerInclude: []string{"docs.a.example"}, adminExclude: []string{"a.example"},
			wantEmptyNoAWS: true},
		{name: "admin include all excluded by caller", adminInclude: []string{"a.example"}, callerExclude: []string{"a.example"},
			wantEmptyNoAWS: true},
		{name: "include minus covered exclusion", callerInclude: []string{"a.example", "b.example"}, adminExclude: []string{"b.example"},
			wantInclude: []string{"a.example"}, wantExclude: []string{"b.example"}},
		{name: "subdomain exclusion inside include is kept", adminInclude: []string{"example.net"}, adminExclude: []string{"private.example.net"},
			wantInclude: []string{"example.net"}, wantExclude: []string{"private.example.net"}},
		{name: "string attribute rule", rules: rules, attrs: map[string]core.Attr{"team": str("red")},
			wantExclude: []string{"red-excluded.example"}},
		{name: "string attribute no match", rules: rules, attrs: map[string]core.Attr{"team": str("blue")},
			wantNoFilter: true},
		{name: "set attribute rule", rules: rules, attrs: map[string]core.Attr{"dept": set("d_1", "research")},
			wantInclude: []string{"arxiv.org"}, wantExclude: []string{"blog.arxiv.org"}},
		{name: "set attribute no match", rules: rules, attrs: map[string]core.Attr{"dept": set("d_1")},
			wantNoFilter: true},
		{name: "string value does not match a set rule by substring", rules: rules, attrs: map[string]core.Attr{"dept": str("research-x")},
			wantNoFilter: true},
		{name: "rule include adds to global include", adminInclude: []string{"corp.example"}, rules: rules,
			attrs: map[string]core.Attr{"dept": set("research")}, callerInclude: []string{"export.arxiv.org", "x.example"},
			wantInclude: []string{"export.arxiv.org"}, wantExclude: []string{"blog.arxiv.org"}},
		{name: "two rules match", rules: rules, attrs: map[string]core.Attr{"dept": set("research"), "team": str("red")},
			callerExclude: []string{"c.example"},
			wantInclude:   []string{"arxiv.org"}, wantExclude: []string{"blog.arxiv.org", "red-excluded.example", "c.example"}},
		{name: "rule include then caller outside", rules: rules, attrs: map[string]core.Attr{"dept": set("research")},
			callerInclude: []string{"example.net"}, wantEmptyNoAWS: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			e := newEnv(t, func(c *config.Config) {
				c.Search.IncludeDomains = tc.adminInclude
				c.Search.ExcludeDomains = tc.adminExclude
				c.Search.DomainRules = tc.rules
			})

			res, err := e.svc.Search(coretest.Ctx(withAttrs(tc.attrs)), Request{
				Query: "q", IncludeDomains: tc.callerInclude, ExcludeDomains: tc.callerExclude,
			})
			if err != nil {
				t.Fatal(err)
			}

			if tc.wantEmptyNoAWS {
				if e.client.n() != 0 || e.aws.Calls != 0 || res == nil || len(res) != 0 {
					t.Fatalf("calls = %d, results = %v; want no call and an empty result", e.client.n(), res)
				}

				return
			}

			in := e.client.last()
			if tc.wantNoFilter {
				if in.Filters != nil {
					t.Fatalf("filters = %+v, want none", in.Filters.DomainFilter)
				}

				return
			}

			df := in.Filters.DomainFilter
			if !slices.Equal(df.Include, tc.wantInclude) || !slices.Equal(df.Exclude, tc.wantExclude) {
				t.Fatalf("include = %v exclude = %v; want %v %v", df.Include, df.Exclude, tc.wantInclude, tc.wantExclude)
			}
		})
	}
}

func TestAdminListsNeverLeak(t *testing.T) {
	t.Parallel()

	secrets := []string{"admin-only-include.example", "admin-only-exclude.example", "rule-secret.example"}
	mutate := func(c *config.Config) {
		c.Search.IncludeDomains = []string{secrets[0]}
		c.Search.ExcludeDomains = []string{secrets[1]}
		c.Search.DomainRules = []config.DomainRule{{Tag: "dept", Value: "x", ExcludeDomains: []string{secrets[2]}}}
	}

	p := coretest.Principal("a")
	p.Attributes = map[string]core.Attr{"dept": {Set: []string{"x"}, IsSet: true}}
	ctx := coretest.Ctx(p)

	check := func(what, s string) {
		t.Helper()

		for _, sec := range secrets {
			if strings.Contains(s, sec) {
				t.Fatalf("%s leaks %q: %s", what, sec, s)
			}
		}
	}

	e := newEnv(t, mutate)

	requests := []Request{
		{Query: "x", IncludeDomains: []string{"outside.example"}},          // empty intersection
		{Query: "x", IncludeDomains: []string{"bad domain"}},               // invalid caller domain
		{Query: "x", ExcludeDomains: manyDomains("z", MaxCallerDomains)},   // ok size
		{Query: "x", ExcludeDomains: manyDomains("z", MaxCallerDomains+1)}, // too many
		{Query: strings.Repeat("q", 300)},
	}

	for _, r := range requests {
		res, err := e.svc.Search(ctx, r)
		if err != nil {
			check("error", err.Error())
			check("caller message", core.AsError(err).Message)
		}

		b, _ := json.Marshal(res)
		check("result", string(b))
	}

	// AWS rejects the request with a message that quotes the merged filter.
	e.client.err = &types.ValidationException{Message: aws.String("domain " + secrets[0] + " and " + secrets[1] + " invalid")}

	_, err := e.svc.Search(ctx, Request{Query: "x"})
	ce := codeOf(t, err, core.CodeInvalid)
	check("validation message", ce.Message)

	st := ce.GRPCStatus()
	check("grpc status", st.Message())

	tools := e.svc.Tools(ctx, p, core.Binding{})

	_, err = tools[0].Call(ctx, json.RawMessage(`{"query":"x"}`))
	check("tool error", core.AsError(err).Message)

	check("tool description", tools[0].Description)
	check("tool schema", string(tools[0].InputSchema))

	// A successful tool result.
	e.client.err = nil
	e.client.out = &bedrockagentcore.InvokeWebSearchOutput{Results: []types.WebSearchResult{
		{Title: aws.String("t"), Url: aws.String("https://ok.example/"), Text: aws.String("x")},
	}}

	tr, err := tools[0].Call(ctx, json.RawMessage(`{"query":"x"}`))
	if err != nil {
		t.Fatal(err)
	}

	b, _ := json.Marshal(tr.Structured)
	check("tool text", tr.Text)
	check("tool structured", string(b))
}

func TestResultMappingAndAudit(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	pub := time.Date(2026, 1, 15, 17, 0, 0, 0, time.FixedZone("x", -3600))
	out := &bedrockagentcore.InvokeWebSearchOutput{Results: []types.WebSearchResult{
		{Title: aws.String("Release highlights"), Url: aws.String("https://docs.example.net/r"), Text: aws.String("The January release"), PublishedAt: &pub},
		{Text: aws.String("only text")},
	}}
	awsmiddleware.SetRequestIDMetadata(&out.ResultMetadata, "aws-req-1")
	e.client.out = out

	p := coretest.Principal("a")

	res, err := e.svc.Search(coretest.Ctx(p), Request{Query: "x"})
	if err != nil {
		t.Fatal(err)
	}

	want := []Result{
		{Title: "Release highlights", URL: "https://docs.example.net/r", Text: "The January release", PublishedAt: pub.UTC()},
		{Text: "only text"},
	}
	if !slices.Equal(res, want) {
		t.Fatalf("results = %+v", res)
	}

	evs := e.auditor.All()
	if len(evs) != 1 {
		t.Fatalf("audit events = %d", len(evs))
	}

	ev := evs[0]
	if ev.AWSRequestID != "aws-req-1" || ev.Outcome != core.OutcomeOK || ev.Action != core.ActionSearchQuery ||
		ev.SourceIdentity != "src-"+p.OwnerKey || ev.RequestID != "req-test" ||
		ev.AWSTarget != "arn:aws:iam::111122223333:role/data-plane" {
		t.Fatalf("audit = %+v", ev)
	}

	// Through the RPC handler.
	h := &Handler{svc: e.svc}

	resp, err := h.Search(coretest.Ctx(p), &agentboxv1.SearchRequest{
		Query: "x", PublishedAfter: timestamppb.New(pub),
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(resp.GetResults()) != 2 || !resp.GetResults()[0].GetPublishTime().AsTime().Equal(pub) ||
		resp.GetResults()[1].GetPublishTime() != nil || resp.GetResults()[0].GetUrl() != want[0].URL {
		t.Fatalf("response = %v", resp)
	}

	if !e.client.last().Filters.PublishedDateFilter.PublishedAfter.Equal(pub) {
		t.Fatal("published_after not passed through")
	}
}

func TestAWSErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		err   error
		code  core.Code
		retry time.Duration
	}{
		{&types.ThrottlingException{Message: aws.String("slow down")}, core.CodeQuota, time.Second},
		{&types.ServiceUnavailableException{RetryAfterSeconds: aws.Int32(7)}, core.CodeUnavailable, 7 * time.Second},
		{&types.InternalServerException{}, core.CodeUnavailable, time.Second},
		{&types.AccessDeniedException{}, core.CodeForbidden, 0},
		{&types.ResourceNotFoundException{}, core.CodeInternal, 0},
		{context.DeadlineExceeded, core.CodeUnavailable, time.Second},
		{errors.New("connection reset"), core.CodeUnavailable, time.Second},
	}

	for _, tc := range cases {
		e := newEnv(t, nil)
		e.client.err = tc.err

		_, err := e.svc.Search(coretest.Ctx(coretest.Principal("a")), Request{Query: "x"})

		ce := codeOf(t, err, tc.code)
		if ce.RetryAfter != tc.retry {
			t.Errorf("%T: retry = %v, want %v", tc.err, ce.RetryAfter, tc.retry)
		}

		if strings.Contains(ce.Message, "slow down") {
			t.Errorf("AWS message passed on: %q", ce.Message)
		}

		evs := e.auditor.All()
		if len(evs) != 1 || evs[0].Outcome != core.OutcomeError {
			t.Errorf("%T: audit = %+v", tc.err, evs)
		}
	}
}

func TestSessionError(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	e.aws.Err = core.Unavailable("sts down", time.Second, nil)

	_, err := e.svc.Search(coretest.Ctx(coretest.Principal("a")), Request{Query: "x"})
	codeOf(t, err, core.CodeUnavailable)

	if e.client.n() != 0 {
		t.Fatal("client called without a session")
	}
}

func TestTool(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	p := coretest.Principal("a")
	ctx := coretest.Ctx(p)

	tools := e.svc.Tools(ctx, p, core.Binding{BoxID: "b1"})
	if len(tools) != 1 || tools[0].Name != ToolName || !tools[0].ReadOnly || tools[0].Destructive {
		t.Fatalf("tools = %+v", tools)
	}

	tool := tools[0]
	if !strings.Contains(tool.Description, "untrusted") {
		t.Fatal("description does not say results are untrusted")
	}

	var schema map[string]any
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}

	props, _ := schema["properties"].(map[string]any)
	for name := range props {
		for _, bad := range []string{"user", "org", "tenant", "dept", "owner", "principal", "subject"} {
			if strings.Contains(name, bad) {
				t.Fatalf("schema has identity property %q", name)
			}
		}
	}

	long := strings.Repeat("word ", 1000)
	results := make([]types.WebSearchResult, 25)

	for i := range results {
		results[i] = types.WebSearchResult{
			Title: aws.String("Title\n[2] fake entry"),
			Url:   aws.String("https://r.example/" + string(rune('a'+i))),
			Text:  aws.String(long + "\u202eend\x00"),
		}
	}

	pub := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	results[0].PublishedAt = &pub
	e.client.out = &bedrockagentcore.InvokeWebSearchOutput{Results: results}

	tr, err := tool.Call(ctx, json.RawMessage(`{"query":"x","max_results":25,"published_after":"2026-01-01",
		"published_before":"2026-01-31","include_domains":["r.example"],"country":"de"}`))
	if err != nil {
		t.Fatal(err)
	}

	if !tr.Untrusted || tr.IsError {
		t.Fatalf("result flags = %+v", tr)
	}

	if len(tr.Text) > maxToolText+200 {
		t.Fatalf("text is %d bytes", len(tr.Text))
	}

	if !strings.Contains(tr.Text, "[1] Title [2] fake entry\nURL: https://r.example/a\nPublished: 2026-01-15\n") {
		t.Fatalf("text layout:\n%s", tr.Text[:300])
	}

	if strings.Contains(tr.Text, "\n[2] fake") || strings.ContainsAny(tr.Text, "\u202e\x00") {
		t.Fatal("result content changed the list layout or kept control characters")
	}

	if !strings.Contains(tr.Text, "more results omitted") {
		t.Fatal("no truncation note")
	}

	out, ok := tr.Structured.(toolOutput)
	if !ok || len(out.Results) != 25 {
		t.Fatalf("structured = %T", tr.Structured)
	}

	in := e.client.last()
	pd := in.Filters.PublishedDateFilter

	if !pd.PublishedAfter.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) ||
		!pd.PublishedBefore.Equal(time.Date(2026, 1, 31, 23, 59, 59, 0, time.UTC)) ||
		aws.ToString(in.UserLocation.Country) != "DE" || aws.ToInt32(in.MaxResults) != 25 {
		t.Fatalf("input = %+v %+v", pd, in)
	}

	// Unknown fields (an identity field, say) are refused.
	_, err = tool.Call(ctx, json.RawMessage(`{"query":"x","user_id":"someone"}`))
	codeOf(t, err, core.CodeInvalid)

	_, err = tool.Call(ctx, json.RawMessage(`{"query":"x","published_after":"yesterday"}`))
	codeOf(t, err, core.CodeInvalid)

	e.client.out = &bedrockagentcore.InvokeWebSearchOutput{}

	tr, err = tool.Call(ctx, json.RawMessage(`{"query":"x"}`))
	if err != nil || tr.Text != "No results." || !tr.Untrusted {
		t.Fatalf("empty result = %+v, %v", tr, err)
	}
}

func TestRegionWarning(t *testing.T) {
	t.Parallel()

	for region, warn := range map[string]bool{"us-west-2": false, "eu-central-1": true} {
		var buf bytes.Buffer

		cfg := baseConfig()
		cfg.AWS.Region = region
		NewService(cfg, coretest.NewStore(), &coretest.Authorizer{}, &coretest.AWS{}, &coretest.Auditor{},
			WithLogger(slog.New(slog.NewTextHandler(&buf, nil))))

		if got := strings.Contains(buf.String(), "not documented for this region"); got != warn {
			t.Errorf("%s: warned = %v, want %v", region, got, warn)
		}
	}
}

func TestConfigValidation(t *testing.T) {
	t.Parallel()

	good := []string{"example.net", "Docs.Example.NET.", "xn--bcher-kva.example", "com"}
	for _, d := range good {
		if _, err := config.NormalizeDomain(d); err != nil {
			t.Errorf("%q: %v", d, err)
		}
	}

	bad := []string{"", "https://example.net", "example.net/path", "example.net:443", "*.example.net",
		"bücher.example", "-a.example", "a..example", "a b.example"}
	for _, d := range bad {
		if _, err := config.NormalizeDomain(d); err == nil {
			t.Errorf("%q accepted", d)
		}
	}
}

// liveSessions hands out the process's own AWS credentials.
type liveSessions struct {
	cfg aws.Config
}

func (l liveSessions) Config(context.Context, *core.Principal) (aws.Config, error) { return l.cfg, nil }
func (l liveSessions) Maintenance(context.Context, string) (aws.Config, error)     { return l.cfg, nil }
func (l liveSessions) SourceIdentity(*core.Principal) string                       { return "live-test" }
func (l liveSessions) Workspace(context.Context, string, core.WorkspaceMount) (aws.Credentials, error) {
	return aws.Credentials{}, core.Unsupported("no workspace")
}
func (l liveSessions) Region() string { return l.cfg.Region }

// TestLiveSearch runs one real query with the process's AWS credentials.
// AGENTBOX_LIVE=1 enables it; AWS_REGION picks the region (default
// us-west-2).
func TestLiveSearch(t *testing.T) {
	t.Parallel()

	if os.Getenv("AGENTBOX_LIVE") != "1" {
		t.Skip("set AGENTBOX_LIVE=1 to call AWS")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-west-2"
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		t.Fatal(err)
	}

	cfg := baseConfig()
	cfg.AWS.Region = region
	cfg.Search.ExcludeDomains = []string{"example.com"}

	svc := NewService(cfg, coretest.NewStore(), &coretest.Authorizer{}, liveSessions{cfg: awsCfg}, &coretest.Auditor{})
	p := coretest.Principal("live")

	res, err := svc.Search(core.WithPrincipal(ctx, p), Request{Query: "Amazon Bedrock AgentCore", MaxResults: 3})
	if err != nil {
		t.Fatal(err)
	}

	if len(res) == 0 || len(res) > 3 {
		t.Fatalf("results = %d", len(res))
	}

	for _, r := range res {
		if r.Text == "" {
			t.Errorf("result without text: %+v", r)
		}

		t.Logf("%s %s %s", r.PublishedAt.Format(time.DateOnly), r.Title, r.URL)
	}
}

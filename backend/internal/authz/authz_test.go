package authz_test

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/aws300/agentbox/backend/internal/authz"
	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

const (
	defaultPolicy = "../../configs/policies/default.cedar"
	examplePolicy = "../../configs/policies/examples.cedar.example"
)

// designPolicy is the example of docs/architecture.zh.md §5.6, plus a permit
// for the direct CDP address that the forbid must override.
const designPolicy = `
permit(principal,
       action in [Action::"box:create", Action::"box:stop", Action::"box:exec", Action::"box:files"],
       resource == Environment::"code");

permit(principal,
       action in [Action::"box:create", Action::"box:stop", Action::"box:exec", Action::"box:files"],
       resource == Environment::"media")
when { principal.hasTag("dept") && principal.getTag("dept").contains("d_17") };

@id("direct-permit")
permit(principal, action == Action::"browser:direct", resource == Environment::"browser");

@id("no-direct")
forbid(principal, action == Action::"browser:direct", resource);
`

func engine(t *testing.T, inline string, files ...string) (*authz.Engine, *coretest.Auditor) {
	t.Helper()

	aud := &coretest.Auditor{}

	e, err := authz.New(&config.Config{Policy: config.Policy{Files: files, Inline: inline}}, aud)
	if err != nil {
		t.Fatal(err)
	}

	return e, aud
}

func withDept(p *core.Principal, depts ...string) *core.Principal {
	p.Attributes["dept"] = core.Attr{Set: depts, IsSet: true}

	return p
}

func env(name string) core.Resource { return core.Environment(name, "box-1") }

func TestDesignCases(t *testing.T) {
	t.Parallel()

	e, _ := engine(t, designPolicy)

	cases := []struct {
		name   string
		p      *core.Principal
		action core.Action
		res    core.Resource
		want   bool
	}{
		{"default environment allowed", coretest.Principal("a"), core.ActionBoxCreate, env("code"), true},
		{"department member allowed on media", withDept(coretest.Principal("a"), "d_3", "d_17"),
			core.ActionBoxExec, env("media"), true},
		{"department mismatch denied", withDept(coretest.Principal("a"), "d_3"),
			core.ActionBoxExec, env("media"), false},
		{"missing tag denied", coretest.Principal("a"), core.ActionBoxExec, env("media"), false},
		{"direct CDP forbidden despite a permit", coretest.Principal("a"),
			core.ActionBrowserDirect, env("browser"), false},
		{"missing scope denied though Cedar permits", coretest.Principal("a", core.ScopeBrowserUse),
			core.ActionBoxCreate, env("code"), false},
		{"action outside the permit denied", coretest.Principal("a"), core.ActionBoxShell, env("code"), false},
		{"unknown environment denied", coretest.Principal("a"), core.ActionBoxCreate, env("other"), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := coretest.Ctx(tc.p)

			if got := e.Allowed(ctx, tc.p, tc.action, tc.res); got != tc.want {
				t.Fatalf("Allowed = %v, want %v", got, tc.want)
			}

			err := e.Check(ctx, tc.p, tc.action, tc.res)
			if (err == nil) != tc.want {
				t.Fatalf("Check = %v, want allowed=%v", err, tc.want)
			}

			if err != nil {
				if !core.IsCode(err, core.CodeForbidden) {
					t.Fatalf("Check error = %v, want Forbidden", err)
				}

				if err.Error() != core.Forbidden().Error() {
					t.Fatalf("the error carries detail: %q", err.Error())
				}
			}
		})
	}
}

func TestAuditRecord(t *testing.T) {
	t.Parallel()

	e, aud := engine(t, designPolicy)

	steps := []struct {
		p       *core.Principal
		action  core.Action
		res     core.Resource
		outcome string
		policy  string
		reason  string
	}{
		{coretest.Principal("a"), core.ActionBoxCreate, env("code"), core.OutcomeAllow, "inline#1", ""},
		{coretest.Principal("a"), core.ActionBrowserDirect, env("browser"), core.OutcomeDeny, "no-direct", "forbid"},
		{coretest.Principal("a"), core.ActionBoxExec, env("media"), core.OutcomeDeny,
			authz.PolicyDefaultDeny, "no_matching_permit"},
		{coretest.Principal("a", core.ScopeSearchUse), core.ActionBoxCreate, env("code"), core.OutcomeDeny,
			authz.PolicyScope, "missing_scope"},
		{coretest.Principal("a"), core.Action("box:destroy"), env("code"), core.OutcomeDeny,
			authz.PolicyScope, "unknown_action"},
		{coretest.Principal("a"), core.ActionBoxCreate, core.Resource{Type: core.ResourceToolset, ID: "code"},
			core.OutcomeDeny, authz.PolicyScope, "invalid_resource"},
	}

	for _, s := range steps {
		_ = e.Check(coretest.Ctx(s.p), s.p, s.action, s.res)
	}

	events := aud.All()
	if len(events) != len(steps) {
		t.Fatalf("%d audit events, want %d", len(events), len(steps))
	}

	for i, s := range steps {
		ev := events[i]
		if ev.Outcome != s.outcome || ev.Policy != s.policy || ev.Reason != s.reason {
			t.Errorf("step %d: outcome=%q policy=%q reason=%q, want %q %q %q",
				i, ev.Outcome, ev.Policy, ev.Reason, s.outcome, s.policy, s.reason)
		}

		if ev.RequestID != "req-test" || ev.Principal != s.p || ev.Action != s.action || ev.Resource != s.res ||
			ev.Time.IsZero() {
			t.Errorf("step %d: incomplete event %+v", i, ev)
		}
	}

	// Allowed never records.
	p := coretest.Principal("a")
	e.Allowed(coretest.Ctx(p), p, core.ActionBoxCreate, env("code"))

	if n := len(aud.All()); n != len(steps) {
		t.Fatalf("Allowed wrote an audit event (%d)", n)
	}
}

func TestUnknownActionDenied(t *testing.T) {
	t.Parallel()

	// Even a policy that permits everything does not let an unlisted action through.
	e, _ := engine(t, `permit(principal, action, resource);`)
	p := coretest.Principal("a")

	if e.Allowed(coretest.Ctx(p), p, core.Action("box:destroy"), env("code")) {
		t.Fatal("an action outside the scope table was allowed")
	}

	if _, ok := authz.RequiredScope("box:destroy"); ok {
		t.Fatal("RequiredScope knows an unlisted action")
	}
}

func TestScopeTable(t *testing.T) {
	t.Parallel()

	want := map[core.Action]string{
		core.ActionBoxCreate:       core.ScopeBoxUse,
		core.ActionBoxStop:         core.ScopeBoxUse,
		core.ActionBoxExec:         core.ScopeBoxUse,
		core.ActionBoxFiles:        core.ScopeBoxUse,
		core.ActionBoxShell:        core.ScopeBoxUse,
		core.ActionBoxExport:       core.ScopeBoxUse,
		core.ActionBoxPort:         core.ScopeBoxUse,
		core.ActionBrowserStart:    core.ScopeBrowserUse,
		core.ActionBrowserStop:     core.ScopeBrowserUse,
		core.ActionBrowserProfile:  core.ScopeBrowserUse,
		core.ActionBrowserAutomate: core.ScopeBrowserCDP,
		core.ActionBrowserDirect:   core.ScopeBrowserCDP,
		core.ActionBrowserView:     core.ScopeBrowserView,
		core.ActionBrowserControl:  core.ScopeBrowserView,
		core.ActionSearchQuery:     core.ScopeSearchUse,
		core.ActionToolsetCall:     core.ScopeToolsetUse,
		core.ActionAgentInvoke:     core.ScopeAgentUse,
	}

	e, _ := engine(t, `permit(principal, action, resource);`)

	resources := map[string]core.Resource{
		"box":     env("code"),
		"browser": env("browser"),
		"search":  {Type: core.ResourceSearch, ID: "web"},
		"toolset": {Type: core.ResourceToolset, ID: "t"},
		"agent":   {Type: core.ResourceAgent, ID: "a"},
	}

	for action, scope := range want {
		got, ok := authz.RequiredScope(action)
		if !ok || got != scope {
			t.Errorf("RequiredScope(%s) = %q, %v; want %q", action, got, ok, scope)
		}

		res := resources[strings.SplitN(string(action), ":", 2)[0]]

		p := coretest.Principal("a", scope)
		if !e.Allowed(coretest.Ctx(p), p, action, res) {
			t.Errorf("%s denied with scope %s", action, scope)
		}

		// Scopes match exactly: no prefix, no wildcard, no other scope.
		for _, wrong := range []string{
			strings.SplitN(scope, ":", 2)[0], scope + ":all", strings.SplitN(scope, ":", 2)[0] + ":*", "*",
			string(action),
		} {
			if wrong == scope {
				continue
			}

			p := coretest.Principal("a", wrong)
			if e.Allowed(coretest.Ctx(p), p, action, res) {
				t.Errorf("%s allowed with scope %q", action, wrong)
			}
		}
	}
}

func TestPrincipalAttributes(t *testing.T) {
	t.Parallel()

	e, _ := engine(t, `
@id("workload")
permit(principal, action == Action::"box:create", resource == Environment::"batch")
when { principal.kind == "workload" && principal.issuer == "test" };

@id("tier")
permit(principal, action == Action::"box:create", resource == Environment::"gpu")
when { principal.hasTag("tier") && principal.getTag("tier") == "pro" };

@id("owner")
permit(principal == Principal::"owner-me", action == Action::"box:create", resource == Environment::"mine");

@id("subject")
permit(principal, action == Action::"box:create", resource == Environment::"leak")
when { principal has subject || principal has actor || principal has sub };
`)

	allowed := func(p *core.Principal, envName string) bool {
		return e.Allowed(coretest.Ctx(p), p, core.ActionBoxCreate, env(envName))
	}

	wl := coretest.Principal("w")
	wl.Kind = core.KindWorkload

	if !allowed(wl, "batch") || allowed(coretest.Principal("a"), "batch") {
		t.Error("principal.kind is not what policy sees")
	}

	other := coretest.Principal("w")
	other.Kind, other.IssuerName = core.KindWorkload, "other"

	if allowed(other, "batch") {
		t.Error("principal.issuer is not what policy sees")
	}

	// A string attribute and a set attribute on the same principal.
	pro := withDept(coretest.Principal("a"), "d_1")
	pro.Attributes["tier"] = core.Attr{String: "pro"}

	if !allowed(pro, "gpu") || allowed(withDept(coretest.Principal("a"), "pro"), "gpu") {
		t.Error("a string tag does not compare as a string")
	}

	if !allowed(coretest.Principal("me"), "mine") || allowed(coretest.Principal("you"), "mine") {
		t.Error("the principal id is not the owner key")
	}

	if allowed(coretest.Principal("a"), "leak") {
		t.Error("the principal entity exposes the subject")
	}
}

func TestForbidEvaluationErrorDenies(t *testing.T) {
	t.Parallel()

	e, aud := engine(t, `
permit(principal, action, resource);

@id("contractors")
forbid(principal, action, resource == Environment::"code")
when { principal.getTag("dept").contains("d_contract") };
`)

	// The tag is missing: Cedar would skip the forbid; here it denies.
	p := coretest.Principal("a")
	if err := e.Check(coretest.Ctx(p), p, core.ActionBoxCreate, env("code")); err == nil {
		t.Fatal("a forbid that failed to evaluate let the request through")
	}

	if ev := aud.All()[0]; ev.Policy != "contractors" || ev.Reason != "forbid_evaluation_error" {
		t.Fatalf("audit = %q %q", ev.Policy, ev.Reason)
	}

	// With the tag present the forbid evaluates and does not apply.
	p = withDept(coretest.Principal("a"), "d_1")
	if !e.Allowed(coretest.Ctx(p), p, core.ActionBoxCreate, env("code")) {
		t.Fatal("denied although the forbid does not apply")
	}

	// Another resource: the forbid's scope does not match, so it is not evaluated.
	p = coretest.Principal("a")
	if !e.Allowed(coretest.Ctx(p), p, core.ActionBoxCreate, env("other")) {
		t.Fatal("a forbid for another resource denied")
	}
}

func TestNilAndEmptyPrincipalDenied(t *testing.T) {
	t.Parallel()

	e, aud := engine(t, `permit(principal, action, resource);`)

	if err := e.Check(context.Background(), nil, core.ActionBoxCreate, env("code")); err == nil {
		t.Fatal("a nil principal was allowed")
	}

	p := coretest.Principal("a")
	p.OwnerKey = ""

	if e.Allowed(context.Background(), p, core.ActionBoxCreate, env("code")) {
		t.Fatal("a principal with no owner key was allowed")
	}

	if e.Allowed(context.Background(), coretest.Principal("a"), core.ActionBoxCreate, env("")) {
		t.Fatal("an empty resource id was allowed")
	}

	if len(aud.All()) != 1 {
		t.Fatal("the denial of a nil principal was not recorded")
	}
}

func TestLoadErrors(t *testing.T) {
	t.Parallel()

	bad := map[string]string{
		"syntax":           `permit(principal, action, resource`,
		"unknown action":   `forbid(principal, action == Action::"browser:dirct", resource);`,
		"action in set":    `permit(principal, action in [Action::"box:create", Action::"box:creat"], resource);`,
		"action type":      `permit(principal, action == Act::"box:create", resource);`,
		"resource type":    `permit(principal, action, resource == Enviroment::"code");`,
		"resource is type": `permit(principal, action, resource is Box);`,
		"resource in":      `permit(principal, action, resource in Environment::"code");`,
		"principal type":   `permit(principal == User::"x", action, resource);`,
		"principal in":     `permit(principal in Principal::"group", action, resource);`,
		"duplicate id": `@id("a") permit(principal, action, resource);
		                 @id("a") forbid(principal, action, resource);`,
	}

	for name, text := range bad {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := authz.New(&config.Config{Policy: config.Policy{Inline: text}}, nil)
			if err == nil {
				t.Fatal("the policy was accepted")
			}
		})
	}

	_, err := authz.New(&config.Config{Policy: config.Policy{Files: []string{"testdata/missing.cedar"}}}, nil)
	if err == nil {
		t.Fatal("a missing policy file was accepted")
	}
}

func TestNoPolicyDeniesEverything(t *testing.T) {
	t.Parallel()

	e, _ := engine(t, "")
	p := coretest.Principal("a")

	if e.Allowed(coretest.Ctx(p), p, core.ActionBoxCreate, env("code")) {
		t.Fatal("allowed with no policy")
	}
}

// The shipped default policy loads and does what its comments say.
func TestDefaultPolicy(t *testing.T) {
	t.Parallel()

	e, aud := engine(t, "", defaultPolicy)
	p := coretest.Principal("a")
	search := core.Resource{Type: core.ResourceSearch, ID: "web"}

	allowed := []struct {
		action core.Action
		res    core.Resource
	}{
		{core.ActionBoxCreate, env("code")},
		{core.ActionBoxStop, env("code")},
		{core.ActionBoxExec, env("code")},
		{core.ActionBoxFiles, env("code")},
		{core.ActionBrowserStart, env("browser")},
		{core.ActionBrowserStop, env("browser")},
		{core.ActionBrowserProfile, env("browser")},
		{core.ActionBrowserAutomate, env("browser")},
		{core.ActionBrowserView, env("browser")},
		{core.ActionBrowserControl, env("browser")},
		{core.ActionSearchQuery, search},
	}

	denied := []struct {
		action core.Action
		res    core.Resource
	}{
		{core.ActionBoxShell, env("code")},
		{core.ActionBoxExport, env("code")},
		{core.ActionBoxPort, env("code")},
		{core.ActionBoxCreate, env("media")},
		{core.ActionBoxCreate, env("browser")},
		{core.ActionBrowserStart, env("code")},
		{core.ActionBrowserDirect, env("browser")},
		{core.ActionToolsetCall, core.Resource{Type: core.ResourceToolset, ID: "t"}},
		{core.ActionAgentInvoke, core.Resource{Type: core.ResourceAgent, ID: "a"}},
	}

	for _, c := range allowed {
		if !e.Allowed(coretest.Ctx(p), p, c.action, c.res) {
			t.Errorf("%s on %s::%s denied", c.action, c.res.Type, c.res.ID)
		}
	}

	for _, c := range denied {
		if e.Allowed(coretest.Ctx(p), p, c.action, c.res) {
			t.Errorf("%s on %s::%s allowed", c.action, c.res.Type, c.res.ID)
		}
	}

	// Scope still caps the default policy.
	noScope := coretest.Principal("a", core.ScopeBrowserUse)
	if e.Allowed(coretest.Ctx(noScope), noScope, core.ActionBoxCreate, env("code")) {
		t.Error("box:create allowed without box:use")
	}

	// The policies are named in the audit record.
	_ = e.Check(coretest.Ctx(p), p, core.ActionBoxCreate, env("code"))
	_ = e.Check(coretest.Ctx(p), p, core.ActionBrowserDirect, env("browser"))

	events := aud.All()
	if events[0].Policy != "default-box" || events[1].Policy != "no-direct-cdp" {
		t.Errorf("policy ids = %q, %q", events[0].Policy, events[1].Policy)
	}
}

// The example file is not loaded by default, but what it shows must be valid.
func TestExamplePolicy(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(examplePolicy)
	if err != nil {
		t.Fatal(err)
	}

	e, _ := engine(t, string(raw))

	user := coretest.Principal("u")
	user.Kind = core.KindUser

	workload := coretest.Principal("w")
	workload.Kind = core.KindWorkload

	finance := withDept(coretest.Principal("f"), "d_fin")
	toolset := func(name string) core.Resource { return core.Resource{Type: core.ResourceToolset, ID: name} }
	agent := func(name string) core.Resource { return core.Resource{Type: core.ResourceAgent, ID: name} }

	cases := []struct {
		name   string
		p      *core.Principal
		action core.Action
		res    core.Resource
		want   bool
	}{
		{"media for d_17", withDept(coretest.Principal("a"), "d_17"), core.ActionBoxCreate, env("media"), true},
		{"media for others", withDept(coretest.Principal("a"), "d_1"), core.ActionBoxCreate, env("media"), false},
		{"build shell for sre", withDept(coretest.Principal("a"), "d_sre"), core.ActionBoxShell, env("build"), true},
		{"ports for users", user, core.ActionBoxPort, env("code"), true},
		{"ports for agents", coretest.Principal("a"), core.ActionBoxPort, env("code"), false},
		{"batch for workloads", workload, core.ActionBoxExec, env("batch"), true},
		{"batch for people", user, core.ActionBoxExec, env("batch"), false},
		{"public toolset", workload, core.ActionToolsetCall, toolset("public"), true},
		{"finance toolset for finance", finance, core.ActionToolsetCall, toolset("finance"), true},
		{"finance toolset for others", user, core.ActionToolsetCall, toolset("finance"), false},
		{"researcher for a user", user, core.ActionAgentInvoke, agent("researcher"), true},
		{"researcher for a workload", workload, core.ActionAgentInvoke, agent("researcher"), false},
		{"any agent for d_17", withDept(coretest.Principal("d"), "d_17"), core.ActionAgentInvoke, agent("other"), true},
		{"staging for another issuer", user, core.ActionBoxCreate, env("staging"), false},
	}

	for _, tc := range cases {
		if got := e.Allowed(coretest.Ctx(tc.p), tc.p, tc.action, tc.res); got != tc.want {
			t.Errorf("%s: allowed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestConcurrentUse(t *testing.T) {
	t.Parallel()

	e, aud := engine(t, designPolicy, defaultPolicy)

	const workers, rounds = 16, 200

	var wg sync.WaitGroup

	for w := range workers {
		wg.Add(1)

		go func() {
			defer wg.Done()

			member := withDept(coretest.Principal("m"), "d_17")
			plain := coretest.Principal("p")

			for i := range rounds {
				if (w+i)%2 == 0 {
					if err := e.Check(coretest.Ctx(member), member, core.ActionBoxExec, env("media")); err != nil {
						t.Error("member denied")
					}
				} else if e.Allowed(coretest.Ctx(plain), plain, core.ActionBoxExec, env("media")) {
					t.Error("non-member allowed")
				}

				if err := e.Check(coretest.Ctx(plain), plain, core.ActionBrowserDirect, env("browser")); err == nil {
					t.Error("direct CDP allowed")
				}
			}
		}()
	}

	wg.Wait()

	if len(aud.All()) == 0 {
		t.Fatal("no audit events")
	}
}

func BenchmarkCheck(b *testing.B) {
	e, err := authz.New(&config.Config{Policy: config.Policy{Inline: designPolicy}}, nil)
	if err != nil {
		b.Fatal(err)
	}

	p := withDept(coretest.Principal("m"), "d_3", "d_17")
	ctx := coretest.Ctx(p)

	for b.Loop() {
		if err := e.Check(ctx, p, core.ActionBoxExec, env("media")); err != nil {
			b.Fatal(err)
		}
	}
}

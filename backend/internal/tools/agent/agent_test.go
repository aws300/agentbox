package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/tools/agent"
)

const harnessARN = "arn:aws:bedrock-agentcore:us-west-2:111122223333:harness/Helper-abcdefghij"

// fakeHarness records the requests and answers with fixed events.
type fakeHarness struct {
	mu       sync.Mutex
	requests []agent.HarnessRequest
	events   []agent.HarnessEvent
	err      error

	stops   []agent.HarnessRequest
	stopErr error
}

func (f *fakeHarness) Stop(_ context.Context, req agent.HarnessRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.stops = append(f.stops, req)

	return "aws-req-stop", f.stopErr
}

func (f *fakeHarness) stopped() []agent.HarnessRequest {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]agent.HarnessRequest(nil), f.stops...)
}

func (f *fakeHarness) Invoke(_ context.Context, req agent.HarnessRequest, emit func(agent.HarnessEvent)) (string, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	events, err := f.events, f.err
	f.mu.Unlock()

	for _, ev := range events {
		emit(ev)
	}

	return "aws-req-1", err
}

func (f *fakeHarness) calls() []agent.HarnessRequest {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]agent.HarnessRequest(nil), f.requests...)
}

type fixture struct {
	harness *fakeHarness
	authz   *coretest.Authorizer
	aws     *coretest.AWS
	relay   *coretest.Relay
	store   *coretest.Store
	auditor *coretest.Auditor
	svc     *agent.Service
}

func newFixture(t *testing.T, mutate func(*config.Config)) *fixture {
	t.Helper()

	f := &fixture{
		harness: &fakeHarness{events: []agent.HarnessEvent{
			{Text: "Hel"}, {StopReason: "tool_use"}, {Text: "lo"}, {StopReason: "end_turn"},
		}},
		authz:   &coretest.Authorizer{},
		aws:     &coretest.AWS{},
		relay:   &coretest.Relay{},
		store:   coretest.NewStore(),
		auditor: &coretest.Auditor{},
	}

	cfg := &config.Config{Agents: []config.Agent{
		{Name: "helper", Description: "Helps.", HarnessARN: harnessARN, Audience: "harness-helper"},
		{Name: "ops", Description: "Operates.", HarnessARN: harnessARN + "2", Auth: "iam"},
	}}
	if mutate != nil {
		mutate(cfg)
	}

	f.svc = agent.NewService(cfg, f.authz, f.aws, f.relay, f.store, f.auditor, agent.WithHarness(f.harness))

	return f
}

func TestInvokeStreamsAndBindsTheConversation(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	alice := coretest.Principal("alice")

	var events []agent.Event

	err := f.svc.Invoke(coretest.Ctx(alice), "helper", "hi", "", func(ev agent.Event) { events = append(events, ev) })
	if err != nil {
		t.Fatal(err)
	}

	if len(events) != 4 || events[0].Kind != agent.EventConversation || events[1].Text != "Hel" ||
		events[2].Text != "lo" || events[3].Kind != agent.EventDone || events[3].StopReason != "end_turn" {
		t.Fatalf("events = %+v", events)
	}

	handle := events[0].Conversation

	first := f.harness.calls()[0]
	if first.ARN != harnessARN || first.Message != "hi" || first.AWS != nil {
		t.Fatalf("harness request = %+v", first)
	}

	if first.BearerToken != "relay.harness-helper."+alice.OwnerKey {
		t.Fatalf("bearer = %q, want the relay token for the harness", first.BearerToken)
	}

	if n := len(first.SessionID); n < 33 || n > 100 {
		t.Fatalf("session id of %d characters is outside what the harness accepts", n)
	}

	// Nothing the harness receives is a caller-chosen or raw identifier.
	for _, v := range []string{first.SessionID, first.ActorID} {
		if strings.Contains(v, handle) || strings.Contains(v, alice.OwnerKey) || strings.Contains(v, alice.Subject) {
			t.Fatalf("downstream id %q exposes a handle or an identity", v)
		}
	}

	if f.aws.Calls != 0 {
		t.Fatal("a JWT harness must not use an AWS session")
	}

	hops := f.relay.Hops
	if len(hops) != 1 || hops[0].Audience != "harness-helper" || hops[0].Scopes[0] != "agent:invoke" {
		t.Fatalf("relay hops = %+v", hops)
	}

	// The same handle continues the same session.
	res, err := f.svc.InvokeSync(coretest.Ctx(alice), "helper", "again", handle)
	if err != nil {
		t.Fatal(err)
	}

	if res.Conversation != handle || res.Text != "Hello" || res.StopReason != "end_turn" {
		t.Fatalf("result = %+v", res)
	}

	second := f.harness.calls()[1]
	if second.SessionID != first.SessionID || second.ActorID != first.ActorID {
		t.Fatalf("the conversation did not continue: %+v vs %+v", second, first)
	}

	// A new conversation gets a new session and keeps the actor.
	res, err = f.svc.InvokeSync(coretest.Ctx(alice), "helper", "new", "")
	if err != nil {
		t.Fatal(err)
	}

	third := f.harness.calls()[2]
	if res.Conversation == handle || third.SessionID == first.SessionID || third.ActorID != first.ActorID {
		t.Fatalf("a new conversation reused state: %+v", third)
	}

	evs := f.auditor.All()
	if len(evs) != 3 || evs[0].AWSTarget != "harness-helper" || evs[0].Outcome != core.OutcomeOK ||
		evs[0].AWSRequestID != "aws-req-1" || evs[0].Resource != (core.Resource{Type: core.ResourceAgent, ID: "helper"}) {
		t.Fatalf("audit = %+v", evs)
	}

	for _, ev := range evs {
		if strings.Contains(ev.Reason+ev.AWSTarget+ev.SourceIdentity+ev.AWSRequestID, "relay.") {
			t.Fatal("the audit record holds the relay token")
		}
	}
}

func TestDenyMakesNoDownstreamCall(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	f.authz.Deny = map[core.Action]bool{core.ActionAgentInvoke: true}

	emitted := 0

	err := f.svc.Invoke(coretest.Ctx(coretest.Principal("alice")), "helper", "hi", "", func(agent.Event) { emitted++ })
	if !core.IsCode(err, core.CodeForbidden) {
		t.Fatalf("err = %v, want Forbidden", err)
	}

	if len(f.harness.calls()) != 0 || len(f.relay.Hops) != 0 || f.aws.Calls != 0 || emitted != 0 {
		t.Fatalf("a denied call went on: harness %d, relay %d, aws %d, events %d",
			len(f.harness.calls()), len(f.relay.Hops), f.aws.Calls, emitted)
	}

	err = f.svc.Authorize(coretest.Ctx(coretest.Principal("alice")), "helper")
	if !core.IsCode(err, core.CodeForbidden) {
		t.Fatalf("Authorize = %v, want Forbidden", err)
	}
}

func TestMissingScopeIsForbidden(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	f.authz.Scopes = map[core.Action]string{core.ActionAgentInvoke: core.ScopeAgentUse}

	p := coretest.Principal("alice", core.ScopeBoxUse)

	_, err := f.svc.InvokeSync(coretest.Ctx(p), "helper", "hi", "")
	if !core.IsCode(err, core.CodeForbidden) || len(f.harness.calls()) != 0 {
		t.Fatalf("err = %v, harness calls = %d", err, len(f.harness.calls()))
	}

	if tools := f.svc.Tools(coretest.Ctx(p), p, core.Binding{}); len(tools) != 0 {
		t.Fatalf("tools listed without the scope: %d", len(tools))
	}
}

func TestUnknownAgentAndBadInput(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	ctx := coretest.Ctx(coretest.Principal("alice"))

	_, err := f.svc.InvokeSync(ctx, "nope", "hi", "")
	if !core.IsCode(err, core.CodeNotFound) {
		t.Fatalf("unknown agent: %v", err)
	}

	_, err = f.svc.InvokeSync(ctx, "helper", "  ", "")
	if !core.IsCode(err, core.CodeInvalid) {
		t.Fatalf("empty message: %v", err)
	}

	_, err = f.svc.InvokeSync(ctx, "helper", strings.Repeat("a", agent.MaxMessageBytes+1), "")
	if !core.IsCode(err, core.CodeInvalid) {
		t.Fatalf("large message: %v", err)
	}

	_, err = f.svc.InvokeSync(context.Background(), "helper", "hi", "")
	if !core.IsCode(err, core.CodeUnauthenticated) {
		t.Fatalf("no principal: %v", err)
	}

	if len(f.harness.calls()) != 0 {
		t.Fatal("the harness was called")
	}
}

func TestConversationOfAnotherPrincipalIsNotFound(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	alice, bob := coretest.Principal("alice"), coretest.Principal("bob")

	res, err := f.svc.InvokeSync(coretest.Ctx(alice), "helper", "hi", "")
	if err != nil {
		t.Fatal(err)
	}

	before := len(f.harness.calls())

	cases := map[string]struct {
		p            *core.Principal
		agent        string
		conversation string
	}{
		"another principal": {bob, "helper", res.Conversation},
		"another agent":     {alice, "ops", res.Conversation},
		"unknown handle":    {alice, "helper", strings.Repeat("0", 32)},
		"malformed handle":  {alice, "helper", "../" + res.Conversation},
	}

	for name, tc := range cases {
		_, err = f.svc.InvokeSync(coretest.Ctx(tc.p), tc.agent, "hi", tc.conversation)
		if !core.IsCode(err, core.CodeNotFound) {
			t.Errorf("%s: err = %v, want NotFound", name, err)
		}
	}

	if len(f.harness.calls()) != before {
		t.Fatal("a foreign conversation handle reached the harness")
	}

	// Two principals never share a session or an actor.
	resBob, err := f.svc.InvokeSync(coretest.Ctx(bob), "helper", "hi", "")
	if err != nil {
		t.Fatal(err)
	}

	calls := f.harness.calls()
	a, b := calls[0], calls[len(calls)-1]

	if resBob.Conversation == res.Conversation || a.SessionID == b.SessionID || a.ActorID == b.ActorID {
		t.Fatalf("alice and bob share state: %+v vs %+v", a, b)
	}
}

func TestIAMHarnessUsesTheTaggedSession(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	alice := coretest.Principal("alice")

	_, err := f.svc.InvokeSync(coretest.Ctx(alice), "ops", "hi", "")
	if err != nil {
		t.Fatal(err)
	}

	req := f.harness.calls()[0]
	if req.AWS == nil || req.BearerToken != "" || f.aws.Calls != 1 || len(f.relay.Hops) != 0 {
		t.Fatalf("request = %+v, aws calls %d, relay hops %d", req, f.aws.Calls, len(f.relay.Hops))
	}

	ev := f.auditor.All()[0]
	if ev.SourceIdentity != "src-"+alice.OwnerKey || ev.AWSTarget != "" {
		t.Fatalf("audit = %+v", ev)
	}
}

func TestExpiredPrincipalStartsNothing(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	p := coretest.Principal("alice")
	p.ExpiresAt = time.Now().Add(-time.Second)

	for _, name := range []string{"helper", "ops"} {
		_, err := f.svc.InvokeSync(coretest.Ctx(p), name, "hi", "")
		if !core.IsCode(err, core.CodeUnauthenticated) {
			t.Errorf("%s: err = %v, want Unauthenticated", name, err)
		}
	}

	if len(f.harness.calls()) != 0 {
		t.Fatal("the harness was called for an expired token")
	}
}

func TestRateLimitPerQuotaKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t, func(c *config.Config) { c.Quotas.AgentPerMinute = 6 })
	ctx := coretest.Ctx(coretest.Principal("alice"))

	_, err := f.svc.InvokeSync(ctx, "helper", "hi", "")
	if err != nil {
		t.Fatal(err)
	}

	// The fake store has no burst: the next call inside ten seconds is over.
	_, err = f.svc.InvokeSync(ctx, "helper", "hi", "")
	if !core.IsCode(err, core.CodeQuota) || core.AsError(err).RetryAfter <= 0 {
		t.Fatalf("err = %v, want Quota with a retry hint", err)
	}

	// The quota key is shared by principals of one partition.
	_, err = f.svc.InvokeSync(coretest.Ctx(coretest.Principal("bob")), "helper", "hi", "")
	if !core.IsCode(err, core.CodeQuota) {
		t.Fatalf("err = %v, want Quota for the same quota key", err)
	}

	if len(f.harness.calls()) != 1 {
		t.Fatalf("harness calls = %d, want 1", len(f.harness.calls()))
	}
}

func TestHarnessFailureIsReportedWithoutAWSDetail(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	msg := "User is not authorized to perform InvokeHarness on " + harnessARN
	f.harness.events = []agent.HarnessEvent{{Text: "par"}}
	f.harness.err = &types.AccessDeniedException{Message: &msg}

	var events []agent.Event

	err := f.svc.Invoke(coretest.Ctx(coretest.Principal("alice")), "helper", "hi", "",
		func(ev agent.Event) { events = append(events, ev) })

	if !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("err = %v, want Unavailable", err)
	}

	last := events[len(events)-1]
	if last.Kind != agent.EventDone || last.Error == "" {
		t.Fatalf("last event = %+v", last)
	}

	shown := core.AsError(err).Message + last.Error
	if strings.Contains(shown, "arn:") || strings.Contains(shown, "111122223333") {
		t.Fatalf("the caller sees AWS detail: %q", shown)
	}

	evs := f.auditor.All()
	if len(evs) != 1 || evs[0].Outcome != core.OutcomeError || evs[0].Reason != "aws_access_denied" {
		t.Fatalf("audit = %+v", evs)
	}

	f.harness.err = errors.New("connection reset")

	_, err = f.svc.InvokeSync(coretest.Ctx(coretest.Principal("alice")), "helper", "hi", "")
	if !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("err = %v, want Unavailable", err)
	}
}

func TestListFiltersByPolicy(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	ctx := coretest.Ctx(coretest.Principal("alice"))

	infos, err := f.svc.List(ctx)
	if err != nil || len(infos) != 2 || infos[0].Name != "helper" || infos[1].Name != "ops" {
		t.Fatalf("list = %+v, %v", infos, err)
	}

	f.authz.Deny = map[core.Action]bool{core.ActionAgentInvoke: true}

	infos, err = f.svc.List(ctx)
	if err != nil || len(infos) != 0 {
		t.Fatalf("list under deny = %+v, %v", infos, err)
	}
}

func TestMCPTools(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	p := coretest.Principal("alice")
	ctx := coretest.Ctx(p)

	if tools := f.svc.Tools(ctx, p, core.Binding{BoxID: "box-1"}); len(tools) != 0 {
		t.Fatal("agent tools are listed on an endpoint bound to a box")
	}

	tools := f.svc.Tools(ctx, p, core.Binding{})
	if len(tools) != 3 || tools[0].Name != agent.ToolInvoke || tools[1].Name != agent.ToolList || !tools[1].ReadOnly ||
		tools[2].Name != agent.ToolEnd || tools[2].ReadOnly {
		t.Fatalf("tools = %+v", tools)
	}

	for _, tool := range tools {
		var schema map[string]any

		err := json.Unmarshal(tool.InputSchema, &schema)
		if err != nil {
			t.Fatalf("%s: schema: %v", tool.Name, err)
		}

		// The description is static: no agent name appears in it.
		if strings.Contains(tool.Description, "helper") {
			t.Fatalf("%s: the description lists agents", tool.Name)
		}

		raw := strings.ToLower(string(tool.InputSchema))
		for _, field := range []string{"user", "owner", "tenant", "org"} {
			if strings.Contains(raw, `"`+field) {
				t.Fatalf("%s: the schema has an identity field %q", tool.Name, field)
			}
		}
	}

	res, err := tools[0].Call(ctx, json.RawMessage(`{"agent":"helper","message":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}

	if !res.Untrusted || !strings.HasSuffix(res.Text, "Hello") || !strings.HasPrefix(res.Text, "conversation: ") {
		t.Fatalf("result = %+v", res)
	}

	if strings.Contains(res.Text, "relay.") || strings.Contains(res.Text, harnessARN) {
		t.Fatal("the tool result holds a token or the harness ARN")
	}

	_, err = tools[0].Call(ctx, json.RawMessage(`{"agent":"helper","message":"hi","owner":"bob"}`))
	if !core.IsCode(err, core.CodeInvalid) {
		t.Fatalf("unknown argument: %v", err)
	}

	list, err := tools[1].Call(ctx, nil)
	if err != nil || !strings.Contains(list.Text, "- helper: Helps.") || list.Untrusted {
		t.Fatalf("list = %+v, %v", list, err)
	}

	// A call is decided again even though the tool was listed.
	f.authz.Deny = map[core.Action]bool{core.ActionAgentInvoke: true}

	_, err = tools[0].Call(ctx, json.RawMessage(`{"agent":"helper","message":"hi"}`))
	if !core.IsCode(err, core.CodeForbidden) {
		t.Fatalf("err = %v, want Forbidden", err)
	}

	if tools := f.svc.Tools(ctx, p, core.Binding{}); len(tools) != 0 {
		t.Fatal("tools are listed when no agent is allowed")
	}
}

// blockingHarness holds every invocation until release is closed (or its
// context ends) and counts how many run at once.
type blockingHarness struct {
	started chan struct{}
	release chan struct{}

	mu      sync.Mutex
	running int
	peak    int
	err     error
	stops   int
}

func (b *blockingHarness) Stop(context.Context, agent.HarnessRequest) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.stops++

	return "aws-req-stop", nil
}

func newBlockingHarness() *blockingHarness {
	return &blockingHarness{started: make(chan struct{}, 16), release: make(chan struct{})}
}

func (b *blockingHarness) Invoke(ctx context.Context, _ agent.HarnessRequest, emit func(agent.HarnessEvent)) (string, error) {
	b.mu.Lock()
	b.running++
	b.peak = max(b.peak, b.running)
	err := b.err
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		b.running--
		b.mu.Unlock()
	}()

	b.started <- struct{}{}

	select {
	case <-b.release:
	case <-ctx.Done():
		return "", ctx.Err()
	}

	if err != nil {
		return "", err
	}

	emit(agent.HarnessEvent{Text: "ok", StopReason: "end_turn"})

	return "aws-req-1", nil
}

func (b *blockingHarness) maxRunning() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.peak
}

// leaseStore is a store that can stop renewing leases, as when another
// holder has taken them.
type leaseStore struct {
	*coretest.Store

	lost atomic.Bool
}

func (l *leaseStore) RenewLease(ctx context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if l.lost.Load() {
		return false, nil
	}

	return l.Store.RenewLease(ctx, key, holder, ttl)
}

func newTurnFixture(t *testing.T, h agent.Harness, opts ...agent.Option) (*agent.Service, *leaseStore) {
	t.Helper()

	store := &leaseStore{Store: coretest.NewStore()}
	cfg := &config.Config{Agents: []config.Agent{
		{Name: "helper", HarnessARN: harnessARN, Audience: "harness-helper"},
		{Name: "ops", HarnessARN: harnessARN + "2", Audience: "harness-ops"},
	}}

	svc := agent.NewService(cfg, &coretest.Authorizer{}, &coretest.AWS{}, &coretest.Relay{}, store,
		&coretest.Auditor{}, append([]agent.Option{agent.WithHarness(h)}, opts...)...)

	return svc, store
}

// startConversation runs one whole turn and returns the handle.
func startConversation(t *testing.T, svc *agent.Service, h *blockingHarness, p *core.Principal) string {
	t.Helper()

	done := make(chan struct{})

	var (
		res *agent.Result
		err error
	)

	go func() {
		defer close(done)

		res, err = svc.InvokeSync(coretest.Ctx(p), "helper", "hello", "")
	}()

	<-h.started
	h.release <- struct{}{}
	<-done

	if err != nil {
		t.Fatal(err)
	}

	return res.Conversation
}

func TestConcurrentTurnsOfOneConversationAreRefused(t *testing.T) {
	t.Parallel()

	h := newBlockingHarness()
	svc, _ := newTurnFixture(t, h)
	alice := coretest.Principal("alice")
	handle := startConversation(t, svc, h, alice)

	first := make(chan error, 1)

	go func() {
		_, err := svc.InvokeSync(coretest.Ctx(alice), "helper", "one", handle)
		first <- err
	}()

	<-h.started

	// While the first turn runs, every other turn of the conversation is
	// refused before anything is emitted or sent to the harness.
	for range 3 {
		var events int

		err := svc.Invoke(coretest.Ctx(alice), "helper", "two", handle, func(agent.Event) { events++ })
		if !core.IsCode(err, core.CodeConflict) {
			t.Fatalf("a concurrent turn: err = %v, want Conflict", err)
		}

		if events != 0 {
			t.Fatalf("a refused turn emitted %d events", events)
		}
	}

	// Another conversation of the same principal is not affected, nor is a
	// new one.
	other := make(chan error, 1)

	go func() {
		_, err := svc.InvokeSync(coretest.Ctx(alice), "helper", "new", "")
		other <- err
	}()

	<-h.started
	close(h.release)

	for _, c := range []chan error{first, other} {
		if err := <-c; err != nil {
			t.Fatal(err)
		}
	}

	// The lease went with the turn.
	_, err := svc.InvokeSync(coretest.Ctx(alice), "helper", "three", handle)
	if err != nil {
		t.Fatalf("a turn after the first ended: %v", err)
	}

	if got := h.maxRunning(); got != 2 {
		t.Fatalf("at most %d invocations ran at once, want 2 (two conversations)", got)
	}
}

func TestManyConcurrentTurnsRunOneAtATime(t *testing.T) {
	t.Parallel()

	h := newBlockingHarness()
	svc, _ := newTurnFixture(t, h)
	alice := coretest.Principal("alice")
	handle := startConversation(t, svc, h, alice)

	const n = 8

	errs := make(chan error, n)

	for range n {
		go func() {
			_, err := svc.InvokeSync(coretest.Ctx(alice), "helper", "go", handle)
			errs <- err
		}()
	}

	<-h.started

	// The n-1 others have been refused by the time they report.
	var ok, conflicts int

	for range n - 1 {
		if err := <-errs; core.IsCode(err, core.CodeConflict) {
			conflicts++
		} else {
			t.Fatalf("err = %v, want Conflict", err)
		}
	}

	close(h.release)

	if err := <-errs; err == nil {
		ok++
	}

	if ok != 1 || conflicts != n-1 || h.maxRunning() != 1 {
		t.Fatalf("ok = %d, conflicts = %d, at once = %d; want 1, %d, 1", ok, conflicts, h.maxRunning(), n-1)
	}
}

func TestTheTurnLeaseIsReleasedAfterFailureAndCancel(t *testing.T) {
	t.Parallel()

	h := newBlockingHarness()
	svc, store := newTurnFixture(t, h)
	alice := coretest.Principal("alice")
	handle := startConversation(t, svc, h, alice)

	// A turn the harness fails.
	h.mu.Lock()
	h.err = &types.ThrottlingException{}
	h.mu.Unlock()

	failed := make(chan error, 1)

	go func() {
		_, err := svc.InvokeSync(coretest.Ctx(alice), "helper", "fails", handle)
		failed <- err
	}()

	<-h.started
	h.release <- struct{}{}

	if err := <-failed; !core.IsCode(err, core.CodeQuota) {
		t.Fatalf("err = %v, want the harness failure", err)
	}

	h.mu.Lock()
	h.err = nil
	h.mu.Unlock()

	// A turn whose caller goes away.
	ctx, cancel := context.WithCancel(coretest.Ctx(alice))
	cancelled := make(chan error, 1)

	go func() {
		_, err := svc.InvokeSync(ctx, "helper", "cancelled", handle)
		cancelled <- err
	}()

	<-h.started
	cancel()

	if err := <-cancelled; !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("err = %v, want the cancellation", err)
	}

	// A turn refused after the lease was taken (no relay token).
	store.Fail = true

	_, err := svc.InvokeSync(coretest.Ctx(alice), "helper", "store down", handle)
	if !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("err = %v, want Unavailable while the store is down", err)
	}

	store.Fail = false

	// After each of them the conversation is free at once, not after the TTL.
	done := make(chan error, 1)

	go func() {
		_, err := svc.InvokeSync(coretest.Ctx(alice), "helper", "next", handle)
		done <- err
	}()

	<-h.started
	close(h.release)

	if err := <-done; err != nil {
		t.Fatalf("the turn after a failure and a cancel: %v", err)
	}
}

func TestTheTurnLeaseIsRenewedAndEndsTheTurnWhenLost(t *testing.T) {
	t.Parallel()

	const ttl = 150 * time.Millisecond

	h := newBlockingHarness()
	svc, store := newTurnFixture(t, h, agent.WithTurnLeaseTTL(ttl))
	alice := coretest.Principal("alice")
	handle := startConversation(t, svc, h, alice)

	first := make(chan error, 1)

	go func() {
		_, err := svc.InvokeSync(coretest.Ctx(alice), "helper", "long", handle)
		first <- err
	}()

	<-h.started

	// Well past the TTL the lease is still held: it is being renewed.
	time.Sleep(3 * ttl)

	_, err := svc.InvokeSync(coretest.Ctx(alice), "helper", "second", handle)
	if !core.IsCode(err, core.CodeConflict) {
		t.Fatalf("a turn after three TTLs: err = %v, want Conflict", err)
	}

	// When the lease is lost, the turn is ended rather than left running
	// without it.
	store.lost.Store(true)

	select {
	case err := <-first:
		if !core.IsCode(err, core.CodeUnavailable) {
			t.Fatalf("err = %v, want Unavailable", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the turn kept running after its lease could no longer be renewed")
	}
}

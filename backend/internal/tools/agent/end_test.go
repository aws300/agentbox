package agent_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/tools/agent"
)

// Ending a conversation stops the session it was bound to, with the relay
// token of the harness, and the handle is dead afterwards.
func TestEndStopsTheSessionAndKillsTheHandle(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	alice := coretest.Principal("alice")
	ctx := coretest.Ctx(alice)

	res, err := f.svc.InvokeSync(ctx, "helper", "hi", "")
	if err != nil {
		t.Fatal(err)
	}

	session := f.harness.calls()[0].SessionID

	stopped, err := f.svc.End(ctx, "helper", res.Conversation)
	if err != nil || !stopped {
		t.Fatalf("End = %v, %v; want stopped", stopped, err)
	}

	stops := f.harness.stopped()
	if len(stops) != 1 || stops[0].SessionID != session || stops[0].ARN != harnessARN {
		t.Fatalf("stops = %+v, want the session of the conversation", stops)
	}

	if stops[0].BearerToken == "" || stops[0].AWS != nil || stops[0].Message != "" {
		t.Fatalf("the stop does not carry the relay token only: %+v", stops[0])
	}

	// The handle is gone for good.
	_, err = f.svc.InvokeSync(ctx, "helper", "again", res.Conversation)
	if !core.IsCode(err, core.CodeNotFound) {
		t.Fatalf("invoke after End: %v, want NotFound", err)
	}

	if len(f.harness.calls()) != 1 {
		t.Fatal("an ended conversation reached the harness")
	}

	// A repeated End succeeds and stops nothing twice.
	stopped, err = f.svc.End(ctx, "helper", res.Conversation)
	if err != nil || stopped {
		t.Fatalf("second End = %v, %v; want success without a stop", stopped, err)
	}

	if len(f.harness.stopped()) != 1 {
		t.Fatal("the session was stopped twice")
	}

	var ended bool

	for _, ev := range f.auditor.All() {
		if ev.Reason == "end_conversation" && ev.Outcome == core.OutcomeOK && ev.AWSRequestID == "aws-req-stop" {
			ended = true
		}
	}

	if !ended {
		t.Fatalf("no audit record of the end: %+v", f.auditor.All())
	}
}

// Only the owner of a handle can end it; everything else is NotFound and
// reaches nothing downstream.
func TestEndOfAnotherPrincipalsConversationIsNotFound(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	alice, bob := coretest.Principal("alice"), coretest.Principal("bob")

	res, err := f.svc.InvokeSync(coretest.Ctx(alice), "helper", "hi", "")
	if err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		p            *core.Principal
		agent        string
		conversation string
	}{
		"another principal": {bob, "helper", res.Conversation},
		"another agent":     {alice, "ops", res.Conversation},
		"unknown handle":    {alice, "helper", strings.Repeat("0", 32)},
		"malformed handle":  {alice, "helper", "../" + res.Conversation},
		"empty handle":      {alice, "helper", ""},
	}

	for name, tc := range cases {
		_, err = f.svc.End(coretest.Ctx(tc.p), tc.agent, tc.conversation)
		if !core.IsCode(err, core.CodeNotFound) {
			t.Errorf("%s: err = %v, want NotFound", name, err)
		}
	}

	_, err = f.svc.End(coretest.Ctx(alice), "nobody", res.Conversation)
	if !core.IsCode(err, core.CodeNotFound) {
		t.Errorf("unknown agent: %v", err)
	}

	if len(f.harness.stopped()) != 0 {
		t.Fatal("a foreign handle stopped a session")
	}

	// Alice's conversation is untouched.
	_, err = f.svc.InvokeSync(coretest.Ctx(alice), "helper", "more", res.Conversation)
	if err != nil {
		t.Fatalf("the conversation was damaged: %v", err)
	}

	// A denial stops nothing either.
	f.authz.Deny = map[core.Action]bool{core.ActionAgentInvoke: true}

	_, err = f.svc.End(coretest.Ctx(alice), "helper", res.Conversation)
	if !core.IsCode(err, core.CodeForbidden) || len(f.harness.stopped()) != 0 {
		t.Fatalf("End under deny: %v, stops %d", err, len(f.harness.stopped()))
	}
}

// When the downstream stop fails the conversation is ended all the same.
func TestEndWithoutADownstreamStopStillEndsTheConversation(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	f.harness.stopErr = errors.New("AccessDeniedException: arn:aws:secret")
	ctx := coretest.Ctx(coretest.Principal("alice"))

	res, err := f.svc.InvokeSync(ctx, "helper", "hi", "")
	if err != nil {
		t.Fatal(err)
	}

	stopped, err := f.svc.End(ctx, "helper", res.Conversation)
	if err != nil || stopped {
		t.Fatalf("End = %v, %v; want success, not stopped", stopped, err)
	}

	_, err = f.svc.InvokeSync(ctx, "helper", "again", res.Conversation)
	if !core.IsCode(err, core.CodeNotFound) {
		t.Fatalf("invoke after End: %v, want NotFound", err)
	}

	var failed bool

	for _, ev := range f.auditor.All() {
		if strings.HasPrefix(ev.Reason, "end_conversation: ") && ev.Outcome == core.OutcomeError {
			failed = true
		}

		if strings.Contains(ev.Reason, "arn:aws") {
			t.Fatalf("the audit record quotes AWS: %q", ev.Reason)
		}
	}

	if !failed {
		t.Fatal("the failed stop was not audited")
	}
}

// An IAM harness is stopped with the principal's role session.
func TestEndOfAnIAMHarnessUsesTheTaggedSession(t *testing.T) {
	t.Parallel()

	f := newFixture(t, func(cfg *config.Config) { cfg.Agents[0].Auth = config.AuthIAM })
	ctx := coretest.Ctx(coretest.Principal("alice"))

	res, err := f.svc.InvokeSync(ctx, "helper", "hi", "")
	if err != nil {
		t.Fatal(err)
	}

	stopped, err := f.svc.End(ctx, "helper", res.Conversation)
	if err != nil || !stopped {
		t.Fatalf("End = %v, %v", stopped, err)
	}

	stop := f.harness.stopped()[0]
	if stop.AWS == nil || stop.BearerToken != "" {
		t.Fatalf("stop = %+v, want the role session and no token", stop)
	}
}

// Ending a conversation cancels the turn running on it, and stops the
// session only after that turn is over.
func TestEndCancelsTheRunningTurn(t *testing.T) {
	t.Parallel()

	h := newBlockingHarness()
	svc, _ := newTurnFixture(t, h)
	alice := coretest.Principal("alice")
	handle := startConversation(t, svc, h, alice)

	turn := make(chan error, 1)

	go func() {
		_, err := svc.InvokeSync(coretest.Ctx(alice), "helper", "long", handle)
		turn <- err
	}()

	<-h.started

	stopped, err := svc.End(coretest.Ctx(alice), "helper", handle)
	if err != nil || !stopped {
		t.Fatalf("End = %v, %v", stopped, err)
	}

	select {
	case err = <-turn:
		if !core.IsCode(err, core.CodeUnsupported) {
			t.Fatalf("the cancelled turn: %v, want Unsupported (ended)", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the running turn was not cancelled")
	}

	h.mu.Lock()
	stops, running := h.stops, h.running
	h.mu.Unlock()

	if stops != 1 || running != 0 {
		t.Fatalf("stops = %d with %d turns running", stops, running)
	}
}

// A turn running on another replica learns of the end at its next renewal.
func TestEndThroughAnotherReplicaEndsTheTurn(t *testing.T) {
	t.Parallel()

	h := newBlockingHarness()
	// Two services on one store are two replicas.
	a, store := newTurnFixture(t, h, agent.WithTurnLeaseTTL(150*time.Millisecond))
	cfg := &config.Config{Agents: []config.Agent{{Name: "helper", HarnessARN: harnessARN, Audience: "harness-helper"}}}
	b := agent.NewService(cfg, &coretest.Authorizer{}, &coretest.AWS{}, &coretest.Relay{}, store,
		&coretest.Auditor{}, agent.WithHarness(h), agent.WithEndWait(2*time.Second))

	alice := coretest.Principal("alice")
	handle := startConversation(t, a, h, alice)

	turn := make(chan error, 1)

	go func() {
		_, err := a.InvokeSync(coretest.Ctx(alice), "helper", "long", handle)
		turn <- err
	}()

	<-h.started

	_, err := b.End(coretest.Ctx(alice), "helper", handle)
	if err != nil {
		t.Fatal(err)
	}

	select {
	case err = <-turn:
		if !core.IsCode(err, core.CodeUnsupported) {
			t.Fatalf("the turn on the other replica: %v, want Unsupported (ended)", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the turn on the other replica was not ended")
	}
}

func TestEndTool(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	p := coretest.Principal("alice")
	ctx := coretest.Ctx(p)

	res, err := f.svc.InvokeSync(ctx, "helper", "hi", "")
	if err != nil {
		t.Fatal(err)
	}

	var end core.Tool

	for _, tool := range f.svc.Tools(ctx, p, core.Binding{}) {
		if tool.Name == agent.ToolEnd {
			end = tool
		}
	}

	if end.Call == nil || end.ReadOnly || !end.Destructive {
		t.Fatalf("agent_end = %+v", end)
	}

	args, _ := json.Marshal(map[string]string{"agent": "helper", "conversation": res.Conversation})

	out, err := end.Call(ctx, args)
	if err != nil || out.IsError || out.Untrusted || !strings.Contains(out.Text, "ended") {
		t.Fatalf("agent_end = %+v, %v", out, err)
	}

	if strings.Contains(out.Text, f.harness.stopped()[0].SessionID) || strings.Contains(out.Text, harnessARN) {
		t.Fatal("the tool result names the session or the harness")
	}

	_, err = end.Call(ctx, json.RawMessage(`{"agent":"helper"}`))
	if !core.IsCode(err, core.CodeInvalid) {
		t.Fatalf("missing conversation: %v", err)
	}

	_, err = end.Call(ctx, json.RawMessage(`{"agent":"helper","conversation":"x","owner":"bob"}`))
	if !core.IsCode(err, core.CodeInvalid) {
		t.Fatalf("unknown argument: %v", err)
	}

	_, err = end.Call(ctx, json.RawMessage(`{"agent":"helper","conversation":"`+strings.Repeat("0", 32)+`"}`))
	if !core.IsCode(err, core.CodeNotFound) {
		t.Fatalf("unknown handle: %v", err)
	}
}

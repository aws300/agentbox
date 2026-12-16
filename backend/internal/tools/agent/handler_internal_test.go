package agent

import (
	"errors"
	"testing"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
)

func newHandler(h Harness, authz *coretest.Authorizer) *GRPCHandler {
	cfg := &config.Config{Agents: []config.Agent{{Name: "helper", HarnessARN: testARN, Audience: "harness-helper"}}}

	return &GRPCHandler{svc: NewService(cfg, authz, &coretest.AWS{}, &coretest.Relay{}, coretest.NewStore(),
		&coretest.Auditor{}, WithHarness(h))}
}

func TestGRPCInvokeStreamsEvents(t *testing.T) {
	t.Parallel()

	h := newHandler(stubHarness{events: []HarnessEvent{{Text: "Hello"}, {StopReason: "end_turn"}}}, &coretest.Authorizer{})

	var got []*agentboxv1.InvokeAgentResponse

	err := h.invoke(coretest.Ctx(coretest.Principal("alice")),
		&agentboxv1.InvokeAgentRequest{Name: "helper", Message: "hi"},
		func(m *agentboxv1.InvokeAgentResponse) error {
			got = append(got, m)

			return nil
		})
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != 3 || got[0].GetConversation() == "" || got[1].GetText() != "Hello" ||
		got[2].GetDone().GetStopReason() != "end_turn" || got[2].GetDone().GetError() != "" {
		t.Fatalf("stream = %v", got)
	}

	list, err := h.ListAgents(coretest.Ctx(coretest.Principal("alice")), &agentboxv1.ListAgentsRequest{})
	if err != nil || len(list.GetAgents()) != 1 || list.GetAgents()[0].GetName() != "helper" {
		t.Fatalf("list = %v, %v", list, err)
	}
}

// A refusal ends the call with its status and no event; a failure after the
// harness was reached is reported in the done event.
func TestGRPCInvokeErrors(t *testing.T) {
	t.Parallel()

	denied := newHandler(stubHarness{}, &coretest.Authorizer{Deny: map[core.Action]bool{core.ActionAgentInvoke: true}})
	sent := 0

	err := denied.invoke(coretest.Ctx(coretest.Principal("alice")),
		&agentboxv1.InvokeAgentRequest{Name: "helper", Message: "hi"},
		func(*agentboxv1.InvokeAgentResponse) error {
			sent++

			return nil
		})
	if !core.IsCode(err, core.CodeForbidden) || sent != 0 {
		t.Fatalf("err = %v, sent = %d", err, sent)
	}

	failing := newHandler(stubHarness{err: errors.New("boom")}, &coretest.Authorizer{})

	var last *agentboxv1.InvokeAgentResponse

	err = failing.invoke(coretest.Ctx(coretest.Principal("alice")),
		&agentboxv1.InvokeAgentRequest{Name: "helper", Message: "hi"},
		func(m *agentboxv1.InvokeAgentResponse) error {
			last = m

			return nil
		})
	if err != nil || last.GetDone().GetError() == "" {
		t.Fatalf("err = %v, last = %v", err, last)
	}

	// A client that is gone ends the call with the send error.
	gone := errors.New("client gone")

	err = newHandler(stubHarness{events: []HarnessEvent{{Text: "x"}}}, &coretest.Authorizer{}).invoke(
		coretest.Ctx(coretest.Principal("alice")),
		&agentboxv1.InvokeAgentRequest{Name: "helper", Message: "hi"},
		func(*agentboxv1.InvokeAgentResponse) error { return gone })
	if !errors.Is(err, gone) {
		t.Fatalf("err = %v, want the send error", err)
	}
}

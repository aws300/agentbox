package box

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
)

func wantStatus(t *testing.T, err error, code codes.Code) *status.Status {
	t.Helper()

	st, ok := status.FromError(err)
	if !ok || st.Code() != code {
		t.Fatalf("error = %v, want status %s", err, code)
	}

	return st
}

func TestHandlerBoxLifecycle(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	h := NewHandler(f.svc, NewTickets(f.cfg, f.store, f.authz))
	ctx := f.ctx("a")

	created, err := h.CreateBox(ctx, &agentboxv1.CreateBoxRequest{
		Environment: "code", Name: "n1", IdleTimeout: durationpb.New(5 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	b := created.GetBox()
	if len(b.GetBoxId()) != 32 || b.GetName() != "n1" || b.GetEnvironment() != "code" ||
		b.GetState() != agentboxv1.BoxState_BOX_STATE_READY || b.GetIdleTimeout().AsDuration() != 5*time.Minute ||
		b.GetExpireTime().AsTime().Sub(b.GetCreateTime().AsTime()) != time.Hour ||
		!b.GetCapabilities().GetExecuteCode() || b.GetCapabilities().GetShell() {
		t.Fatalf("box = %v", b)
	}

	got, err := h.GetBox(ctx, &agentboxv1.GetBoxRequest{BoxId: b.GetBoxId()})
	if err != nil || got.GetBox().GetBoxId() != b.GetBoxId() {
		t.Fatalf("GetBox = %v, %v", got, err)
	}

	list, err := h.ListBoxes(ctx, &agentboxv1.ListBoxesRequest{})
	if err != nil || len(list.GetBoxes()) != 1 {
		t.Fatalf("ListBoxes = %v, %v", list, err)
	}

	// Error mapping (docs/architecture.zh.md §7.4).
	_, err = h.CreateBox(ctx, &agentboxv1.CreateBoxRequest{Environment: "tools", Name: "n1"})
	wantStatus(t, err, codes.AlreadyExists)

	_, err = h.GetBox(f.ctx("b"), &agentboxv1.GetBoxRequest{BoxId: b.GetBoxId()})
	wantStatus(t, err, codes.NotFound)

	_, err = h.GetBox(context.Background(), &agentboxv1.GetBoxRequest{BoxId: b.GetBoxId()})
	wantStatus(t, err, codes.Unauthenticated)

	_, err = h.StopBox(coretest.Ctx(f.principal("a", core.ScopeSearchUse)), &agentboxv1.StopBoxRequest{BoxId: b.GetBoxId()})
	wantStatus(t, err, codes.PermissionDenied)

	f.cfg.Quotas.MaxBoxes = 1
	_, err = h.CreateBox(ctx, &agentboxv1.CreateBoxRequest{Environment: "code"})
	st := wantStatus(t, err, codes.ResourceExhausted)

	var retry bool

	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.RetryInfo); ok {
			retry = info.GetRetryDelay().AsDuration() > 0
		}
	}

	if !retry {
		t.Fatalf("no RetryInfo on %v", st)
	}

	// Files.
	_, err = h.WriteFiles(ctx, &agentboxv1.WriteFilesRequest{BoxId: b.GetBoxId(), Files: []*agentboxv1.File{
		{Path: "a.txt", Content: &agentboxv1.File_Text{Text: "hi"}},
	}})
	if err != nil {
		t.Fatal(err)
	}

	_, err = h.WriteFiles(ctx, &agentboxv1.WriteFilesRequest{BoxId: b.GetBoxId(), Files: []*agentboxv1.File{
		{Path: "a.bin", Content: &agentboxv1.File_Data{Data: []byte{1}}},
	}})
	wantStatus(t, err, codes.FailedPrecondition)

	read, err := h.ReadFiles(ctx, &agentboxv1.ReadFilesRequest{BoxId: b.GetBoxId(), Paths: []string{"a.txt"}})
	if err != nil || read.GetFiles()[0].GetText() != "content of a.txt" {
		t.Fatalf("ReadFiles = %v, %v", read, err)
	}

	ls, err := h.ListFiles(ctx, &agentboxv1.ListFilesRequest{BoxId: b.GetBoxId()})
	if err != nil || len(ls.GetFiles()) != 2 || !ls.GetFiles()[0].GetDirectory() || ls.GetFiles()[1].GetSize() != 3 {
		t.Fatalf("ListFiles = %v, %v", ls, err)
	}

	_, err = h.RemoveFiles(ctx, &agentboxv1.RemoveFilesRequest{BoxId: b.GetBoxId(), Paths: []string{"a.txt"}})
	if err != nil {
		t.Fatal(err)
	}

	// Executions stream their events and end with exit.
	var events []*agentboxv1.ExecEvent

	err = h.executeCommand(ctx, &agentboxv1.ExecuteCommandRequest{BoxId: b.GetBoxId(), Command: "make"},
		func(r *agentboxv1.ExecuteCommandResponse) error {
			events = append(events, r.GetEvent())

			return nil
		})
	if err != nil || len(events) != 3 || events[0].GetStdout() != "$ make\n" || events[1].GetStderr() != "warn\n" ||
		events[2].GetExit().GetExitCode() != 3 {
		t.Fatalf("ExecuteCommand: %v, %v", err, events)
	}

	events = nil

	err = h.executeCode(ctx, &agentboxv1.ExecuteCodeRequest{
		BoxId: b.GetBoxId(), Language: agentboxv1.Language_LANGUAGE_TYPESCRIPT, Code: "1",
	}, func(r *agentboxv1.ExecuteCodeResponse) error {
		events = append(events, r.GetEvent())

		return nil
	})
	if err != nil || len(events) != 2 || events[0].GetStdout() != "ran typescript\n" || events[1].GetExit() == nil {
		t.Fatalf("ExecuteCode: %v, %v", err, events)
	}

	err = h.executeCode(ctx, &agentboxv1.ExecuteCodeRequest{BoxId: b.GetBoxId(), Code: "1"}, nil)
	wantStatus(t, err, codes.InvalidArgument)

	stopped, err := h.StopBox(ctx, &agentboxv1.StopBoxRequest{BoxId: b.GetBoxId()})
	if err != nil || stopped.GetBox().GetState() != agentboxv1.BoxState_BOX_STATE_STOPPED {
		t.Fatalf("StopBox = %v, %v", stopped, err)
	}

	err = h.executeCommand(ctx, &agentboxv1.ExecuteCommandRequest{BoxId: b.GetBoxId(), Command: "ls"}, nil)
	wantStatus(t, err, codes.FailedPrecondition)
}

func TestHandlerUnknownResultIsUnavailable(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	h := NewHandler(f.svc, nil)
	f.be.afterStart = func(int) error { return core.Unavailable("lost response", 0, nil) }

	_, err := h.CreateBox(f.ctx("a"), &agentboxv1.CreateBoxRequest{Environment: "code", Name: "n1"})
	st := wantStatus(t, err, codes.Unavailable)

	if len(st.Details()) != 1 {
		t.Fatalf("details = %v", st.Details())
	}

	_, err = h.CreateBoxTicket(f.ctx("a"), &agentboxv1.CreateBoxTicketRequest{})
	wantStatus(t, err, codes.Unimplemented)
}

func TestTickets(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	h := NewHandler(f.svc, NewTickets(f.cfg, f.store, f.authz))
	ctx := f.ctx("a")
	code := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	rt := mustCreate(t, f, "a", CreateRequest{Environment: "tools"})

	shell := &agentboxv1.CreateBoxTicketRequest{
		BoxId: rt.ID, Purpose: agentboxv1.BoxTicketPurpose_BOX_TICKET_PURPOSE_SHELL,
	}

	res, err := h.CreateBoxTicket(ctx, shell)
	if err != nil {
		t.Fatal(err)
	}

	u, err := url.Parse(res.GetUrl())
	if err != nil || u.Scheme != "wss" || u.Host != "agentbox.example.com" || u.Path != "/v1/boxes/"+rt.ID+"/shell" {
		t.Fatalf("shell url = %q, %v", res.GetUrl(), err)
	}

	ticket := u.Query().Get(TicketParam)
	if ttl := time.Until(res.GetExpireTime().AsTime()); len(ticket) != 64 || ttl <= 0 || ttl > maxTicketTTL {
		t.Fatalf("ticket length = %d, ttl = %s", len(ticket), ttl)
	}

	// The store holds a digest, never the ticket.
	_, err = f.store.PeekOnce(context.Background(), ticket)
	wantCode(t, err, core.CodeNotFound)

	// Of concurrent redemptions exactly one succeeds.
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		wins []*TicketBinding
	)

	for range 8 {
		wg.Go(func() {
			b, rerr := RedeemTicket(context.Background(), f.store, ticket, TicketShell)
			if rerr == nil {
				mu.Lock()
				wins = append(wins, b)
				mu.Unlock()
			} else if !core.IsCode(rerr, core.CodeUnauthenticated) {
				t.Errorf("RedeemTicket: %v", rerr)
			}
		})
	}

	wg.Wait()

	if len(wins) != 1 {
		t.Fatalf("%d redemptions succeeded", len(wins))
	}

	// The binding re-creates the caller, with which the proxy authorizes.
	b := wins[0]
	p := b.Principal()

	if b.BoxID != rt.ID || b.OwnerKey != "owner-a" || b.Purpose != TicketShell || b.Port != 0 ||
		p.OwnerKey != "owner-a" || !p.HasScope(core.ScopeBoxUse) || p.AWSTags["Project"] != "p1" ||
		!p.ExpiresAt.Equal(f.principal("a").ExpiresAt) {
		t.Fatalf("binding = %+v", b)
	}

	conn, err := f.svc.Shell(core.WithPrincipal(context.Background(), p), b.BoxID, TermSize{})
	if err != nil || conn == nil {
		t.Fatalf("Shell as the ticket's principal: %v", err)
	}

	// A port ticket: sandbox domain address, bound to the port, not usable
	// for another purpose.
	res, err = h.CreateBoxTicket(ctx, &agentboxv1.CreateBoxTicketRequest{
		BoxId: rt.ID, Purpose: agentboxv1.BoxTicketPurpose_BOX_TICKET_PURPOSE_PORT, Port: 8080,
	})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(res.GetUrl(), "https://8080-"+rt.ID+".sandbox.example.net/?ticket=") {
		t.Fatalf("port url = %q", res.GetUrl())
	}

	portTicket := res.GetUrl()[strings.Index(res.GetUrl(), "=")+1:]

	_, err = RedeemTicket(context.Background(), f.store, portTicket, TicketShell)
	wantCode(t, err, core.CodeUnauthenticated)

	_, err = RedeemTicket(context.Background(), f.store, portTicket, TicketPort)
	wantCode(t, err, core.CodeUnauthenticated) // consumed by the wrong use

	// Refusals.
	_, err = h.CreateBoxTicket(ctx, &agentboxv1.CreateBoxTicketRequest{
		BoxId: rt.ID, Purpose: agentboxv1.BoxTicketPurpose_BOX_TICKET_PURPOSE_PORT, Port: 9000,
	})
	wantStatus(t, err, codes.NotFound)

	shell.BoxId = code.ID
	_, err = h.CreateBoxTicket(ctx, shell)
	wantStatus(t, err, codes.FailedPrecondition)

	shell.BoxId = rt.ID
	_, err = h.CreateBoxTicket(f.ctx("b"), shell)
	wantStatus(t, err, codes.NotFound)

	f.authz.Deny = map[core.Action]bool{core.ActionBoxShell: true}
	_, err = h.CreateBoxTicket(ctx, shell)
	wantStatus(t, err, codes.PermissionDenied)

	f.authz.Deny = nil

	// A ticket never outlives the access token it was issued for.
	short := f.principal("a")
	short.ExpiresAt = time.Now().Add(5 * time.Second)

	res, err = h.CreateBoxTicket(coretest.Ctx(short), shell)
	if err != nil || time.Until(res.GetExpireTime().AsTime()) > 5*time.Second {
		t.Fatalf("ticket outlives the token: %v, %v", res.GetExpireTime().AsTime(), err)
	}

	_, err = RedeemTicket(context.Background(), f.store, "", TicketShell)
	wantCode(t, err, core.CodeUnauthenticated)
}

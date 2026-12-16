package browser

import (
	"strings"
	"testing"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
)

func TestRPCHandlers(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	h := &Handler{svc: f.svc}
	view := ViewServer(f.svc)
	bot, alice := coretest.Ctx(agent("alice")), coretest.Ctx(person("alice"))

	started, err := h.StartBrowser(bot, &agentboxv1.StartBrowserRequest{Name: "n"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	b := started.GetBrowser()
	if b.GetState() != agentboxv1.BrowserState_BROWSER_STATE_READY ||
		b.GetControl() != agentboxv1.BrowserControl_BROWSER_CONTROL_AGENT || b.GetEnvironment() != "browser" ||
		b.GetName() != "n" || len(b.GetBrowserId()) != 32 {
		t.Fatalf("browser: %v", b)
	}

	list, err := h.ListBrowsers(bot, &agentboxv1.ListBrowsersRequest{})
	if err != nil || len(list.GetBrowsers()) != 1 {
		t.Fatalf("list: %v, %v", err, list)
	}

	conn, err := h.ConnectBrowser(bot, &agentboxv1.ConnectBrowserRequest{BrowserId: b.GetBrowserId()})
	if err != nil || strings.Contains(conn.GetCdpUrl(), "?") {
		t.Fatalf("connect: %v, %v", err, conn)
	}

	ticket, err := h.CreateBrowserTicket(bot, &agentboxv1.CreateBrowserTicketRequest{BrowserId: b.GetBrowserId()})
	if err != nil || !strings.HasPrefix(ticket.GetCdpUrl(), conn.GetCdpUrl()+"?ticket=") {
		t.Fatalf("ticket: %v", err)
	}

	req, err := h.RequestLiveView(bot, &agentboxv1.RequestLiveViewRequest{BrowserId: b.GetBrowserId()})
	if err != nil {
		t.Fatalf("request live view: %v", err)
	}

	ref := strings.TrimPrefix(req.GetViewPageUrl(), testView+"/view/")

	info, err := view.GetLiveViewRequest(alice, &agentboxv1.GetLiveViewRequestRequest{Ref: ref})
	if err != nil || info.GetBrowserName() != "n" {
		t.Fatalf("peek: %v, %v", err, info)
	}

	lv, err := view.RedeemLiveView(alice, &agentboxv1.RedeemLiveViewRequest{Ref: ref})
	if err != nil || lv.GetViewportWidth() != 1456 || !strings.Contains(lv.GetLiveViewUrl(), "X-Amz-Signature=") {
		t.Fatalf("redeem: %v", err)
	}

	ctl, err := view.SetBrowserControl(alice, &agentboxv1.SetBrowserControlRequest{
		ControlHandle: lv.GetControlHandle(), Control: agentboxv1.ViewControl_VIEW_CONTROL_HUMAN,
	})
	if err != nil || ctl.GetControl() != agentboxv1.ViewControl_VIEW_CONTROL_HUMAN {
		t.Fatalf("take over: %v, %v", err, ctl)
	}

	got, err := h.GetBrowser(bot, &agentboxv1.GetBrowserRequest{BrowserId: b.GetBrowserId()})
	if err != nil || got.GetBrowser().GetControl() != agentboxv1.BrowserControl_BROWSER_CONTROL_HUMAN {
		t.Fatalf("get: %v, %v", err, got)
	}

	_, err = view.SetBrowserControl(alice, &agentboxv1.SetBrowserControlRequest{ControlHandle: lv.GetControlHandle()})
	wantCode(t, err, core.CodeInvalid)

	stopped, err := h.StopBrowser(bot, &agentboxv1.StopBrowserRequest{BrowserId: b.GetBrowserId()})
	if err != nil || stopped.GetBrowser().GetState() != agentboxv1.BrowserState_BROWSER_STATE_STOPPED {
		t.Fatalf("stop: %v, %v", err, stopped)
	}

	// Without a principal every RPC is unauthenticated.
	_, err = h.ListBrowsers(t.Context(), &agentboxv1.ListBrowsersRequest{})
	wantCode(t, err, core.CodeUnauthenticated)
}

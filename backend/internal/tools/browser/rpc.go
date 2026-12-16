package browser

import (
	"context"

	"github.com/ti/common-go/grpcmux"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/aws300/agentbox/backend/internal/core"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
	"github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1/agentboxv1connect"
)

// Handler is the transport of agentbox.v1.BrowserService. It converts
// between protobuf and the Service's types; everything else is the
// Service's. Errors are *core.Error, which carry their own gRPC status.
type Handler struct {
	agentboxv1.UnimplementedBrowserServiceServer

	svc *Service
}

var (
	_ agentboxv1.BrowserServiceServer         = (*Handler)(nil)
	_ agentboxv1connect.BrowserServiceHandler = (*Handler)(nil)
)

// Register serves BrowserService on the public server gs over native gRPC
// and over Connect, gRPC-Web and REST on the HTTP port. The token middleware
// that puts the principal in the context is applied by the caller.
//
// ViewService is deliberately not registered here: see ViewServer.
func Register(gs *grpcmux.Server, svc *Service) {
	h := &Handler{svc: svc}
	agentboxv1.RegisterBrowserServiceServer(gs, h)
	agentboxv1connect.RegisterBrowserServiceHandler(gs.ConnectServer(), h)
}

// StartBrowser implements BrowserService.
func (h *Handler) StartBrowser(
	ctx context.Context, req *agentboxv1.StartBrowserRequest,
) (*agentboxv1.StartBrowserResponse, error) {
	b, err := h.svc.Start(ctx, StartRequest{
		Environment: req.GetEnvironment(),
		Name:        req.GetName(),
		Profile:     req.GetProfile(),
	})
	if err != nil {
		return nil, err
	}

	return &agentboxv1.StartBrowserResponse{Browser: toProto(b)}, nil
}

// GetBrowser implements BrowserService.
func (h *Handler) GetBrowser(
	ctx context.Context, req *agentboxv1.GetBrowserRequest,
) (*agentboxv1.GetBrowserResponse, error) {
	b, err := h.svc.Get(ctx, req.GetBrowserId())
	if err != nil {
		return nil, err
	}

	return &agentboxv1.GetBrowserResponse{Browser: toProto(b)}, nil
}

// ListBrowsers implements BrowserService.
func (h *Handler) ListBrowsers(
	ctx context.Context, _ *agentboxv1.ListBrowsersRequest,
) (*agentboxv1.ListBrowsersResponse, error) {
	list, err := h.svc.List(ctx)
	if err != nil {
		return nil, err
	}

	resp := &agentboxv1.ListBrowsersResponse{Browsers: make([]*agentboxv1.Browser, 0, len(list))}
	for _, b := range list {
		resp.Browsers = append(resp.Browsers, toProto(b))
	}

	return resp, nil
}

// StopBrowser implements BrowserService.
func (h *Handler) StopBrowser(
	ctx context.Context, req *agentboxv1.StopBrowserRequest,
) (*agentboxv1.StopBrowserResponse, error) {
	b, err := h.svc.Stop(ctx, req.GetBrowserId(), req.GetSaveProfile())
	if err != nil {
		return nil, err
	}

	return &agentboxv1.StopBrowserResponse{Browser: toProto(b)}, nil
}

// ConnectBrowser implements BrowserService.
func (h *Handler) ConnectBrowser(
	ctx context.Context, req *agentboxv1.ConnectBrowserRequest,
) (*agentboxv1.ConnectBrowserResponse, error) {
	cdpURL, expires, err := h.svc.Connect(ctx, req.GetBrowserId())
	if err != nil {
		return nil, err
	}

	return &agentboxv1.ConnectBrowserResponse{CdpUrl: cdpURL, ExpireTime: timestamppb.New(expires)}, nil
}

// CreateBrowserTicket implements BrowserService. The response holds a
// bearer capability; the integrator must keep it out of access logs.
func (h *Handler) CreateBrowserTicket(
	ctx context.Context, req *agentboxv1.CreateBrowserTicketRequest,
) (*agentboxv1.CreateBrowserTicketResponse, error) {
	cdpURL, expires, err := h.svc.CreateTicket(ctx, req.GetBrowserId())
	if err != nil {
		return nil, err
	}

	return &agentboxv1.CreateBrowserTicketResponse{CdpUrl: cdpURL, ExpireTime: timestamppb.New(expires)}, nil
}

// RequestLiveView implements BrowserService.
func (h *Handler) RequestLiveView(
	ctx context.Context, req *agentboxv1.RequestLiveViewRequest,
) (*agentboxv1.RequestLiveViewResponse, error) {
	page, expires, err := h.svc.RequestLiveView(ctx, req.GetBrowserId())
	if err != nil {
		return nil, err
	}

	return &agentboxv1.RequestLiveViewResponse{ViewPageUrl: page, ExpireTime: timestamppb.New(expires)}, nil
}

func toProto(b *Browser) *agentboxv1.Browser {
	out := &agentboxv1.Browser{
		BrowserId:   b.ID,
		Name:        b.Name,
		Environment: b.Environment,
		Control:     agentboxv1.BrowserControl_BROWSER_CONTROL_AGENT,
		CreateTime:  timestamppb.New(b.CreatedAt),
		ExpireTime:  timestamppb.New(b.ExpiresAt),
	}

	if b.Control == ControlHuman {
		out.Control = agentboxv1.BrowserControl_BROWSER_CONTROL_HUMAN
	}

	switch b.State {
	case core.StateCreating:
		out.State = agentboxv1.BrowserState_BROWSER_STATE_CREATING
	case core.StateReady:
		out.State = agentboxv1.BrowserState_BROWSER_STATE_READY
	case core.StateStopping:
		out.State = agentboxv1.BrowserState_BROWSER_STATE_STOPPING
	case core.StateStopped:
		out.State = agentboxv1.BrowserState_BROWSER_STATE_STOPPED
	}

	return out
}

// viewHandler is the transport of agentbox.v1.ViewService.
type viewHandler struct {
	agentboxv1.UnimplementedViewServiceServer

	svc *Service
}

var _ agentboxv1connect.ViewServiceHandler = (*viewHandler)(nil)

// ViewServer returns the implementation of agentbox.v1.ViewService. It is
// the only API that returns a Live View address, so the integrator registers
// it on the internal listener only (mutual TLS, not routed by the public
// gateway), behind the same token verification: the caller is the view
// page's backend, and the principal in the context must be the signed-in
// user whose access token it presents. Responses must not be logged or
// traced.
func ViewServer(svc *Service) agentboxv1.ViewServiceServer {
	return &viewHandler{svc: svc}
}

// GetLiveViewRequest implements ViewService.
func (h *viewHandler) GetLiveViewRequest(
	ctx context.Context, req *agentboxv1.GetLiveViewRequestRequest,
) (*agentboxv1.GetLiveViewRequestResponse, error) {
	info, err := h.svc.GetLiveViewRequest(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}

	return &agentboxv1.GetLiveViewRequestResponse{
		BrowserName: info.BrowserName,
		Environment: info.Environment,
		ExpireTime:  timestamppb.New(info.ExpiresAt),
	}, nil
}

// RedeemLiveView implements ViewService.
func (h *viewHandler) RedeemLiveView(
	ctx context.Context, req *agentboxv1.RedeemLiveViewRequest,
) (*agentboxv1.RedeemLiveViewResponse, error) {
	lv, err := h.svc.RedeemLiveView(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}

	return &agentboxv1.RedeemLiveViewResponse{
		LiveViewUrl:    lv.URL,
		ExpireTime:     timestamppb.New(lv.ExpiresAt),
		ViewportWidth:  int32(lv.ViewportWidth),  //nolint:gosec // a viewport is at most a few thousand pixels
		ViewportHeight: int32(lv.ViewportHeight), //nolint:gosec // as above
		ControlHandle:  lv.ControlHandle,
	}, nil
}

// SetBrowserControl implements ViewService.
func (h *viewHandler) SetBrowserControl(
	ctx context.Context, req *agentboxv1.SetBrowserControlRequest,
) (*agentboxv1.SetBrowserControlResponse, error) {
	var want Control

	switch req.GetControl() {
	case agentboxv1.ViewControl_VIEW_CONTROL_AGENT:
		want = ControlAgent
	case agentboxv1.ViewControl_VIEW_CONTROL_HUMAN:
		want = ControlHuman
	case agentboxv1.ViewControl_VIEW_CONTROL_UNSPECIFIED:
		return nil, core.Invalid("control: agent or human")
	}

	got, err := h.svc.SetBrowserControl(ctx, req.GetControlHandle(), want)
	if err != nil {
		return nil, err
	}

	resp := &agentboxv1.SetBrowserControlResponse{Control: agentboxv1.ViewControl_VIEW_CONTROL_AGENT}
	if got == ControlHuman {
		resp.Control = agentboxv1.ViewControl_VIEW_CONTROL_HUMAN
	}

	return resp, nil
}

// Heartbeat implements ViewService.
func (h *viewHandler) Heartbeat(
	ctx context.Context, req *agentboxv1.HeartbeatRequest,
) (*agentboxv1.HeartbeatResponse, error) {
	st, err := h.svc.Heartbeat(ctx, req.GetControlHandle())
	if err != nil {
		return nil, err
	}

	resp := &agentboxv1.HeartbeatResponse{Ended: st.Ended}

	if st.Ended {
		return resp, nil
	}

	resp.Control = agentboxv1.ViewControl_VIEW_CONTROL_AGENT
	if st.Control == ControlHuman {
		resp.Control = agentboxv1.ViewControl_VIEW_CONTROL_HUMAN
	}

	resp.ExpireTime = timestamppb.New(st.ExpiresAt)

	return resp, nil
}

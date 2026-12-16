// Package view implements viewer.v1.ViewerService, the API of the view page.
//
// Each method is one call to agentbox's internal agentbox.v1.ViewService, over
// mutual TLS, with the signed-in user's own access token as the Bearer token.
// agentbox decides everything: whether this user is the one the view was
// requested for, whether the reference is still redeemable, who may take
// control. This package adds no authority of its own and holds no credential
// that can redeem a view; what it guarantees is narrower:
//
//   - a call is forwarded only for a cookie session, that is for a token this
//     backend itself obtained in a sign-in through the page. A caller that
//     presents a token of its own (an MCP client holds one for the same
//     person) is refused, so that confirming a view takes a person at the
//     page and not just the person's token;
//   - the Live View address in ConfirmView's answer goes into the response
//     and nowhere else: not into a log field, an error, a trace attribute or
//     any store. Errors of agentbox are answered by their code with a text
//     written here, never with agentbox's own.
package view

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"
	"github.com/ti/common-go/dependencies/oidc"
	"github.com/ti/common-go/grpcmux"
	"github.com/ti/common-go/log"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentboxv1 "github.com/aws300/agentbox/viewer/backend/pkg/pb/agentbox/v1"
	"github.com/aws300/agentbox/viewer/backend/pkg/pb/agentbox/v1/agentboxv1connect"
	viewerv1 "github.com/aws300/agentbox/viewer/backend/pkg/pb/viewer/v1"
	"github.com/aws300/agentbox/viewer/backend/pkg/pb/viewer/v1/viewerv1connect"
)

// ErrorDomain is the domain of the google.rpc.ErrorInfo detail on every error
// of this service. Clients branch on the reason, not on the message.
const ErrorDomain = "viewer.v1"

// Reasons of the ErrorInfo detail.
const (
	// ReasonAuthNotConfigured: the viewer has no sign-in (dependencies.auth
	// is empty). Nothing is ever redeemed anonymously.
	ReasonAuthNotConfigured = "AUTH_NOT_CONFIGURED"
	// ReasonSessionRequired: the request is not a cookie session of the page.
	ReasonSessionRequired = "SESSION_REQUIRED"
	// ReasonAgentboxNotConfigured: agentbox.url is empty.
	ReasonAgentboxNotConfigured = "AGENTBOX_NOT_CONFIGURED"
	// ReasonAgentboxUnavailable: agentbox could not be reached or failed.
	ReasonAgentboxUnavailable = "AGENTBOX_UNAVAILABLE"
	// ReasonTokenNotAccepted: agentbox rejected the user's access token.
	ReasonTokenNotAccepted = "TOKEN_NOT_ACCEPTED"
	// ReasonViewNotFound: the reference is unknown, spent, expired, or was
	// requested for someone else. agentbox does not say which.
	ReasonViewNotFound = "VIEW_NOT_FOUND"
	// ReasonViewRefused: agentbox's policy does not allow this.
	ReasonViewRefused = "VIEW_REFUSED"
	// ReasonControlUnavailable: the control could not be changed now.
	ReasonControlUnavailable = "CONTROL_UNAVAILABLE"
)

// SessionTokenFunc returns the access token of the request's session, or an
// error when the request is not a session of the view page
// (server.SessionToken).
type SessionTokenFunc func(ctx context.Context) (string, error)

// Options is what the service is built from.
type Options struct {
	// Client calls agentbox's internal listener (NewClient). Nil: agentbox is
	// not configured, every method answers UNAVAILABLE.
	Client agentboxv1connect.ViewServiceClient
	// AuthConfigured is false when dependencies.auth is empty. Every method
	// then refuses: there is no anonymous view.
	AuthConfigured bool
	// SessionToken is server.SessionToken.
	SessionToken SessionTokenFunc
}

// Service implements viewer.v1.ViewerService.
type Service struct {
	viewerv1.UnimplementedViewerServiceServer

	opts Options
}

// The service is unary only, so the gRPC implementation is also the connect-go
// handler.
var (
	_ viewerv1.ViewerServiceServer         = (*Service)(nil)
	_ viewerv1connect.ViewerServiceHandler = (*Service)(nil)
)

// NewService returns the service.
func NewService(opts Options) *Service {
	return &Service{opts: opts}
}

// Register serves the service on gs: native gRPC and the REST routes of its
// google.api.http annotations, and Connect, gRPC-Web and gRPC on the HTTP
// port. Only the HTTP port can carry a cookie session, so only there does a
// call get further than SESSION_REQUIRED.
func Register(gs *grpcmux.Server, svc *Service) {
	viewerv1.RegisterViewerServiceServer(gs, svc)
	viewerv1connect.RegisterViewerServiceHandler(gs.ConnectServer(), svc)
}

// GetView describes a pending view request. It consumes nothing.
func (s *Service) GetView(ctx context.Context, req *viewerv1.GetViewRequest) (*viewerv1.GetViewResponse, error) {
	ctx, err := s.forward(ctx)
	if err != nil {
		return nil, err
	}

	pending, err := s.opts.Client.GetLiveViewRequest(ctx, &agentboxv1.GetLiveViewRequestRequest{Ref: req.GetRef()})
	if err != nil {
		return nil, upstreamError(ctx, err)
	}

	return &viewerv1.GetViewResponse{
		BrowserName: pending.GetBrowserName(),
		Environment: pending.GetEnvironment(),
		ExpireTime:  pending.GetExpireTime(),
	}, nil
}

// ConfirmView redeems the view request and returns the Live View address.
//
// The answer is copied field by field into the response and is not looked at,
// logged or kept. Cache-Control: no-store is set for every response of the
// HTTP port (internal/app).
func (s *Service) ConfirmView(
	ctx context.Context, req *viewerv1.ConfirmViewRequest,
) (*viewerv1.ConfirmViewResponse, error) {
	ctx, err := s.forward(ctx)
	if err != nil {
		return nil, err
	}

	redeemed, err := s.opts.Client.RedeemLiveView(ctx, &agentboxv1.RedeemLiveViewRequest{Ref: req.GetRef()})
	if err != nil {
		return nil, upstreamError(ctx, err)
	}

	return &viewerv1.ConfirmViewResponse{
		LiveViewUrl:    redeemed.GetLiveViewUrl(),
		ExpireTime:     redeemed.GetExpireTime(),
		ViewportWidth:  redeemed.GetViewportWidth(),
		ViewportHeight: redeemed.GetViewportHeight(),
		ControlHandle:  redeemed.GetControlHandle(),
	}, nil
}

// SetControl hands the browser to the human or back to the agent. The control
// in the answer is the one agentbox confirmed; the page shows that, not what
// it asked for.
func (s *Service) SetControl(
	ctx context.Context, req *viewerv1.SetControlRequest,
) (*viewerv1.SetControlResponse, error) {
	ctx, err := s.forward(ctx)
	if err != nil {
		return nil, err
	}

	control, ok := toAgentbox(req.GetControl())
	if !ok {
		// The schema refuses this before the handler; kept so the mapping
		// has no silent default.
		return nil, status.Error(codes.InvalidArgument, "control must be CONTROL_AGENT or CONTROL_HUMAN")
	}

	set, err := s.opts.Client.SetBrowserControl(ctx, &agentboxv1.SetBrowserControlRequest{
		ControlHandle: req.GetControlHandle(),
		Control:       control,
	})
	if err != nil {
		return nil, upstreamError(ctx, err)
	}

	return &viewerv1.SetControlResponse{Control: fromAgentbox(set.GetControl())}, nil
}

// Heartbeat tells agentbox that the page showing the browser is still open,
// and answers who drives the browser now and whether it still runs. It is
// forwarded under the same rules as every other method: a cookie session of
// the page only. The page cannot keep a browser alive by itself: agentbox
// counts the heartbeat for the signed-in user and the handle it issued, and
// never beyond the lifetime of the browser.
func (s *Service) Heartbeat(
	ctx context.Context, req *viewerv1.HeartbeatRequest,
) (*viewerv1.HeartbeatResponse, error) {
	ctx, err := s.forward(ctx)
	if err != nil {
		return nil, err
	}

	beat, err := s.opts.Client.Heartbeat(ctx, &agentboxv1.HeartbeatRequest{ControlHandle: req.GetControlHandle()})
	if err != nil {
		return nil, upstreamError(ctx, err)
	}

	return &viewerv1.HeartbeatResponse{
		Control:    fromAgentbox(beat.GetControl()),
		Ended:      beat.GetEnded(),
		ExpireTime: beat.GetExpireTime(),
	}, nil
}

// forward checks that the request may be forwarded and returns the context of
// the call to agentbox, which carries the user's own access token. That token
// is the only credential of the call besides the client certificate, and it
// is the one the AuthFunc validated for this very request.
func (s *Service) forward(ctx context.Context) (context.Context, error) {
	if !s.opts.AuthConfigured {
		return ctx, failure(codes.FailedPrecondition, ReasonAuthNotConfigured,
			"The view page has no sign-in configured, so it shows nothing.")
	}

	// Set by the AuthFunc for a validated token. Without it the request was
	// admitted without one, which must never reach agentbox.
	if _, ok := oidc.FromContext(ctx); !ok {
		return ctx, failure(codes.Unauthenticated, ReasonSessionRequired, "Sign in to open this view.")
	}

	token, err := s.opts.SessionToken(ctx)
	if err != nil || token == "" {
		return ctx, failure(codes.Unauthenticated, ReasonSessionRequired,
			"A view is opened from the view page, after signing in there.")
	}

	if s.opts.Client == nil {
		return ctx, failure(codes.Unavailable, ReasonAgentboxNotConfigured,
			"The view page is not connected to agentbox.")
	}

	ctx, call := connect.NewClientContext(ctx)
	call.RequestHeader().Set("Authorization", "Bearer "+token)

	return ctx, nil
}

// upstreamError turns a failed call to agentbox into this service's error.
//
// Only the code is taken from agentbox. Its message is neither answered nor
// logged: this is the one place a string from the internal API could leave
// the backend, so none does.
func upstreamError(ctx context.Context, err error) error {
	code := connect.CodeOf(err)
	log.Inject(ctx, map[string]any{"agentbox_code": code.String()})

	switch code {
	case connect.CodeNotFound:
		return failure(codes.NotFound, ReasonViewNotFound,
			"This view is not available: the link has expired, was already used, or was made for another account.")
	case connect.CodeUnauthenticated:
		// Not UNAUTHENTICATED: the page would send the reader to sign in
		// again, and the same token would come back.
		return failure(codes.PermissionDenied, ReasonTokenNotAccepted,
			"agentbox did not accept this sign-in. The view page and agentbox must trust the same "+
				"authorization server, and the access token must be issued for agentbox.")
	case connect.CodePermissionDenied:
		return failure(codes.PermissionDenied, ReasonViewRefused, "You are not allowed to do this with this browser.")
	case connect.CodeInvalidArgument:
		return failure(codes.InvalidArgument, ReasonViewNotFound, "This is not a view link.")
	case connect.CodeFailedPrecondition, connect.CodeAborted:
		return failure(codes.FailedPrecondition, ReasonControlUnavailable,
			"The browser could not be handed over right now.")
	case connect.CodeResourceExhausted:
		return failure(codes.ResourceExhausted, ReasonAgentboxUnavailable, "Too many requests. Try again in a moment.")
	default:
		if errors.Is(err, context.Canceled) {
			return status.Error(codes.Canceled, "the request was cancelled")
		}

		return failure(codes.Unavailable, ReasonAgentboxUnavailable, "agentbox could not be reached. Try again.")
	}
}

// failure is a status with an ErrorInfo detail of this service's domain.
func failure(code codes.Code, reason, message string) error {
	st := status.New(code, message)

	detailed, err := st.WithDetails(&errdetails.ErrorInfo{Reason: reason, Domain: ErrorDomain})
	if err != nil {
		return st.Err()
	}

	return detailed.Err()
}

func toAgentbox(control viewerv1.Control) (agentboxv1.ViewControl, bool) {
	switch control {
	case viewerv1.Control_CONTROL_AGENT:
		return agentboxv1.ViewControl_VIEW_CONTROL_AGENT, true
	case viewerv1.Control_CONTROL_HUMAN:
		return agentboxv1.ViewControl_VIEW_CONTROL_HUMAN, true
	case viewerv1.Control_CONTROL_UNSPECIFIED:
		return agentboxv1.ViewControl_VIEW_CONTROL_UNSPECIFIED, false
	default:
		return agentboxv1.ViewControl_VIEW_CONTROL_UNSPECIFIED, false
	}
}

func fromAgentbox(control agentboxv1.ViewControl) viewerv1.Control {
	switch control {
	case agentboxv1.ViewControl_VIEW_CONTROL_AGENT:
		return viewerv1.Control_CONTROL_AGENT
	case agentboxv1.ViewControl_VIEW_CONTROL_HUMAN:
		return viewerv1.Control_CONTROL_HUMAN
	case agentboxv1.ViewControl_VIEW_CONTROL_UNSPECIFIED:
		return viewerv1.Control_CONTROL_UNSPECIFIED
	default:
		return viewerv1.Control_CONTROL_UNSPECIFIED
	}
}

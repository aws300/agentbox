// Package server implements auth.v1.AuthService, the sign-in of the view
// page, and the session the view handlers are called with: the encrypted
// cookies, the middleware that reads them and the AuthFunc that validates
// what they hold. session.go says what a session is.
//
// The service is implemented once, against the generated gRPC server
// interface, and returns gRPC status errors. grpcmux serves that one
// implementation as native gRPC (:8081) and, through connect-go, as Connect,
// gRPC-Web and gRPC on the HTTP port (:8080).
package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"connectrpc.com/connect/v2"
	"github.com/grpc-ecosystem/go-grpc-middleware/v2/metadata"
	"github.com/ti/common-go/dependencies/oidc"
	"github.com/ti/common-go/grpcmux"
	"github.com/ti/common-go/log"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	authv1 "github.com/aws300/agentbox/viewer/backend/pkg/pb/auth/v1"
	"github.com/aws300/agentbox/viewer/backend/pkg/pb/auth/v1/authv1connect"
)

const (
	fieldGrantType = "grant_type"
	guestIdentity  = "guest"
	// paramResource is the RFC 8707 resource indicator.
	paramResource = "resource"
)

// Static errors (err113); dynamic detail is attached via %w wrapping.
var (
	errAuthDisabled         = errors.New("sign-in is not configured")
	errUnsupportedGrantType = errors.New("unsupported grant_type")
	errBrowserOnly          = errors.New(
		"sign-in is for browsers: the session is kept in cookies, which this protocol does not carry")
	errTokenNotForAgentbox = errors.New(
		"the authorization server did not issue an access token that agentbox accepts: " +
			"it must be a signed JWT whose audience is the configured agentbox.resource")
)

// AuthServer implements auth.v1.AuthService.
type AuthServer struct {
	authv1.UnimplementedAuthServiceServer

	// provider is the OIDC client; nil when sign-in is not configured.
	provider *oidc.Provider
	// verifier validates session tokens (NewSessionVerifier).
	verifier *oidc.Provider
	// cookies holds the session; never nil when provider is set.
	cookies *CookieManager
	// resource is agentbox's API identifier, named on every authorization
	// request.
	resource string
}

// The service is unary only, so the gRPC implementation is also the connect-go
// handler.
var (
	_ authv1.AuthServiceServer         = (*AuthServer)(nil)
	_ authv1connect.AuthServiceHandler = (*AuthServer)(nil)
)

// AuthOptions is what AuthService is built from.
type AuthOptions struct {
	// Provider is the OIDC client. Nil: sign-in is not configured, and the
	// other fields are not read.
	Provider *oidc.Provider
	// Verifier validates session tokens (NewSessionVerifier).
	Verifier *oidc.Provider
	// Cookies holds the session (NewCookieManagerFromEnv).
	Cookies *CookieManager
	// Resource is agentbox's API identifier (agentbox.resource).
	Resource string
}

// RegisterAuthService serves AuthService on gs over native gRPC and over
// Connect, gRPC-Web and gRPC on the HTTP port.
func RegisterAuthService(gs *grpcmux.Server, opts AuthOptions) {
	srv := &AuthServer{
		provider: opts.Provider, verifier: opts.Verifier, cookies: opts.Cookies, resource: opts.Resource,
	}
	authv1.RegisterAuthServiceServer(gs, srv)
	authv1connect.RegisterAuthServiceHandler(gs.ConnectServer(), srv)
}

// GetUserInfo returns user claims from the validated session token. Without a
// configured sign-in it returns the guest identity, to which the view
// handlers answer nothing.
//
// The claims are the access token's. Whether it carries a name, an e-mail or
// a picture is the authorization server's choice; the page shows what there
// is.
func (s *AuthServer) GetUserInfo(ctx context.Context, _ *authv1.GetUserInfoRequest) (*authv1.UserInfo, error) {
	if s.provider == nil {
		log.Inject(ctx, map[string]any{"auth_mode": guestIdentity})

		return &authv1.UserInfo{Sub: guestIdentity}, nil
	}

	// The AuthFunc already validated the token and stored its claims; fall
	// back to validating again only if this handler is mounted without it.
	claims, ok := oidc.FromContext(ctx)
	if !ok {
		var err error

		claims, err = s.verifier.Authenticate(ctx, metadata.ExtractIncoming(ctx).Get("authorization"))
		if err != nil {
			return nil, status.Error(codes.Unauthenticated, err.Error())
		}
	}

	// user_id/client_id are already on the request log line (common-go adds
	// them from the AuthFunc); only add what it does not have.
	log.Inject(ctx, map[string]any{"email": claims.Email})

	return &authv1.UserInfo{
		Sub:       claims.Sub,
		Name:      claims.Name,
		Email:     claims.Email,
		Picture:   claims.Picture,
		ProjectId: claims.ProjectID,
		Groups:    claims.Strings("groups"),
	}, nil
}

// Authorize returns an OIDC authorization URL for the PKCE flow. The request
// names agentbox as the resource (RFC 8707), which is how the authorization
// server learns that the access token is for agentbox.
func (s *AuthServer) Authorize(_ context.Context, req *authv1.AuthorizeRequest) (*authv1.AuthorizeResponse, error) {
	if s.provider == nil {
		return nil, status.Error(codes.Unimplemented, errAuthDisabled.Error())
	}

	authURL := s.provider.AuthorizationURL(oidc.AuthRequest{
		RedirectURI:   req.GetRedirectUri(),
		State:         req.GetState(),
		CodeChallenge: req.GetCodeChallenge(),
		Extra:         url.Values{paramResource: {s.resource}},
	})

	return &authv1.AuthorizeResponse{AuthorizeUrl: authURL}, nil
}

// Token exchanges an authorization code for a session: the access token and
// the refresh token go into encrypted HttpOnly cookies and never into the
// response body. A caller whose protocol carries no cookies (gRPC) is refused.
//
// The access token is validated here, before any cookie is set. A token
// agentbox would not accept (opaque, or for another audience) fails the
// sign-in with a message that says so, instead of a session whose every view
// would be refused later.
func (s *AuthServer) Token(ctx context.Context, req *authv1.TokenRequest) (*authv1.TokenResponse, error) {
	if s.provider == nil {
		return nil, status.Error(codes.Unimplemented, errAuthDisabled.Error())
	}

	log.Inject(ctx, map[string]any{fieldGrantType: req.GetGrantType()})

	call, ok := cookieCall(ctx)
	if !ok {
		return nil, status.Error(codes.Unimplemented, errBrowserOnly.Error())
	}

	grant, err := tokenGrant(req)
	if err != nil {
		return nil, err
	}

	tokenResp, err := s.provider.Exchange(ctx, grant)
	if err != nil {
		return nil, exchangeError(err)
	}

	claims, err := s.verifier.ValidateToken(ctx, tokenResp.AccessToken)
	if err != nil {
		// err describes the token's shape (audience mismatch, not a JWT),
		// never its bytes.
		return nil, status.Errorf(codes.FailedPrecondition, "%s (%s)", errTokenNotForAgentbox, err)
	}

	err = s.provider.Authorize(claims)
	if err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}

	err = s.attachTokenCookies(ctx, call, tokenResp)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &authv1.TokenResponse{
		TokenType: tokenResp.TokenType,
		ExpiresIn: tokenResp.ExpiresIn,
		Sub:       claims.Sub,
	}, nil
}

// Logout returns the OIDC end_session_endpoint URL for the client to visit
// and clears both session cookies.
func (s *AuthServer) Logout(ctx context.Context, req *authv1.LogoutRequest) (*authv1.LogoutResponse, error) {
	if s.provider == nil {
		return nil, status.Error(codes.Unimplemented, errAuthDisabled.Error())
	}

	logoutURL, err := s.provider.LogoutURL(req.GetRedirectUri(), req.GetIdTokenHint())
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}

	if call, ok := cookieCall(ctx); ok {
		// ClearAll writes net/http headers; the Connect response header is a
		// different type with the same multi-value semantics.
		clearing := http.Header{}
		s.cookies.ClearAll(clearing, requestIsHTTPS(ctx, call))

		for _, cookie := range clearing.Values(headerSetCookie) {
			call.ResponseHeader().Add(headerSetCookie, cookie)
		}
	}

	return &authv1.LogoutResponse{LogoutUrl: logoutURL}, nil
}

// tokenGrant maps the RPC request onto an OAuth grant.
func tokenGrant(msg *authv1.TokenRequest) (oidc.Grant, error) { //nolint:ireturn // Grant is a closed sum type
	switch grantType := msg.GetGrantType(); grantType {
	case oidc.AuthorizationCode{}.GrantType():
		return oidc.AuthorizationCode{
			Code:         msg.GetCode(),
			RedirectURI:  msg.GetRedirectUri(),
			CodeVerifier: msg.GetCodeVerifier(),
		}, nil
	case oidc.RefreshToken("").GrantType():
		return oidc.RefreshToken(msg.GetRefreshToken()), nil
	default:
		return nil, status.Errorf(codes.InvalidArgument, "%s: %s", errUnsupportedGrantType, grantType)
	}
}

// exchangeError maps a token-endpoint failure to an RPC status: the issuer
// rejecting the grant (invalid_grant, ...) is the caller's problem
// (Unauthenticated); anything else is ours (Internal).
func exchangeError(err error) error {
	if _, ok := errors.AsType[*oidc.TokenError](err); ok {
		return status.Error(codes.Unauthenticated, err.Error())
	}

	return status.Error(codes.Internal, err.Error())
}

// cookieCall reports whether this call has browser cookie semantics: it came
// over Connect or gRPC-Web. gRPC callers (the native port, or gRPC framing on
// the HTTP port) have no cookies.
func cookieCall(ctx context.Context) (*connect.CallInfo, bool) {
	call, ok := connect.CallInfoForServerContext(ctx)
	if !ok || call.Protocol == connect.ProtocolNameGRPC {
		return nil, false
	}

	return call, true
}

// attachTokenCookies puts the session into encrypted HttpOnly cookies on the
// response.
func (s *AuthServer) attachTokenCookies(ctx context.Context, call *connect.CallInfo, tokenResp *oidc.Token) error {
	secure := requestIsHTTPS(ctx, call)

	rc, err := s.cookies.BuildRefreshCookie(tokenResp.RefreshToken, tokenResp.RefreshExpiresIn, secure)
	if err != nil {
		return fmt.Errorf("build refresh cookie: %w", err)
	}

	tc, err := s.cookies.BuildTokenCookie(tokenResp.AccessToken, tokenResp.ExpiresIn, secure)
	if err != nil {
		return fmt.Errorf("build token cookie: %w", err)
	}

	if tc == nil {
		return errTokenNotForAgentbox
	}

	if rc != nil {
		call.ResponseHeader().Add(headerSetCookie, rc.String())
	}

	call.ResponseHeader().Add(headerSetCookie, tc.String())

	return nil
}

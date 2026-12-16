// What a session of the view page is, and how it is verified.

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/grpc-ecosystem/go-grpc-middleware/v2/metadata"
	"github.com/ti/common-go/dependencies/oidc"
)

// The viewer's session
//
// A person signs in through the viewer's own OIDC client (authorization code
// with PKCE, auth.v1.AuthService). The authorization request names agentbox as
// the resource (RFC 8707), so the access token that comes back is one agentbox
// accepts: its audience is agentbox's API identifier. That access token IS the
// session: it is kept, encrypted, in an HttpOnly cookie, the cookie middleware
// turns it back into a Bearer header, and the view handlers forward it to
// agentbox unchanged. The ID token is not used for anything but the logout
// hint, and no token ever reaches JavaScript.
//
// Two things follow, and both are deliberate:
//
//   - The session token is validated against agentbox's identifier as the
//     audience, not against the viewer's client id (NewSessionVerifier).
//   - A token of the right audience is NOT enough to use the view handlers:
//     an MCP client holds one too, on behalf of the same person, and it must
//     not be able to confirm a view by itself. The handlers therefore require
//     that the token arrived in the viewer's own encrypted cookie
//     (SessionFromCookie), which only a sign-in through this backend creates.

var (
	errResourceRequired = errors.New(
		"agentbox.resource is required when dependencies.auth is set: " +
			"it is the audience of the access tokens the view page signs in with")
	errNoSession = errors.New("no session token on the request")
)

// NewSessionVerifier returns the provider that validates session tokens: the
// issuer, keys and claim access rules of the OIDC client, with resource in
// place of the client id as the audience a token must carry.
//
// A nil provider (sign-in is not configured) gives a nil verifier. opts are
// for tests (keys without a JWKS endpoint).
func NewSessionVerifier(provider *oidc.Provider, resource string, opts ...oidc.Option) (*oidc.Provider, error) {
	if provider == nil {
		//nolint:nilnil // no sign-in, no verifier: the callers treat nil as "refuse".
		return nil, nil
	}

	if resource == "" {
		return nil, errResourceRequired
	}

	cfg := provider.Config()
	// In common-go's validator the expected audience is the configured
	// client id; this provider is used for validation only, never as an
	// OAuth client.
	cfg.ClientID = resource
	cfg.ClientSecret = ""

	// No network call here: the keys are fetched from the issuer's JWKS on
	// the first token, and a token whose key cannot be fetched is rejected.
	return oidc.NewFromDiscovery(cfg, provider.Discovery(), opts...), nil
}

type cookieSessionContextKey struct{}

// markCookieSession records that the Authorization header of r was derived
// from the viewer's own session cookie.
func markCookieSession(r *http.Request) {
	ctx := context.WithValue(r.Context(), cookieSessionContextKey{}, true)
	*r = *r.WithContext(ctx)
}

// SessionFromCookie reports whether the request is a cookie session: its
// token was read from the encrypted cookie this backend set at sign-in, and
// not sent by the caller in an Authorization header.
func SessionFromCookie(ctx context.Context) bool {
	marked, _ := ctx.Value(cookieSessionContextKey{}).(bool)

	return marked
}

// SessionToken returns the access token of a cookie session, the one the
// AuthFunc validated for this request. It fails for a request that is not a
// cookie session.
func SessionToken(ctx context.Context) (string, error) {
	if !SessionFromCookie(ctx) {
		return "", errNoSession
	}

	token, err := oidc.BearerToken(metadata.ExtractIncoming(ctx).Get("authorization"))
	if err != nil {
		return "", fmt.Errorf("session token: %w", err)
	}

	return token, nil
}

// Cookie-to-Bearer rewrite middleware with singleflight token refresh.

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/ti/common-go/dependencies/oidc"
)

// refreshTimeout bounds a single token-refresh round-trip to the IdP.
const refreshTimeout = 10 * time.Second

// Static errors (err113); dynamic detail is attached via %w wrapping.
var (
	errUnexpectedRefreshType = errors.New("unexpected singleflight result type")
)

// CookieAuthMiddleware converts the incoming credentials_token /
// credentials_refresh cookies into a Bearer Authorization header, so that the
// AuthFunc validates a cookie session like any other token, and marks the
// request as a cookie session (SessionFromCookie), which is what the view
// handlers require.
//
// Behaviour:
//  1. If an Authorization header is already present, the middleware does
//     nothing: the request is a plain bearer call, not a cookie session.
//  2. If credentials_token is present, decrypt it and validate it with the
//     session verifier before injecting it as Bearer.
//  3. If credentials_token is absent or invalid, use credentials_refresh to
//     obtain a new access token and Set-Cookie a rotated pair. Concurrent
//     requests sharing the same refresh_token are coalesced by singleflight.
//  4. If neither cookie is present, the middleware does nothing: the request
//     will be rejected by the AuthFunc (or pass through for no-auth methods).
type CookieAuthMiddleware struct {
	cm *CookieManager
	// provider is the OAuth client (the refresh grant); verifier validates
	// the session token (see NewSessionVerifier).
	provider *oidc.Provider
	verifier *oidc.Provider
	sfg      singleflight.Group
}

// NewCookieAuthMiddleware returns nil when any input is nil, meaning there
// are no sessions to read (sign-in is not configured).
func NewCookieAuthMiddleware(cm *CookieManager, provider, verifier *oidc.Provider) *CookieAuthMiddleware {
	if cm == nil || provider == nil || verifier == nil {
		return nil
	}

	return &CookieAuthMiddleware{cm: cm, provider: provider, verifier: verifier}
}

// Wrap implements the grpcmux http middleware interface.
func (m *CookieAuthMiddleware) Wrap(next http.Handler) http.Handler {
	if m == nil {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Browser cookies are a Connect/gRPC-Web transport concern. Native gRPC
		// remains Bearer-only even when Cookie mode is enabled globally.
		if isNativeGRPCRequest(r) {
			next.ServeHTTP(w, r)

			return
		}

		m.applyCookieAuth(w, r)
		next.ServeHTTP(w, r)
	})
}

func isNativeGRPCRequest(r *http.Request) bool {
	contentType := strings.ToLower(r.Header.Get("Content-Type"))

	return strings.HasPrefix(contentType, "application/grpc") &&
		!strings.HasPrefix(contentType, "application/grpc-web")
}

// applyCookieAuth inspects cookies and mutates the request (adding
// Authorization) and response headers (Set-Cookie on refresh).
//
// The middleware never overrides an existing Authorization header: such a
// request stays a bearer call and is never marked as a cookie session.
func (m *CookieAuthMiddleware) applyCookieAuth(w http.ResponseWriter, r *http.Request) {
	// An explicit header from the client wins, and is not a cookie session.
	if r.Header.Get("Authorization") != "" {
		return
	}

	// A decrypted credentials_token is trusted only after provider validation.
	// Invalid or expired JWTs fall through to the refresh-cookie path.
	token, valid := m.validateTokenCookie(r)
	if valid {
		r.Header.Set("Authorization", "Bearer "+token)
		markCookieSession(r)

		return
	}

	// Nothing usable in credentials_token; try to refresh using credentials_refresh.
	refreshToken, ok := m.decodeRefreshCookie(r)
	if !ok {
		// Preserve a decrypted-but-invalid JWT so the downstream AuthFunc returns
		// its concrete validation error instead of replacing it with "missing header".
		m.injectTokenCandidate(r, token)

		return
	}

	resp, err := m.refreshSingleflight(r.Context(), refreshToken)
	if err != nil {
		attachCookieAuthError(r, err)
		// Clear cookies so the next request will be a clean 401 → relogin. Not
		// when this request merely stopped waiting: the shared refresh may still
		// succeed, and its cookies must not be thrown away.
		if r.Context().Err() == nil {
			m.cm.ClearAll(w.Header(), isHTTPS(r))
		}
		// Let AuthFunc surface the original token-cookie validation error rather
		// than silently converting the request into a missing-header failure.
		m.injectTokenCandidate(r, token)

		return
	}

	m.writeRefreshedCookies(w, r, refreshToken, resp)
	m.injectBearer(r, resp)
}

// validateTokenCookie decrypts credentials_token and validates the JWT through
// the configured provider. It returns the decrypted token even when validation
// fails so AuthFunc can surface that concrete error if refresh is unavailable.
func (m *CookieAuthMiddleware) validateTokenCookie(r *http.Request) (string, bool) {
	tokenCookie, err := r.Cookie(CookieTokenName)
	if err != nil || tokenCookie.Value == "" {
		return "", false
	}

	token, err := m.cm.Decrypt(tokenCookie.Value)
	if err != nil || token == "" {
		return "", false
	}

	_, err = m.verifier.ValidateToken(r.Context(), token)

	return token, err == nil
}

func (m *CookieAuthMiddleware) injectTokenCandidate(r *http.Request, token string) {
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
}

// attachCookieAuthError preserves a pre-auth refresh failure on the request
// context. NewAuthFunc injects it into common-go's request-scoped logger after
// that logger has been installed by the default HTTP interceptor.
func attachCookieAuthError(r *http.Request, err error) {
	ctx := context.WithValue(r.Context(), cookieAuthErrorContextKey{}, err)
	*r = *r.WithContext(ctx)
}

type cookieAuthErrorContextKey struct{}

func cookieAuthErrorFromContext(ctx context.Context) error {
	err, _ := ctx.Value(cookieAuthErrorContextKey{}).(error)

	return err
}

// decodeRefreshCookie returns the decrypted refresh token, reporting whether
// one is present and decryptable.
func (m *CookieAuthMiddleware) decodeRefreshCookie(r *http.Request) (string, bool) {
	refreshCookie, err := r.Cookie(CookieRefreshName)
	if err != nil || refreshCookie.Value == "" {
		return "", false
	}

	refreshToken, err := m.cm.Decrypt(refreshCookie.Value)
	if err != nil || refreshToken == "" {
		return "", false
	}

	return refreshToken, true
}

// writeRefreshedCookies writes the rotated refresh + token cookies.
func (m *CookieAuthMiddleware) writeRefreshedCookies(
	w http.ResponseWriter, r *http.Request, oldRefresh string, resp *oidc.Token,
) {
	secure := isHTTPS(r)

	newRefresh := resp.RefreshToken
	if newRefresh == "" {
		newRefresh = oldRefresh // IdP did not rotate; reuse the old one
	}

	rc, err := m.cm.BuildRefreshCookie(newRefresh, resp.RefreshExpiresIn, secure)
	if err == nil && rc != nil {
		w.Header().Add("Set-Cookie", rc.String())
	}

	tc, err := m.cm.BuildTokenCookie(resp.AccessToken, resp.ExpiresIn, secure)
	if err == nil && tc != nil {
		w.Header().Add("Set-Cookie", tc.String())
	}
}

// injectBearer sets the Authorization header from the refreshed access token
// so the downstream AuthFunc sees it, and marks the request as a cookie
// session. The AuthFunc still validates the token.
func (m *CookieAuthMiddleware) injectBearer(r *http.Request, resp *oidc.Token) {
	if IsJWTFormat(resp.AccessToken) {
		r.Header.Set("Authorization", "Bearer "+resp.AccessToken)
		markCookieSession(r)
	}
}

// refreshSingleflight coalesces concurrent refresh attempts that share the
// same refresh_token into a single IdP round trip.
//
// The round trip belongs to all of those requests, not to the one that happened
// to start it: it runs detached from that request's cancellation (keeping its
// values, such as the trace), bounded by refreshTimeout, and every caller stops
// waiting when its own context ends. Otherwise one browser tab closing would
// fail the refresh for every other request coalesced onto it.
func (m *CookieAuthMiddleware) refreshSingleflight(
	ctx context.Context, refreshToken string,
) (*oidc.Token, error) {
	key := refreshToken // the token itself is unique per user/session

	result := m.sfg.DoChan(key, func() (any, error) {
		return m.refreshToken(context.WithoutCancel(ctx), refreshToken)
	})

	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("refresh token: %w", ctx.Err())
	case res := <-result:
		if res.Err != nil {
			return nil, fmt.Errorf("refresh token: %w", res.Err)
		}

		resp, ok := res.Val.(*oidc.Token)
		if !ok {
			return nil, errUnexpectedRefreshType
		}

		return resp, nil
	}
}

// refreshToken exchanges a refresh_token at the OIDC token endpoint.
func (m *CookieAuthMiddleware) refreshToken(ctx context.Context, refreshToken string) (*oidc.Token, error) {
	cctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()

	token, err := m.provider.Exchange(cctx, oidc.RefreshToken(refreshToken))
	if err != nil {
		return nil, fmt.Errorf("refresh: %w", err)
	}

	return token, nil
}

// isHTTPS reports whether the original client request arrived over TLS.
// Honors several forwarded headers injected by TLS-terminating proxies
// (Envoy Gateway, AWS ALB, CloudFront, nginx). Falls back to Forwarded
// RFC 7239 and finally defaults to true — in this project cookies are only
// used behind a TLS terminator, and marking them non-Secure would cause
// modern browsers to silently drop them on cross-site fetches.
func isHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}

	if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return true
	}

	if strings.EqualFold(r.Header.Get("X-Forwarded-Scheme"), "https") {
		return true
	}

	if strings.Contains(strings.ToLower(r.Header.Get("Forwarded")), "proto=https") {
		return true
	}

	// DEV_INSECURE_COOKIES=1 opts out for localhost development.
	return os.Getenv("DEV_INSECURE_COOKIES") != "1"
}

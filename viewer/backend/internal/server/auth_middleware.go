// Bearer token validation middleware for the server package.

package server

import (
	"context"

	"github.com/ti/common-go/dependencies/oidc"
	"github.com/ti/common-go/grpcmux/mux"
	"github.com/ti/common-go/log"
)

// NewAuthFunc returns the grpcmux AuthFunc for this backend.
//
// Token validation, the auth URI's claim access rules and the 401/403 mapping
// come from common-go's dependencies/oidc; verifier is the session verifier
// (NewSessionVerifier), so the audience a token must carry is agentbox's
// identifier. This wrapper adds two things: the cookie middleware's refresh
// error on the request log line, also for a rejected request, and the
// client_id of the access log, which is the viewer's OIDC client (provider)
// and not the audience the verifier checks.
//
// A nil verifier (dependencies.auth empty) admits every request as nobody:
// auth.v1 then answers as a guest and the view handlers refuse.
func NewAuthFunc(provider, verifier *oidc.Provider) func(ctx context.Context) (context.Context, error) {
	authenticate := verifier.AuthFunc()

	return func(ctx context.Context) (context.Context, error) {
		cookieAuthErr := cookieAuthErrorFromContext(ctx)
		if cookieAuthErr != nil {
			log.Inject(ctx, map[string]any{"cookie_refresh_error": cookieAuthErr.Error()})
		}

		ctx, err := authenticate(ctx)
		if err != nil || provider == nil {
			return ctx, err
		}

		if claims, ok := oidc.FromContext(ctx); ok {
			ctx = mux.NewAuthInfoContext(ctx, provider.AuthInfo(claims))
		}

		return ctx, nil
	}
}

package identity

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/grpc/metadata"

	"github.com/aws300/agentbox/backend/internal/core"
)

// MetadataPath is where the protected resource metadata (RFC 9728) is
// served. It must be reachable without a token.
const MetadataPath = "/.well-known/oauth-protected-resource"

// bearerToken extracts the token of an "Authorization: Bearer" value.
func bearerToken(values []string) (string, error) {
	if len(values) == 0 || values[0] == "" {
		return "", core.Unauthenticated("missing access token")
	}

	if len(values) > 1 {
		return "", core.Unauthenticated("more than one Authorization header")
	}

	scheme, token, ok := strings.Cut(values[0], " ")
	token = strings.TrimSpace(token)

	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t") {
		return "", core.Unauthenticated("the Authorization header must be a Bearer token")
	}

	return token, nil
}

// AuthFunc returns the function for grpcmux.WithAuthFunc. grpcmux calls it
// for gRPC and Connect calls, REST routes and handlers registered with
// Server.Handle; on each of them the Authorization header arrives as
// incoming metadata. On success the returned context carries the principal.
//
// grpcmux by default also turns ?access_token= into an Authorization header
// before this function runs. Build the server with
// grpcmux.WithoutQueryAccessToken(): agentbox never accepts a token in a URL.
func (v *Verifier) AuthFunc() func(ctx context.Context) (context.Context, error) {
	return func(ctx context.Context) (context.Context, error) {
		md, _ := metadata.FromIncomingContext(ctx)

		token, err := bearerToken(md.Get("authorization"))
		if err != nil {
			return ctx, err
		}

		p, err := v.Verify(ctx, token)
		if err != nil {
			return ctx, err
		}

		return core.WithPrincipal(ctx, p), nil
	}
}

// Middleware authenticates requests to handlers grpcmux does not
// authenticate: WebSocket upgrades registered with Server.HandleWebSocket and
// anything mounted outside grpcmux. It reads the Authorization header and
// nothing else; a token in the query string is ignored. next runs only with a
// verified principal in the request context.
func (v *Verifier) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, err := bearerToken(r.Header.Values("Authorization"))
		if err != nil {
			v.writeError(w, err)

			return
		}

		p, err := v.Verify(r.Context(), token)
		if err != nil {
			v.writeError(w, err)

			return
		}

		next.ServeHTTP(w, r.WithContext(core.WithPrincipal(r.Context(), p)))
	})
}

// ChallengeHeader is the WWW-Authenticate value sent with every 401: it
// points the client at the protected resource metadata (RFC 9728 §5.1).
func (v *Verifier) ChallengeHeader() string {
	return `Bearer resource_metadata="` + v.publicURL + MetadataPath + `"`
}

func (v *Verifier) writeError(w http.ResponseWriter, err error) {
	e := core.AsError(err)
	h := w.Header()

	if e.Code == core.CodeUnauthenticated {
		h.Set("WWW-Authenticate", v.ChallengeHeader())
	}

	if e.RetryAfter > 0 {
		h.Set("Retry-After", strconv.Itoa(int((e.RetryAfter+999_999_999)/1_000_000_000)))
	}

	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(e.HTTPStatus())

	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":    int(e.GRPCStatus().Code()),
		"message": e.Message,
	})
}

// Challenge adds the WWW-Authenticate header to every 401 response that
// passes through it and does not have one. grpcmux writes its own error
// responses, so this is how the header gets onto the paths it serves:
// install it with grpcmux.WithPreHTTPMiddleWares(v.Challenge), which puts it
// outside the authentication step.
//
// A native gRPC call reports UNAUTHENTICATED in the grpc-status trailer of
// an HTTP 200 response and gets no header.
func (v *Verifier) Challenge(next http.Handler) http.Handler {
	header := v.ChallengeHeader()

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&challengeWriter{ResponseWriter: w, header: header}, r)
	})
}

// challengeWriter sets the challenge when the status turns out to be 401.
type challengeWriter struct {
	http.ResponseWriter

	header string
}

// WriteHeader implements http.ResponseWriter.
func (w *challengeWriter) WriteHeader(status int) {
	if status == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "" {
		w.Header().Set("WWW-Authenticate", w.header)
	}

	w.ResponseWriter.WriteHeader(status)
}

// Flush implements http.Flusher, which streaming responses rely on.
func (w *challengeWriter) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Hijack implements http.Hijacker for handlers that take over the connection.
func (w *challengeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, fmt.Errorf("hijack: %w", err)
	}

	return conn, rw, nil
}

// Unwrap lets http.ResponseController reach the underlying writer (deadlines).
func (w *challengeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// resourceMetadata is the RFC 9728 protected resource metadata document.
type resourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers"`
	ScopesSupported        []string `json:"scopes_supported"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
}

// MetadataHandler serves the protected resource metadata (RFC 9728) at
// MetadataPath: the resource identifier, the registered issuers as
// authorization servers, the scopes and "header" as the only bearer method.
// Mount it without authentication.
func (v *Verifier) MetadataHandler() http.Handler {
	body, err := json.Marshal(resourceMetadata{
		Resource:             v.publicURL,
		AuthorizationServers: append([]string(nil), v.order...),
		ScopesSupported: []string{
			core.ScopeBoxUse, core.ScopeBrowserUse, core.ScopeBrowserCDP, core.ScopeBrowserView,
			core.ScopeSearchUse, core.ScopeToolsetUse, core.ScopeAgentUse,
		},
		BearerMethodsSupported: []string{"header"},
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)

			return
		}

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = w.Write(body)
	})
}

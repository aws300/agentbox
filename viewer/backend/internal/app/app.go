// Package app wires the viewer backend: one grpcmux server that serves
// auth.v1.AuthService (the sign-in) and viewer.v1.ViewerService (the view
// page's API). cmd/server runs it; the integration tests drive the same
// server, so what they exercise is what is deployed.
//
// Ports:
//
//	HTTP    :8080  Connect, gRPC-Web, gRPC (h2c) and REST (/v1/...), /healthz, /readyz
//	gRPC    :8081  native gRPC, grpc.health.v1; carries no session, so the view methods refuse
//	metrics :9090  Prometheus /metrics
//
// A request on the HTTP port passes, outermost first (common-go's grpcmux,
// with this backend's own steps marked *):
//
//	[tracing span] -> *browser guard (no-store, same-origin) -> *session
//	cookie to Bearer -> CORS -> request id + access log + panic recovery ->
//	rate limit (ip rules) -> *AuthFunc -> rate limit (subject rules) -> route
//	(Connect procedure, REST route, or 404) -> protovalidate -> metrics ->
//	deadline -> panic recovery -> handler
package app

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/ti/common-go/grpcmux"
	"github.com/ti/common-go/grpcmux/mux"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/aws300/agentbox/viewer/backend/internal/dependencies"
	"github.com/aws300/agentbox/viewer/backend/internal/server"
	"github.com/aws300/agentbox/viewer/backend/internal/view"
)

var (
	errLogBody = errors.New("apis.logBody must stay off: the access log would record the Live View address " +
		"of ConfirmView's answer")
	errNoCookies = errors.New("a cookie manager is required when dependencies.auth is set")
)

// Config is the file configuration (configs/config.yaml). Environment
// variables override it.
type Config struct {
	// Apis are the listeners and the platform features configured per
	// deployment: rateLimit, timeouts, reflection, cors, tracing.
	Apis grpcmux.Config
	// Log.Level is debug, info, warn or error. A change to it in the config
	// source is applied without a restart.
	Log struct {
		Level string
	}
	// Agentbox is how agentbox's internal listener is reached and what
	// agentbox is called in access tokens.
	Agentbox     view.Config `yaml:"agentbox"`
	Dependencies dependencies.Dependencies
}

// DefaultConfig is the configuration before the file is read: the log level
// is info when the file does not name one (common-go's own default is debug).
func DefaultConfig() Config {
	var cfg Config

	cfg.Log.Level = "info"

	return cfg
}

// New builds the server. cookies holds the sessions
// (server.NewCookieManagerFromEnv). opts are applied last, so a test can
// move the listeners or supply keys. Call Run on the result.
//
// It fails on a configuration that cannot work or must not run: a client
// certificate that cannot be read, a sign-in without the audience its tokens
// must carry, body logging switched on.
func New(
	_ context.Context, cfg *Config, cookies *server.CookieManager, opts ...Option,
) (*grpcmux.Server, error) {
	keepErrorBodyFormat()

	settings := newSettings(opts)

	if cfg.Apis.LogBody {
		return nil, errLogBody
	}

	// Nil when dependencies.auth is empty. There is no guest mode for views:
	// the sign-in RPCs answer UNIMPLEMENTED and the view methods refuse. A
	// configured provider that could not be initialized never gets here,
	// config.Init fails first.
	provider := cfg.Dependencies.Auth
	if provider != nil && cookies == nil {
		return nil, errNoCookies
	}

	verifier, err := server.NewSessionVerifier(provider, cfg.Agentbox.Resource, settings.verifier...)
	if err != nil {
		return nil, err
	}

	client := settings.client
	if client == nil {
		client, err = view.NewClient(cfg.Agentbox)
		if err != nil {
			return nil, err
		}
	}

	preHTTP := []func(http.Handler) http.Handler{server.BrowserGuard}
	if cookieAuth := server.NewCookieAuthMiddleware(cookies, provider, verifier); cookieAuth != nil {
		// Before the AuthFunc, so that it sees the Bearer header the
		// middleware derives from the session cookies.
		preHTTP = append(preHTTP, cookieAuth.Wrap)
	}

	serverOpts := []grpcmux.Option{
		grpcmux.WithConfig(&cfg.Apis),
		// Connect and REST JSON use the proto3 JSON names (lowerCamelCase),
		// which is what the page is written against. This is part of the
		// API, not a deployment choice, so it is not left to the config. The
		// same goes for the options below.
		grpcmux.WithUseCamelCase(),
		// REST routes from the google.api.http annotations of every service
		// registered below. It also turns on "@type" in the details of JSON
		// error bodies and HTTP 404 for unrouted paths.
		grpcmux.WithREST(),
		// A request the middleware rejects (authentication, rate limit) is
		// answered in the protocol of the caller.
		grpcmux.WithProtocolErrors(),
		grpcmux.WithoutMethodOverride(),
		// A token in a URL ends up in access logs and Referer headers.
		grpcmux.WithoutQueryAccessToken(),
		grpcmux.WithAuthFunc(server.NewAuthFunc(provider, verifier)),
		// Exact methods: the sign-in RPCs must work without a token. Probes
		// and gRPC health never need an entry. No method of ViewerService is
		// ever listed here.
		grpcmux.WithNoAuthMethods(
			"/auth.v1.AuthService/Authorize",
			"/auth.v1.AuthService/Token",
			"/auth.v1.AuthService/Logout",
		),
		// The buckets of apis.rateLimit: in Redis when dependencies.redis is
		// set (limits hold across replicas), in process memory otherwise.
		grpcmux.WithRateLimitStore(cfg.Dependencies.Redis.RateLimiter()),
		grpcmux.WithPreHTTPMiddleWares(preHTTP...),
	}

	gs := grpcmux.NewServer(append(serverOpts, settings.server...)...)

	server.RegisterAuthService(gs, server.AuthOptions{
		Provider: provider, Verifier: verifier, Cookies: cookies, Resource: cfg.Agentbox.Resource,
	})
	view.Register(gs, view.NewService(view.Options{
		Client:         client,
		AuthConfigured: provider != nil,
		SessionToken:   server.SessionToken,
	}))

	return gs, nil
}

// keepErrorBodyFormat pins the body of errors answered as plain JSON (a REST
// call that fails, and a Connect unary call the HTTP middleware rejects
// before it reaches connect-go: a rejected token) to
// {"error","error_code","error_description"}, followed by "details" when the
// status has any.
//
// Those bodies are written with the server's JSON naming, so switching Connect
// JSON to lowerCamelCase would also rename two of their keys. Clients parse
// them, hence the format stays what it has always been. The option is
// process-wide in common-go, which is why it is set once.
var keepErrorBodyFormat = sync.OnceFunc(func() {
	mux.SetDefaultOptions(mux.WithErrorBodyBuilder(func(st *status.Status, code string) proto.Message {
		// A Struct is marshalled with its keys as they are, whatever the
		// naming of generated messages.
		body, err := structpb.NewStruct(map[string]any{
			"error":             code,
			"error_code":        int(st.Code()),
			"error_description": st.Message(),
		})
		if err != nil {
			return &mux.Error{Error: code, ErrorCode: int32(st.Code()), ErrorDescription: st.Message()}
		}

		return body
	}))
})

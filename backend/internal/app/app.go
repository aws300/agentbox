// Package app wires agentbox: token verification, authorization, the state
// store, the two downstream identity carriers, the six capabilities and every
// entrance, on one common-go grpcmux server. cmd/server runs it.
//
// Ports:
//
//	HTTP     :8080  MCP, Connect, gRPC-Web, REST, A2A, the WebSocket proxies,
//	                the relay's public keys, /healthz, /readyz
//	gRPC     :8081  native gRPC for agentbox.v1, grpc.health.v1
//	metrics  :9090  Prometheus /metrics
//	internal :8443  ViewService over mutual TLS (optional; never routed publicly)
//
// Where a request is authenticated:
//
//   - agentbox.v1 over gRPC, Connect and REST: grpcmux calls the verifier's
//     AuthFunc. The bidirectional streams (BoxService.Shell and
//     ExecuteCommandStream) are also served as Connect over WebSocket, where
//     a browser sends the Authorization header in the first message: the
//     same AuthFunc, before anything of the call runs.
//   - /mcp, /mcp/toolsets, /a2a: the verifier's HTTP middleware, which answers
//     401 with the RFC 9728 challenge. An A2A agent card is public.
//   - The CDP proxy and the sandbox domain: a bearer token when the client
//     sends one, otherwise a one-time ticket redeemed by the handler.
//   - The E2B data plane on the sandbox domain (envd at port 49983, and a
//     port with a traffic token): a per-sandbox token issued by the E2B
//     control plane to a verified principal (entry/e2b.DataPlane).
//   - /.well-known/oauth-protected-resource and /relay/*: public metadata.
//
// A token in a query string is never accepted as identity.
package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ti/common-go/graceful"
	"github.com/ti/common-go/grpcmux"
	"google.golang.org/grpc/metadata"

	"github.com/aws300/agentbox/backend/internal/audit"
	"github.com/aws300/agentbox/backend/internal/authz"
	"github.com/aws300/agentbox/backend/internal/awscreds"
	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/dependencies"
	"github.com/aws300/agentbox/backend/internal/entry/a2a"
	"github.com/aws300/agentbox/backend/internal/entry/e2b"
	"github.com/aws300/agentbox/backend/internal/entry/mcp"
	"github.com/aws300/agentbox/backend/internal/entry/ports"
	"github.com/aws300/agentbox/backend/internal/identity"
	"github.com/aws300/agentbox/backend/internal/relay"
	"github.com/aws300/agentbox/backend/internal/state"
	"github.com/aws300/agentbox/backend/internal/tools/agent"
	"github.com/aws300/agentbox/backend/internal/tools/box"
	"github.com/aws300/agentbox/backend/internal/tools/box/codeinterpreter"
	"github.com/aws300/agentbox/backend/internal/tools/box/runtime"
	"github.com/aws300/agentbox/backend/internal/tools/browser"
	"github.com/aws300/agentbox/backend/internal/tools/search"
	"github.com/aws300/agentbox/backend/internal/tools/toolset"
	"github.com/aws300/agentbox/backend/internal/wsgrant"
)

// runtimeOptions are added to the Runtime v2 backend. Always empty outside
// tests, which use it to run the boxd mode against a local daemon.
var runtimeOptions []runtime.Option

// boxHandlerOptions are added to the BoxService handler. Always empty outside
// tests, which use it to shorten the limits of the bidirectional streams.
var boxHandlerOptions []box.HandlerOption

// drainStreamsGrace is how long after the server began to drain a stream that
// has not ended by itself is ended with UNAVAILABLE.
const drainStreamsGrace = 2 * time.Second

// browserReapInterval is how often expired and stuck browsers are looked for.
const browserReapInterval = 30 * time.Second

// Config is the listener configuration (configs/config.yaml), read by
// common-go. What agentbox trusts and offers is in the separate declarative
// file loaded by internal/config.
type Config struct {
	// Apis are the listeners and the platform features: timeouts,
	// reflection, CORS, tracing.
	Apis grpcmux.Config
	// Log.Level is debug, info, warn or error.
	Log struct {
		Level string
	}
	Dependencies dependencies.Dependencies
}

// DefaultConfig is the configuration before the file is read.
func DefaultConfig() Config {
	var cfg Config

	cfg.Log.Level = "info"

	return cfg
}

// New builds the server from the listener configuration and the declarative
// agentbox configuration. opts are applied last, so a test can move the
// listeners. Call Run on the result.
//
// It fails rather than start degraded: an issuer whose keys cannot be loaded,
// a policy that does not parse, a signing key that cannot be read.
func New(ctx context.Context, cfg *Config, ab *config.Config, opts ...grpcmux.Option) (*grpcmux.Server, error) {
	store := newStore(cfg)

	auditor := audit.New(ab)

	authorizer, err := authz.New(ab, auditor)
	if err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}

	verifier, err := identity.New(ctx, ab, store)
	if err != nil {
		return nil, fmt.Errorf("issuers: %w", err)
	}

	signer, err := relay.SignerFromConfig(ctx, ab)
	if err != nil {
		return nil, fmt.Errorf("relay signer: %w", err)
	}

	relayer, err := relay.New(ctx, ab, signer)
	if err != nil {
		return nil, fmt.Errorf("relay: %w", err)
	}

	sessions, err := awscreds.New(ctx, ab, relayer, auditor)
	if err != nil {
		return nil, fmt.Errorf("aws sessions: %w", err)
	}

	// The six capabilities. Each depends on the core contracts only.
	boxes := box.NewService(ab, store, authorizer, sessions, auditor, map[string]box.Backend{
		config.BackendCodeInterpreter: codeinterpreter.New(),
		config.BackendRuntime:         runtime.New(relayer, runtimeOptions...),
	}, boxOptions(ab, store)...)
	// A mounted box that is being ended is flushed in the background; on a
	// shutdown the step is given up for another replica to take over.
	graceful.AddCloser(boxes.Close)
	boxTickets := box.NewTickets(ab, store, authorizer)
	browsers := browser.NewService(ab, store, authorizer, sessions, auditor)
	searcher := search.NewService(ab, store, authorizer, sessions, auditor)
	toolsets := toolset.NewService(ab, authorizer, relayer, store, auditor)
	agents := agent.NewService(ab, authorizer, sessions, relayer, store, auditor)

	mcpHandler := mcp.NewHandler(ab, []core.ToolProvider{boxes, browsers, searcher, agents})

	err = validateTools(ctx, mcpHandler)
	if err != nil {
		return nil, err
	}

	// CDP connections are hijacked: the HTTP server does not end them when
	// it shuts down. Ending them here sends each client a close frame and
	// frees the browser's connection lease for another replica. The browsers
	// themselves keep running.
	graceful.AddCloser(browsers.Close)

	a2aHandler := a2a.NewHandler(agents, ab, store)
	graceful.AddCloser(func(context.Context) error {
		a2aHandler.Close()

		return nil
	})

	sandbox := newSandbox(ab, store, authorizer, verifier, boxes)

	gs := grpcmux.NewServer(append([]grpcmux.Option{
		grpcmux.WithConfig(&cfg.Apis),
		// The bidirectional streams of agentbox.v1 as Connect over WebSocket,
		// for browsers. Pages of other origins are refused unless
		// apis.webSocket.allowedOrigins lists them.
		grpcmux.WithConnectWebSocket(webSocketConfig(cfg)),
		// Connect and REST JSON use the proto3 JSON names (lowerCamelCase).
		grpcmux.WithUseCamelCase(),
		// REST routes from the google.api.http annotations.
		grpcmux.WithREST(),
		grpcmux.WithProtocolErrors(),
		grpcmux.WithDrainStreams(drainStreamsGrace),
		grpcmux.WithoutMethodOverride(),
		grpcmux.WithAuthFunc(withRequestID(verifier.AuthFunc())),
		// Identity comes from the Authorization header only. Without this
		// option grpcmux would promote ?access_token= to a bearer token.
		grpcmux.WithoutQueryAccessToken(),
		// These paths authenticate themselves (see the package comment) or
		// are public metadata.
		grpcmux.WithNoAuthPrefixes(identity.MetadataPath, "/relay/", "/mcp", a2a.PathPrefix),
		// Adds the RFC 9728 challenge to the 401s grpcmux writes itself, and
		// sends requests for the sandbox domain to their own handlers before
		// anything of the main domain can see them. Last, an oversized REST
		// body is answered 413 instead of grpcmux's 429.
		grpcmux.WithPreHTTPMiddleWares(verifier.Challenge, sandbox.route,
			restBodyLimit(cfg.Apis.MaxRequestBodyBytes)),
	}, opts...)...)

	gs.AddHealthChecker(store.Ping)

	box.Register(gs, boxes, boxTickets, boxHandlerOptions...)
	browser.Register(gs, browsers)
	search.Register(gs, searcher)
	toolset.Register(gs, toolsets)
	agent.Register(gs, agents)

	gs.Handle(identity.MetadataPath, verifier.MetadataHandler())

	discovery, jwks := relayer.Paths()
	gs.Handle(discovery, relayer.Handler())
	gs.Handle(jwks, relayer.Handler())

	gs.Handle("/mcp", requestID(verifier.Middleware(mcpHandler)))
	gs.Handle("/mcp/boxes/{box_id}", requestID(verifier.Middleware(mcpHandler)))
	gs.Handle("/mcp/toolsets/{name}", requestID(verifier.Middleware(toolsets.Handler())))
	gs.Handle(a2a.PathPrefix, requestID(publicCards(verifier.Middleware(a2aHandler), a2aHandler)))

	// A WebSocket route bypasses grpcmux's middleware, so the CDP proxy
	// authenticates itself: a bearer token, or a one-time ticket. It is the
	// only such route. Every other upgrade goes on to the main handler: one
	// for a sandbox host is taken by sandbox.route above, one for a
	// bidirectional procedure of agentbox.v1 is a Connect call, and anything
	// else is refused like any other request. A catch-all here would take
	// the Connect calls away.
	gs.HandleWebSocket("/v1/browsers/{browser_id}/cdp", optionalBearer(verifier, browsers.CDPHandler()))

	err = startInternal(ctx, ab, verifier, browsers)
	if err != nil {
		return nil, fmt.Errorf("internal listener: %w", err)
	}

	startReapers(ctx, boxes, browsers)

	return gs, nil
}

// webSocketConfig is the configuration of Connect over WebSocket: the block
// apis.webSocket of config.yaml when there is one, otherwise the default,
// which accepts a page of the server's own host and clients that are not
// browsers.
func webSocketConfig(cfg *Config) grpcmux.WebSocketConfig {
	if cfg.Apis.WebSocket != nil {
		return *cfg.Apis.WebSocket
	}

	return grpcmux.WebSocketConfig{}
}

// newStore picks the state store: Redis when dependencies.redis is set,
// process memory otherwise (one replica only).
//
//nolint:ireturn // which store it is depends on the configuration
func newStore(cfg *Config) core.Store {
	if cfg.Dependencies.Redis == nil {
		return state.NewMemory()
	}

	return state.NewRedis(cfg.Dependencies.Redis.Client())
}

// boxOptions turns the workspace grants on when an environment has a
// workspace. Without one a creation that carries a grant is refused.
func boxOptions(ab *config.Config, store core.Store) []box.Option {
	for i := range ab.Environments {
		if ab.Environments[i].Workspace.Enabled {
			return []box.Option{box.WithWorkspaceGrants(wsgrant.New(ab, store))}
		}
	}

	return nil
}

// validateTools fails the start when two capabilities offer a tool of the same
// name or a tool is malformed, on the general endpoint and on a bound one.
func validateTools(ctx context.Context, h *mcp.Handler) error {
	all := &core.Principal{
		IssuerName: "startup",
		Kind:       core.KindUser,
		OwnerKey:   "startup",
		Scopes: []string{
			core.ScopeBoxUse, core.ScopeBrowserUse, core.ScopeBrowserCDP, core.ScopeBrowserView,
			core.ScopeSearchUse, core.ScopeToolsetUse, core.ScopeAgentUse,
		},
		ExpiresAt: time.Now().Add(time.Minute),
	}

	err := h.Validate(ctx, all, core.Binding{}, core.Binding{BoxID: "startup"})
	if err != nil {
		return fmt.Errorf("mcp tools: %w", err)
	}

	return nil
}

// startReapers runs the background reconciliation of boxes and browsers until
// the process shuts down. Replicas share the work through a lease in the
// store.
func startReapers(ctx context.Context, boxes *box.Service, browsers *browser.Service) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))

	graceful.AddCloser(func(context.Context) error {
		cancel()

		return nil
	})

	go func() { _ = box.NewReaper(boxes).Run(ctx) }()
	go func() { _ = browser.NewReaper(browsers, browserReapInterval).Run(ctx) }()
}

// requestIDHeader and requestIDTag are where grpcmux puts the id it assigns to
// every request: a header on the HTTP request, a metadata key for RPCs.
const (
	requestIDHeader = "x-request-id"
	requestIDTag    = "request_id"
)

// withRequestID copies grpcmux's request id into the context the capabilities
// read it from, so that an audit record and the access log line of one call
// carry the same id.
func withRequestID(auth func(context.Context) (context.Context, error)) func(context.Context) (context.Context, error) {
	return func(ctx context.Context) (context.Context, error) {
		if md, ok := metadata.FromIncomingContext(ctx); ok {
			if ids := md.Get(requestIDTag); len(ids) > 0 {
				ctx = core.WithRequestID(ctx, ids[0])
			}
		}

		return auth(ctx)
	}
}

// requestID is withRequestID for the plain HTTP entrances.
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id := r.Header.Get(requestIDHeader); id != "" {
			r = r.WithContext(core.WithRequestID(r.Context(), id))
		}

		next.ServeHTTP(w, r)
	})
}

// optionalBearer verifies the access token when the request carries one and
// lets the request through untouched when it does not: the handler then
// requires a one-time ticket. A bad token is refused, never ignored.
func optionalBearer(v *identity.Verifier, next http.Handler) http.Handler {
	verified := v.Middleware(next)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			verified.ServeHTTP(w, r)

			return
		}

		next.ServeHTTP(w, r)
	})
}

// publicCards serves A2A agent cards without a token (a client reads the card
// to learn where to get one) and everything else through authenticated.
func publicCards(authenticated, cards http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a2a.IsCard(r) {
			cards.ServeHTTP(w, r)

			return
		}

		authenticated.ServeHTTP(w, r)
	})
}

// ticketRedeemer adapts box.RedeemTicket to the port proxy: a ticket only
// counts for the box and the port of the address it arrived on.
type ticketRedeemer struct {
	store core.Store
}

// Redeem implements ports.TicketRedeemer.
func (t ticketRedeemer) Redeem(ctx context.Context, ticket, purpose, boxID string, port int) (*core.Principal, error) {
	b, err := box.RedeemTicket(ctx, t.store, ticket, purpose)
	if err != nil {
		return nil, fmt.Errorf("redeem ticket: %w", err)
	}

	if b.BoxID != boxID || b.Port != port {
		return nil, core.Unauthenticated("invalid or expired ticket")
	}

	return b.Principal(), nil
}

// sandbox serves the sandbox hosts: ports inside boxes at
// <port>-<box id>.<domain> or <port>-<box id><suffix>, and the E2B control
// plane at api.<domain>. What a box serves is untrusted web content, which is
// why it has host names of its own and is separated here, before any route of
// the main domain.
//
// With the E2B layer on, two more kinds of request exist on the port hosts,
// both authenticated by a per-sandbox token instead of a JWT, a ticket or a
// session (entry/e2b.DataPlane): envd at port 49983, which is the daemon of
// the box and is reachable in no other way, and a declared port with a
// traffic access token.
type sandbox struct {
	hosts config.HostPattern
	// e2bHost is api.<sandbox domain>, or "" without a sandbox domain.
	e2bHost string
	ports   http.Handler
	e2b     http.Handler
	// data, envd and traffic are nil unless the E2B layer is on.
	data    *e2b.DataPlane
	envd    http.Handler
	traffic http.Handler
}

func newSandbox(
	ab *config.Config, store core.Store, authorizer core.Authorizer, v *identity.Verifier, boxes box.API,
) *sandbox {
	s := &sandbox{hosts: ab.Server.SandboxHosts()}
	if !s.hosts.Enabled() {
		return s
	}

	portHosts := ports.NewHostHandler(boxes, ticketRedeemer{store: store}, s.hosts,
		ports.WithSessions(store), ports.WithFrameAncestors(ab.Server.SandboxFrameAncestors))
	s.ports = optionalBearer(v, portHosts)

	if ab.Server.SandboxDomain != "" {
		s.e2bHost = "api." + strings.ToLower(strings.Trim(ab.Server.SandboxDomain, "."))
	}

	if ab.E2B.Enabled && s.e2bHost != "" {
		// The E2B SDK may present the JWT in its API key header. It is moved
		// to Authorization and then verified like any other access token; an
		// API key is never an identity.
		s.e2b = e2b.BearerFromE2BHeaders(v.Middleware(
			e2b.NewHandler(ab, boxes, e2b.WithStore(store), e2b.WithAuthorizer(authorizer))))

		// The data plane checks its own tokens, so neither handler sits
		// behind the verifier: the SDK's Authorization header on an envd
		// host names the envd user, it is not a bearer token.
		s.data = e2b.NewDataPlane(ab, boxes, store)
		s.envd = s.data.Envd()
		s.traffic = s.data.Traffic(portHosts)
	}

	return s
}

// handler returns the handler for a request to a sandbox host, or nil when
// the request is for the main domain. Every host the pattern covers goes to
// the ports handler, which answers 404 unless the host names a port of a box
// exactly.
func (s *sandbox) handler(r *http.Request) http.Handler {
	if !s.hosts.Covers(r.Host) {
		return nil
	}

	if s.e2bHost != "" {
		host := strings.ToLower(r.Host)
		if i := strings.LastIndexByte(host, ':'); i > 0 {
			host = host[:i]
		}

		if host == s.e2bHost {
			if s.e2b == nil {
				return http.NotFoundHandler()
			}

			return s.e2b
		}
	}

	if s.data != nil {
		switch {
		case s.data.IsEnvd(r):
			return s.envd
		case e2b.HasTrafficToken(r):
			return s.traffic
		}
	}

	return s.ports
}

// route is the HTTP middleware.
func (s *sandbox) route(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := s.handler(r); h != nil {
			h.ServeHTTP(w, r)

			return
		}

		next.ServeHTTP(w, r)
	})
}

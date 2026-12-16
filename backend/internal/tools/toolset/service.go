// Package toolset exposes AgentCore Gateways as named MCP endpoints of
// agentbox (docs/architecture.zh.md §6.4).
//
// An agent calls POST /mcp/toolsets/{name} with its own access token. agentbox
// verifies it, checks toolset:call, and forwards the MCP request to the
// gateway registered under that name with a relay token minted for that
// gateway only (§5.7, layer 2). The gateway's Policy engine then decides
// again on every tool call, reading the claims of the relay token as tags.
//
// What this package guarantees:
//
//   - Only an address from the configuration is ever called. Nothing in a
//     request selects or changes it, and redirects are not followed.
//   - The gateway never sees the agent's token: of the caller's headers only
//     the MCP transport headers are forwarded.
//   - The agent never sees the gateway: its address, its WWW-Authenticate
//     challenge and its error pages are not passed back.
//   - The relay token is never logged or audited; the audit record names its
//     audience.
package toolset

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	// PathPrefix is where the toolset endpoints live: PathPrefix + name.
	PathPrefix = "/mcp/toolsets/"

	// PolicySessionHeader carries the policy session id to the gateway
	// (reference/sources/aws-agentcore-devguide/policy-session-based-temporal.md).
	// The gateway accepts 1 to 128 characters of [A-Za-z0-9-] and binds the
	// session to the authenticated caller.
	PolicySessionHeader = "x-amzn-bedrock-agentcore-policy-session-id"

	// policySessionTTL is the gateway's idle timeout of a policy session (same
	// page): after it the gateway has forgotten the session, so agentbox
	// forgets the id too and starts a new one.
	policySessionTTL = 24 * time.Hour

	defaultMaxRequestBytes  = 4 << 20
	defaultMaxResponseBytes = 64 << 20
	defaultTimeout          = 15 * time.Minute
)

// Option configures a Service.
type Option func(*Service)

// WithHTTPClient replaces the client used to reach gateways. Redirects are
// never followed whatever the client's own policy is.
func WithHTTPClient(c *http.Client) Option {
	return func(s *Service) { s.client = noRedirects(c) }
}

// WithLogger sets the logger. Default: slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(s *Service) { s.log = l }
}

// WithClock sets the clock of audit records.
func WithClock(now func() time.Time) Option {
	return func(s *Service) { s.now = now }
}

// WithLimits bounds one call: the request body, the response body and the
// total duration including a streamed response. A zero value keeps the
// default (4 MiB, 64 MiB, 15 minutes).
func WithLimits(maxRequestBytes, maxResponseBytes int64, timeout time.Duration) Option {
	return func(s *Service) {
		if maxRequestBytes > 0 {
			s.maxRequest = maxRequestBytes
		}

		if maxResponseBytes > 0 {
			s.maxResponse = maxResponseBytes
		}

		if timeout > 0 {
			s.timeout = timeout
		}
	}
}

// target is a registered gateway.
type target struct {
	name          string
	description   string
	url           *url.URL
	audience      string
	attributes    []string
	policySession bool
}

// Service proxies MCP requests to the registered gateways.
type Service struct {
	targets map[string]*target
	order   []string

	authz   core.Authorizer
	relay   core.Relay
	store   core.Store
	auditor core.Auditor

	client      *http.Client
	log         *slog.Logger
	now         func() time.Time
	maxRequest  int64
	maxResponse int64
	timeout     time.Duration
}

// NewService returns the toolset capability for the toolsets of cfg, which is
// expected to be validated (config.Load). A toolset whose address does not
// parse is left out and logged; it then answers as an unknown toolset.
func NewService(
	cfg *config.Config, authz core.Authorizer, relay core.Relay, store core.Store, auditor core.Auditor,
	opts ...Option,
) *Service {
	s := &Service{
		targets:     map[string]*target{},
		authz:       authz,
		relay:       relay,
		store:       store,
		auditor:     auditor,
		client:      noRedirects(&http.Client{Transport: newTransport()}),
		log:         slog.Default(),
		now:         time.Now,
		maxRequest:  defaultMaxRequestBytes,
		maxResponse: defaultMaxResponseBytes,
		timeout:     defaultTimeout,
	}

	for _, opt := range opts {
		opt(s)
	}

	for i := range cfg.Toolsets {
		t := &cfg.Toolsets[i]

		u, err := url.Parse(t.URL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			// The address itself stays out of the log line on purpose.
			s.log.Error("toolset: the configured address is not an http(s) URL; the toolset is disabled", "toolset", t.Name)

			continue
		}

		s.targets[t.Name] = &target{
			name:          t.Name,
			description:   t.Description,
			url:           u,
			audience:      t.Audience,
			attributes:    append([]string(nil), t.Attributes...),
			policySession: t.PolicySession,
		}
		s.order = append(s.order, t.Name)
	}

	return s
}

// Info is the public description of a toolset. It has no address.
type Info struct {
	Name        string
	Description string
	// MCPPath is the path of the toolset's MCP endpoint on agentbox.
	MCPPath string
}

// List returns the toolsets the principal in ctx may call, in configuration
// order. It filters with the policy; every call is checked again.
func (s *Service) List(ctx context.Context) ([]Info, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]Info, 0, len(s.order))

	for _, name := range s.order {
		t := s.targets[name]
		if !s.authz.Allowed(ctx, p, core.ActionToolsetCall, resource(t.name, "")) {
			continue
		}

		out = append(out, Info{Name: t.name, Description: t.description, MCPPath: PathPrefix + t.name})
	}

	return out, nil
}

func resource(name, ref string) core.Resource {
	return core.Resource{Type: core.ResourceToolset, ID: name, Ref: ref}
}

// policySessionID returns the policy session id of (principal, toolset),
// creating it on first use. The id is generated by agentbox, kept in the
// store only, and never comes from or goes to the caller. Each use extends
// it, matching the gateway's idle timeout.
//
// It is one session per principal and toolset ("per-user" in the AWS guide),
// because a stateless MCP proxy has no conversation to scope it to.
func (s *Service) policySessionID(ctx context.Context, p *core.Principal, t *target) (string, error) {
	key := policySessionKey(p.OwnerKey, t.name)

	cur, err := s.store.PeekOnce(ctx, key)

	switch {
	case err == nil && validSessionID(string(cur)):
		id := string(cur)

		// Extend the lifetime. Failing to do so is not worth failing the call.
		_ = s.store.PutOnce(ctx, key, cur, policySessionTTL)

		return id, nil
	case err != nil && !core.IsCode(err, core.CodeNotFound):
		return "", core.AsError(err)
	}

	id := core.NewID()

	err = s.store.PutOnce(ctx, key, []byte(id), policySessionTTL)
	if err != nil {
		return "", core.AsError(err)
	}

	// Two first calls may race; both then use whichever id was stored last.
	cur, err = s.store.PeekOnce(ctx, key)
	if err == nil && validSessionID(string(cur)) {
		return string(cur), nil
	}

	return id, nil
}

// renewPolicySession replaces the policy session id ended of (principal,
// toolset) with a new one and returns the id to use. When another call has
// already replaced it, that call's id is returned, so that concurrent calls
// converge on one session.
func (s *Service) renewPolicySession(ctx context.Context, p *core.Principal, t *target, ended string) (string, error) {
	key := policySessionKey(p.OwnerKey, t.name)

	cur, err := s.store.PeekOnce(ctx, key)
	if err == nil && validSessionID(string(cur)) && string(cur) != ended {
		return string(cur), nil
	}

	if err != nil && !core.IsCode(err, core.CodeNotFound) {
		return "", core.AsError(err)
	}

	id := core.NewID()

	err = s.store.PutOnce(ctx, key, []byte(id), policySessionTTL)
	if err != nil {
		return "", core.AsError(err)
	}

	return id, nil
}

func policySessionKey(ownerKey, toolset string) string {
	sum := sha256.Sum256([]byte("toolset-policy-session\x00" + ownerKey + "\x00" + toolset))

	return "toolset:psid:" + hex.EncodeToString(sum[:])
}

func validSessionID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}

	for _, c := range id {
		ok := c == '-' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !ok {
			return false
		}
	}

	return true
}

// audit records the downstream call. The decision itself is recorded by the
// authorizer. The relay token is not part of the record; its audience is.
func (s *Service) audit(ctx context.Context, p *core.Principal, t *target, ref, outcome, reason, awsRequestID string) {
	if s.auditor == nil {
		return
	}

	s.auditor.Record(ctx, core.AuditEvent{
		Time:         s.now(),
		RequestID:    core.RequestID(ctx),
		Principal:    p,
		Action:       core.ActionToolsetCall,
		Resource:     resource(t.name, ref),
		Outcome:      outcome,
		Reason:       reason,
		AWSTarget:    t.audience,
		AWSRequestID: awsRequestID,
	})
}

func newTransport() *http.Transport {
	return &http.Transport{
		// The gateway address is fixed by the administrator; an environment
		// proxy is still honoured, as for every other outbound call.
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
		// The response is relayed as it arrives; transparent decompression
		// would only add buffering.
		DisableCompression: true,
	}
}

// noRedirects returns a copy of c that hands a redirect back as the response
// instead of following it: a gateway (or anything in front of it) must not be
// able to send a relay token to another host.
func noRedirects(c *http.Client) *http.Client {
	cp := *c
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// The call's own deadline bounds it, including the streamed body.
	cp.Timeout = 0

	return &cp
}

// mentioned reports whether text names the gateway's host, in which case it
// must not be shown to the caller.
func (t *target) mentioned(text string) bool {
	low := strings.ToLower(text)

	return strings.Contains(low, strings.ToLower(t.url.Host)) ||
		strings.Contains(low, strings.ToLower(t.url.Hostname()))
}

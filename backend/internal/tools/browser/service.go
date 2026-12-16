// Package browser is the browser capability: cloud browser sessions on Amazon
// Bedrock AgentCore Browser (docs/architecture.zh.md §6.2).
//
// agentbox has no click or type tools. An agent drives the browser with its
// own CDP client through agentbox's WebSocket proxy; a person watches and
// takes over through Live View. What this package guards:
//
//   - The AWS automation address and its signature never leave agentbox. The
//     address handed out is the proxy's, and it carries no credential. A
//     client that cannot send an Authorization header uses a one-time ticket,
//     of which only a digest is stored.
//
//   - One CDP connection per browser across all replicas, held by a lease in
//     the store. A connection ends when the lease is lost, when the browser
//     stops, when a person takes over, or when its principal is revoked. It
//     does not end when the short-lived access token that opened it expires.
//
//   - A Live View address is a bearer capability for full control of the
//     browser. Asking for it yields only a link to the view page. The address
//     itself is returned by ViewService alone, on the internal listener, to
//     the signed-in user of the principal that asked, once.
//
//   - Records, names, quota and the lifecycle follow the rules of boxes
//     (§6.1): reserve before the downstream call, compare-and-set updates,
//     "stopping" before the downstream stop, the quota slot released once.
//
//   - A browser is kept alive by what agentbox sees of its use, and what a
//     person does in a Live View goes straight to AWS, unseen. So the view
//     page sends a heartbeat while it is open (heartbeat.go). A heartbeat
//     counts as activity, whoever holds control. While a person holds control
//     the idle limit of the record is the short view grace: when no heartbeat
//     arrives for that long the reaper returns control to the agent, and the
//     environment's idle limit runs from there. Returning control rather
//     than stopping loses nothing when a network was only flaky, and a
//     browser nobody watches or drives still ends after the idle limit.
//
// Files: lifecycle.go (start, get, list, stop), profile.go, connect.go
// (address and tickets), cdp.go (the proxy), liveview.go (view requests,
// redemption, human takeover), heartbeat.go (the view page's heartbeat and
// the return of control), sign.go (SigV4), rpc.go, mcp.go, reaper.go.
package browser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// DefaultEnvironment is the environment a start uses when it names none.
const DefaultEnvironment = "browser"

const (
	defaultViewportWidth  = 1456
	defaultViewportHeight = 819

	defaultSessionTTL = 8 * time.Hour
	// defaultIdleTimeout applies when the environment names no idle timeout,
	// as for boxes: nothing lingers because nobody ended it.
	defaultIdleTimeout   = 15 * time.Minute
	defaultNameRetention = 10 * time.Minute
	defaultCreateWait    = 20 * time.Second

	// createWindow is how long after the first attempt a creation may be
	// sent downstream again. After it the record is only reconciled.
	createWindow = 2 * time.Minute
	// callTimeout bounds one AgentCore control call.
	callTimeout = 30 * time.Second

	ticketMaxTTL   = 60 * time.Second
	viewRequestTTL = 5 * time.Minute
	// liveViewMaxTTL is the longest presigned Live View address AWS accepts.
	liveViewMaxTTL     = 300 * time.Second
	liveViewDefaultTTL = 60 * time.Second

	// viewGrace is how long a browser stays under human control without a
	// heartbeat from the view page: three missed heartbeats (the page sends
	// one every 25 seconds) and some slack. The reaper then returns control
	// to the agent, at the latest one reaper interval later.
	viewGrace = 90 * time.Second
	// controlHandleTTL is how long a control handle stays valid after its
	// last use (a heartbeat or a control change). It is longer than
	// viewGrace so that a person who comes back to a page whose control was
	// returned can take the browser again without a new view request.
	controlHandleTTL = 10 * time.Minute

	defaultLeaseTTL      = 30 * time.Second
	defaultWatchInterval = 2 * time.Second
	defaultMessageLimit  = 64 << 20
	defaultWriteTimeout  = time.Minute
)

// Keys of Record.Downstream: identifiers agentbox generated or AWS returned.
const (
	dsBrowser     = "browser_identifier"
	dsClientToken = "client_token"
	dsStopToken   = "stop_token"
	dsSessionName = "session_name"
	dsSessionID   = "session_id"
)

// Keys of Record.Meta.
const (
	metaControl  = "control"
	metaEpoch    = "cdp_epoch"
	metaProfile  = "profile"
	metaViewport = "viewport"
	// metaIdle holds the environment's idle limit of the record while
	// Record.IdleTimeout is the view grace (a person holds control).
	metaIdle = "idle_timeout"
	// metaResume is set while control is back with the agent but AWS has not
	// been asked to resume the automation stream: the reaper returned control
	// and has no permission to resume. The next CDP connection, or a
	// hand-back from the view page, resumes it.
	metaResume = "resume_automation"
)

// Values of metaControl. Automation is allowed only under controlAgent.
const (
	controlAgent = "agent"
	// controlPausing: a person asked to take over and AWS has not confirmed
	// the pause, or the answer was lost. Automation is refused; the browser
	// is not yet reported as under human control.
	controlPausing = "pausing"
	controlHuman   = "human"
)

// Control says who drives a browser.
type Control string

// Values of Control.
const (
	ControlAgent Control = "agent"
	ControlHuman Control = "human"
)

// Browser is the public view of a browser. It has no owner and no AWS
// identifier.
type Browser struct {
	ID          string
	Name        string
	Environment string
	State       core.State
	Control     Control
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

// Service implements the browser capability. Its methods mirror
// agentbox.v1.BrowserService and agentbox.v1.ViewService; the caller is
// always the principal in the context.
type Service struct {
	cfg     *config.Config
	store   core.Store
	authz   core.Authorizer
	aws     core.AWSSessions
	auditor core.Auditor

	newClient ClientFactory
	now       func() time.Time
	filter    FrameFilter
	origins   []string
	dialer    *http.Client
	// revoked reports whether a principal's token or subject was revoked.
	revoked func(ctx context.Context, p *core.Principal) (bool, error)

	leaseTTL      time.Duration
	watchInterval time.Duration
	writeTimeout  time.Duration
	messageLimit  int64
	pollInterval  time.Duration
	// touchEvery is how often client traffic on a CDP connection resets the
	// idle clock of its browser.
	touchEvery time.Duration

	// conns are the CDP connections of this replica, by browser id, so that
	// a stop or a takeover handled here drops them without waiting for the
	// next revocation check.
	mu    sync.Mutex
	conns map[string]map[*proxyConn]struct{}

	// closing is closed by Close: the process is shutting down.
	closing   chan struct{}
	closeOnce sync.Once
	// serving counts the CDP upgrades being served here, under mu.
	serving int
}

// Option changes a Service.
type Option func(*Service)

// WithAgentCore replaces the AgentCore client. Tests only.
func WithAgentCore(factory ClientFactory) Option {
	return func(s *Service) { s.newClient = factory }
}

// WithClock replaces the time source. Tests only.
func WithClock(now func() time.Time) Option {
	return func(s *Service) { s.now = now }
}

// WithFrameFilter installs a filter on the CDP proxy.
func WithFrameFilter(f FrameFilter) Option {
	return func(s *Service) { s.filter = f }
}

// WithAllowedOrigins adds origins ("https://app.example.com") a browser page
// may open the CDP proxy from. The origin of server.public_url is always
// allowed; a request without an Origin header (every native CDP client) is
// not subject to the check.
func WithAllowedOrigins(origins ...string) Option {
	return func(s *Service) { s.origins = append(s.origins, origins...) }
}

// WithLease sets the lifetime of the per-browser connection lease and how
// often a connection renews it and checks for revocation.
func WithLease(ttl, check time.Duration) Option {
	return func(s *Service) {
		s.leaseTTL = ttl
		s.watchInterval = check
	}
}

// WithMessageLimit sets the largest CDP message the proxy forwards.
func WithMessageLimit(bytes int64) Option {
	return func(s *Service) { s.messageLimit = bytes }
}

// WithHTTPClient sets the HTTP client that dials the AWS automation stream.
func WithHTTPClient(c *http.Client) Option {
	return func(s *Service) { s.dialer = c }
}

// NewService returns the browser capability.
func NewService(
	cfg *config.Config, store core.Store, authz core.Authorizer, aws core.AWSSessions, auditor core.Auditor,
	opts ...Option,
) *Service {
	s := &Service{
		cfg:           cfg,
		store:         store,
		authz:         authz,
		aws:           aws,
		auditor:       auditor,
		newClient:     sdkFactory(cfg.AWS.Endpoint),
		now:           time.Now,
		leaseTTL:      defaultLeaseTTL,
		watchInterval: defaultWatchInterval,
		writeTimeout:  defaultWriteTimeout,
		messageLimit:  defaultMessageLimit,
		pollInterval:  250 * time.Millisecond,
		touchEvery:    touchInterval,
		conns:         map[string]map[*proxyConn]struct{}{},
		closing:       make(chan struct{}),
	}

	if u, err := url.Parse(cfg.Server.PublicURL); err == nil && u.Host != "" {
		s.origins = append(s.origins, u.Scheme+"://"+u.Host)
	}

	s.revoked = s.principalRevoked

	for _, o := range opts {
		o(s)
	}

	return s
}

// environment returns the browser environment with this name.
func (s *Service) environment(name string) (*config.Environment, bool) {
	env, ok := s.cfg.Environment(name)
	if !ok || env.Backend != config.BackendBrowser {
		return nil, false
	}

	return env, true
}

// view is the public form of a record.
func (s *Service) view(rec *core.Record) *Browser {
	b := &Browser{
		ID:          rec.ID,
		Name:        rec.Name,
		Environment: rec.Environment,
		State:       rec.State,
		Control:     ControlAgent,
		CreatedAt:   rec.CreatedAt,
		ExpiresAt:   rec.ExpiresAt,
	}

	if rec.Meta[metaControl] == controlHuman {
		b.Control = ControlHuman
	}

	// A session past its lifetime has ended at AWS whatever the record says;
	// the reaper will catch up.
	if rec.State == core.StateReady && !s.now().Before(rec.ExpiresAt) {
		b.State = core.StateStopping
	}

	return b
}

// Reasons of over.
const (
	reasonExpired = "expired"
	reasonIdle    = "idle"
	// reasonUnattended: a person holds control and the view page has sent
	// no heartbeat for the view grace.
	reasonUnattended = "unattended"
)

// over reports why a browser must not go on as it is at now: "expired"
// (absolute lifetime, the browser ends), "idle" (the browser ends),
// "unattended" (control goes back to the agent), or "" when it may.
//
// Activity is what agentbox sees of the browser being used: a CDP connection
// being opened, CDP messages from the client, a Live View being asked for or
// opened, control changing hands, and the heartbeat of an open view page.
// What a person does in a Live View goes straight to AWS and is not seen, so
// under human control (or an unconfirmed pause) the heartbeat is the only
// sign of life, and Record.IdleTimeout is the short view grace instead of
// the environment's idle limit; see applyControl. The absolute lifetime
// applies throughout.
func over(rec *core.Record, now time.Time) string {
	if !now.Before(rec.ExpiresAt) {
		return reasonExpired
	}

	if rec.IdleTimeout <= 0 || now.Sub(rec.LastActive) <= rec.IdleTimeout {
		return ""
	}

	if c := rec.Meta[metaControl]; c != "" && c != controlAgent {
		return reasonUnattended
	}

	return reasonIdle
}

// requireReady reports why a browser cannot be used right now.
func (s *Service) requireReady(rec *core.Record) error {
	switch {
	case rec.State == core.StateCreating:
		return core.Unavailable("the browser is still starting", time.Second, nil)
	case rec.State != core.StateReady, !s.now().Before(rec.ExpiresAt):
		return core.Unsupported("the browser has ended")
	}

	return nil
}

// requireAutomatable is requireReady plus the takeover rule: while a person
// controls the browser, or a pause is unconfirmed, automation is refused.
func (s *Service) requireAutomatable(rec *core.Record) error {
	err := s.requireReady(rec)
	if err != nil {
		return err
	}

	if c := rec.Meta[metaControl]; c != "" && c != controlAgent {
		return core.Unsupported("a person is controlling the browser; automation is paused until they hand it back or leave the view page")
	}

	return nil
}

// record returns the caller's browser. A browser of another principal is
// NotFound, like one that does not exist. scope is the scope the calling
// operation needs: a token without it gets Forbidden whether or not the
// browser exists, so the two answers never depend on each other. (When the
// browser exists, the authorizer makes and audits the same decision.)
func (s *Service) record(ctx context.Context, p *core.Principal, id, scope string) (*core.Record, error) {
	missing := core.NotFound("browser")
	if scope != "" && !p.HasScope(scope) {
		missing = core.Forbidden()
	}

	if !validID(id) {
		return nil, missing
	}

	rec, err := s.store.Get(ctx, p.OwnerKey, core.RecordBrowser, id)
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return nil, missing
		}

		return nil, err
	}

	return rec, nil
}

// storeErr passes a store error on. A record that is missing is reported as
// the named resource.
func storeErr(err error, what string) error {
	if core.IsCode(err, core.CodeNotFound) {
		return core.NotFound(what)
	}

	return err
}

// client returns the AgentCore client for the tagged session of p.
func (s *Service) client(ctx context.Context, p *core.Principal) (AgentCore, error) {
	cfg, err := s.aws.Config(ctx, p)
	if err != nil {
		return nil, err
	}

	return s.newClient(cfg), nil
}

// audit records a step this package took, in addition to the decision
// records the authorizer writes. reason is a short fixed word; it never
// holds an address, a ticket or a reference.
func (s *Service) audit(
	ctx context.Context, p *core.Principal, action core.Action, rec *core.Record, outcome, reason string,
) {
	s.auditor.Record(ctx, core.AuditEvent{
		Time:      s.now(),
		RequestID: core.RequestID(ctx),
		Principal: p,
		Action:    action,
		Resource:  core.Environment(rec.Environment, rec.ID),
		Outcome:   outcome,
		Reason:    reason,
	})
}

// auditAWS records a call to AgentCore made with the session of p.
func (s *Service) auditAWS(
	ctx context.Context, p *core.Principal, action core.Action, rec *core.Record, reason string, reqID string, err error,
) {
	ev := core.AuditEvent{
		Time:           s.now(),
		RequestID:      core.RequestID(ctx),
		Principal:      p,
		Action:         action,
		Resource:       core.Environment(rec.Environment, rec.ID),
		Outcome:        core.OutcomeOK,
		Reason:         reason,
		AWSTarget:      s.cfg.AWS.DataPlaneRoleARN,
		SourceIdentity: s.aws.SourceIdentity(p),
		AWSRequestID:   reqID,
	}

	if err != nil {
		ev.Outcome = core.OutcomeError
		ev.AWSRequestID = requestIDOf(err)
	}

	s.auditor.Record(ctx, ev)
}

// validID reports whether id has the form of an id agentbox generates.
func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}

	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// validName is the pattern of the name and profile fields of the API.
func validName(name string) bool {
	if len(name) > 63 {
		return false
	}

	for i, c := range name {
		alnum := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !alnum && (i == 0 || (c != '.' && c != '_' && c != '-')) {
			return false
		}
	}

	return true
}

// newClientToken returns an idempotency token. AgentCore requires at least
// 33 characters, so one 128-bit id is one character short.
func newClientToken() string { return core.NewID() + core.NewID() }

// digest returns the store key of a secret (a ticket, a view reference, a
// control handle) in a domain. Only the digest is ever stored. Each part is
// length-prefixed, so two different tuples never collide.
func digest(domain string, parts ...string) string {
	h := sha256.New()

	for _, part := range append([]string{domain}, parts...) {
		h.Write([]byte(strconv.Itoa(len(part))))
		h.Write([]byte{':'})
		h.Write([]byte(part))
	}

	return hex.EncodeToString(h.Sum(nil))
}

func ticketKey(browserID, ticket string) string {
	return "browser:ticket:" + digest("agentbox/browser/ticket/v1", browserID, ticket)
}

func viewKey(ref string) string {
	return "browser:view:" + digest("agentbox/browser/view/v1", ref)
}

func controlKey(handle string) string {
	return "browser:control:" + digest("agentbox/browser/control/v1", handle)
}

// leaseKey is the lease of the one CDP connection of a browser.
func leaseKey(browserID string) string { return "browser:cdp:lease:" + browserID }

// createLeaseKey is held by the replica that is sending a creation downstream.
func createLeaseKey(browserID string) string { return "browser:create:" + browserID }

// revocationKey is on the revocation list while the CDP connections of one
// control epoch of a browser must be dropped and refused. Revocations cannot
// be withdrawn, so handing the browser back to the agent starts a new epoch.
func revocationKey(rec *core.Record) string {
	return "browser:cdp:revoked:" + rec.ID + ":" + epochOf(rec)
}

func epochOf(rec *core.Record) string {
	if e := rec.Meta[metaEpoch]; e != "" {
		return e
	}

	return "0"
}

// cdpURL is the address of the CDP proxy for a browser: server.public_url
// with the WebSocket scheme (wss for https, ws for a local http run). It
// carries no credential.
func (s *Service) cdpURL(browserID string) string {
	base := strings.TrimRight(s.cfg.Server.PublicURL, "/")

	switch {
	case strings.HasPrefix(base, "https://"):
		base = "wss://" + strings.TrimPrefix(base, "https://")
	case strings.HasPrefix(base, "http://"):
		base = "ws://" + strings.TrimPrefix(base, "http://")
	}

	return base + "/v1/browsers/" + browserID + "/cdp"
}

// sleep waits for d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return core.Unavailable("request cancelled", 0, ctx.Err())
	case <-t.C:
		return nil
	}
}

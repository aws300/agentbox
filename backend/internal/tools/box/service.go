package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	// defaultSessionTTL is the absolute lifetime of a box when its environment
	// names none. It is also the longest a downstream session can live, which
	// is how long an unresolved creation keeps its quota slot at most.
	defaultSessionTTL = 8 * time.Hour
	// defaultIdleTimeout applies when neither the request nor the environment
	// names an idle timeout.
	defaultIdleTimeout = 15 * time.Minute
	defaultRetention   = 10 * time.Minute
	defaultCreateWait  = 20 * time.Second

	// defaultCreateWindow is how long after the first attempt a creation may
	// be re-sent downstream with its stored identifiers.
	//
	// UNVERIFIED (architecture §12 item 18): the window in which AgentCore
	// honours a repeated clientToken has not been measured. Two minutes is a
	// conservative guess; after it a creation is only reconciled and reaped.
	defaultCreateWindow = 2 * time.Minute
	defaultStartTimeout = 45 * time.Second
	defaultStopTimeout  = 30 * time.Second
	defaultPoll         = 250 * time.Millisecond
	// leaseMargin is added to the start timeout for the creation lease, so
	// that a lease never expires while its holder's downstream call can
	// still be in flight.
	leaseMargin = 15 * time.Second

	maxNameLen = 63

	// metaStartSent is set in Record.Meta before the first downstream
	// creation request is sent. A definite failure frees the name only when
	// no earlier attempt can have created a session.
	metaStartSent = "start_sent"
	// metaInterrupted marks a box that was stopped while it was being
	// created: only the holder of the creation lease may finish the stop.
	metaInterrupted = "interrupted"
)

// Service implements API on top of the state store and the backends.
//
// It keeps no state of its own: every replica can serve every call, and
// everything about a box is in its record.
type Service struct {
	cfg      *config.Config
	store    core.Store
	authz    core.Authorizer
	aws      core.AWSSessions
	auditor  core.Auditor
	backends map[string]Backend

	// grants verifies the workspace grant of a creation; nil: no
	// environment has a workspace.
	grants core.WorkspaceGrants

	now          func() time.Time
	after        func(time.Duration) <-chan time.Time
	log          *slog.Logger
	createWindow time.Duration
	startTimeout time.Duration
	// mountStartTimeout bounds the creation request of a box that mounts.
	mountStartTimeout time.Duration
	stopTimeout       time.Duration
	poll              time.Duration
	finishRenew       time.Duration
	// endWatchEvery is how often an open stream checks that its box is ready.
	endWatchEvery time.Duration

	// The background steps of this replica (finish.go): bg is cancelled by
	// Close, finishing holds the ids of the boxes being ended here.
	bg         context.Context //nolint:containedctx // the lifetime of the service's own goroutines
	bgCancel   context.CancelFunc
	background sync.WaitGroup
	finishing  sync.Map
}

var (
	_ API               = (*Service)(nil)
	_ core.ToolProvider = (*Service)(nil)
)

// Option adjusts a Service.
type Option func(*Service)

// WithClock replaces time.Now, for tests.
func WithClock(now func() time.Time) Option {
	return func(s *Service) { s.now = now }
}

// WithLogger sets the logger for failures that are not returned to a caller.
func WithLogger(l *slog.Logger) Option {
	return func(s *Service) { s.log = l }
}

// WithCreateWindow sets how long a creation may be re-sent downstream.
func WithCreateWindow(d time.Duration) Option {
	return func(s *Service) { s.createWindow = d }
}

// WithStartTimeout bounds one downstream creation request.
func WithStartTimeout(d time.Duration) Option {
	return func(s *Service) { s.startTimeout = d }
}

// WithPollInterval sets how often a waiting creation looks at the record.
func WithPollInterval(d time.Duration) Option {
	return func(s *Service) { s.poll = d }
}

// WithWorkspaceGrants sets the verifier of workspace grants. Without it a
// creation that carries a grant is refused.
func WithWorkspaceGrants(g core.WorkspaceGrants) Option {
	return func(s *Service) { s.grants = g }
}

// WithMountStartTimeout bounds the creation request of a box that mounts.
func WithMountStartTimeout(d time.Duration) Option {
	return func(s *Service) { s.mountStartTimeout = d }
}

// NewService returns the box capability. backends is keyed by the backend
// name of an environment (config.BackendCodeInterpreter, config.BackendRuntime).
func NewService(
	cfg *config.Config, store core.Store, authz core.Authorizer, aws core.AWSSessions, auditor core.Auditor,
	backends map[string]Backend, opts ...Option,
) *Service {
	s := &Service{
		cfg:               cfg,
		store:             store,
		authz:             authz,
		aws:               aws,
		auditor:           auditor,
		backends:          backends,
		now:               time.Now,
		after:             time.After,
		log:               slog.Default(),
		createWindow:      defaultCreateWindow,
		startTimeout:      defaultStartTimeout,
		mountStartTimeout: defaultMountStartTimeout,
		stopTimeout:       defaultStopTimeout,
		poll:              defaultPoll,
		finishRenew:       finishRenew,
		endWatchEvery:     endWatchEvery,
	}

	s.bg, s.bgCancel = context.WithCancel(context.Background())

	for _, opt := range opts {
		opt(s)
	}

	return s
}

// environment resolves a box environment by name. ok is false when there is
// none; be is nil when the environment exists but its backend is not wired.
func (s *Service) environment(name string) (env *config.Environment, be Backend, ok bool) {
	env, ok = s.cfg.Environment(name)
	if !ok || !env.IsBox() {
		return nil, nil, false
	}

	return env, s.backends[env.Backend], true
}

func (s *Service) retention() time.Duration {
	return s.cfg.Quotas.NameRetention.Or(defaultRetention)
}

// leaseTTL covers the longest creation request there is: the one of a box
// that mounts, when an environment has a workspace.
func (s *Service) leaseTTL() time.Duration {
	if s.grants != nil {
		return max(s.startTimeout, s.mountStartTimeout) + leaseMargin
	}

	return s.startTimeout + leaseMargin
}

func createLeaseKey(id string) string { return "box:create:" + id }

// view is the public form of a record.
func (s *Service) view(rec *core.Record) *Box {
	b := &Box{
		ID:          rec.ID,
		Name:        rec.Name,
		Environment: rec.Environment,
		State:       rec.State,
		CreatedAt:   rec.CreatedAt,
		ExpiresAt:   rec.ExpiresAt,
		IdleTimeout: rec.IdleTimeout,
	}

	env, be, ok := s.environment(rec.Environment)
	if ok && be != nil {
		b.Capabilities = be.Capabilities(env)
	}

	// Only a box that is running and has said it mounted. Which access
	// point is not shown.
	if rec.State == core.StateReady && mounted(rec) {
		b.Workspace = &Workspace{Type: config.WorkspaceEFS, MountPath: config.WorkspaceMountPath, Mode: "rw"}
	}

	return b
}

// over reports why a box must not run any more at now: "expired" (absolute
// lifetime), "idle", or "" when it may.
func over(rec *core.Record, now time.Time) string {
	if !now.Before(rec.ExpiresAt) {
		return "expired"
	}

	if rec.IdleTimeout > 0 && now.Sub(rec.LastActive) > rec.IdleTimeout {
		return "idle"
	}

	return ""
}

// ended is what an operation on a box that is over answers.
func ended() *core.Error {
	return core.Unsupported("box has ended")
}

// paramsHash identifies the creation parameters a caller chose: the
// environment, the explicitly requested idle timeout and the environment
// variables. Without variables it is the hash it was before they existed.
func paramsHash(environment string, idle time.Duration, vars map[string]string) string {
	if len(vars) == 0 {
		sum := sha256.Sum256(fmt.Appendf(nil, "v1\x00%d:%s\x00%d", len(environment), environment, idle))

		return hex.EncodeToString(sum[:])
	}

	h := sha256.New()
	fmt.Fprintf(h, "v2\x00%d:%s\x00%d\x00%d", len(environment), environment, idle, len(vars))

	for _, k := range slices.Sorted(maps.Keys(vars)) {
		fmt.Fprintf(h, "\x00%d:%s%d:%s", len(k), k, len(vars[k]), vars[k])
	}

	return hex.EncodeToString(h.Sum(nil))
}

// envName is the form of an environment variable name.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// checkEnv validates CreateRequest.Env.
func checkEnv(vars map[string]string) error {
	if len(vars) > MaxEnvVars {
		return core.Invalid("env has more than %d variables", MaxEnvVars)
	}

	total := 0

	for k, v := range vars {
		if !envName.MatchString(k) {
			return core.Invalid("env names must match [A-Za-z_][A-Za-z0-9_]*")
		}

		if strings.ContainsRune(v, 0) {
			return core.Invalid("env values must not contain a NUL byte")
		}

		total += len(k) + len(v)
	}

	if total > MaxEnvBytes {
		return core.Invalid("env is larger than %d bytes", MaxEnvBytes)
	}

	return nil
}

// metaEnv holds the environment variables of a box in Record.Meta, as JSON,
// from the reservation until the box is ready: a creation may be re-sent by
// another request or another replica, which must deliver the same variables.
// They are dropped from the record once the box is ready or stopped.
const metaEnv = "env"

// varsOf returns the environment variables stored in rec.
func varsOf(rec *core.Record) map[string]string {
	raw := rec.Meta[metaEnv]
	if raw == "" {
		return nil
	}

	var vars map[string]string

	_ = json.Unmarshal([]byte(raw), &vars)

	return vars
}

// dropVars removes the environment variables from rec.
func dropVars(rec *core.Record) {
	if _, ok := rec.Meta[metaEnv]; !ok {
		return
	}

	rec.Meta = maps.Clone(rec.Meta)
	delete(rec.Meta, metaEnv)
}

// effectiveIdle is the idle timeout of a new box: the requested one or the
// environment's default, capped by the environment and the session lifetime.
func effectiveIdle(env *config.Environment, requested, ttl time.Duration) time.Duration {
	idle := requested
	if idle == 0 {
		idle = env.DefaultIdleTimeout.Or(defaultIdleTimeout)
	}

	return min(idle, env.MaxIdleTimeout.Or(ttl), ttl)
}

// useScope checks the scope of the calls that have no action of their own
// (Get and List only ever show the caller's own boxes).
func useScope(p *core.Principal) error {
	if !p.HasScope(core.ScopeBoxUse) {
		return core.Forbidden()
	}

	return nil
}

// Get implements API.
func (s *Service) Get(ctx context.Context, boxID string) (*Box, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	rec, err := s.load(ctx, p, boxID)
	if err != nil {
		return nil, err
	}

	err = useScope(p)
	if err != nil {
		return nil, err
	}

	return s.view(rec), nil
}

// List implements API.
func (s *Service) List(ctx context.Context) ([]*Box, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	err = useScope(p)
	if err != nil {
		return nil, err
	}

	recs, err := s.store.List(ctx, p.OwnerKey, core.RecordBox)
	if err != nil {
		return nil, storeErr(err)
	}

	slices.SortFunc(recs, func(a, b *core.Record) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}

		return strings.Compare(a.ID, b.ID)
	})

	out := make([]*Box, 0, len(recs))
	for _, rec := range recs {
		out = append(out, s.view(rec))
	}

	return out, nil
}

// load reads the caller's box. A box of another principal is NotFound.
func (s *Service) load(ctx context.Context, p *core.Principal, boxID string) (*core.Record, error) {
	if boxID == "" {
		return nil, core.NotFound("box")
	}

	rec, err := s.store.Get(ctx, p.OwnerKey, core.RecordBox, boxID)
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return nil, core.NotFound("box")
		}

		return nil, storeErr(err)
	}

	return rec, nil
}

// storeErr makes sure a failure of the state store reaches the caller as an
// *core.Error and fails closed.
func storeErr(err error) error {
	if err == nil {
		return nil
	}

	var e *core.Error
	if errors.As(err, &e) {
		return e
	}

	return core.Unavailable("state store unavailable", time.Second, err)
}

// auditStep records one downstream step. p is nil for a background step.
func (s *Service) auditStep(
	ctx context.Context, p *core.Principal, rec *core.Record, action core.Action, step string,
	trace *CallTrace, err error,
) {
	ev := core.AuditEvent{
		Time:         s.now(),
		RequestID:    core.RequestID(ctx),
		Principal:    p,
		Action:       action,
		Resource:     core.Environment(rec.Environment, rec.ID),
		Outcome:      core.OutcomeOK,
		Reason:       step,
		AWSRequestID: trace.LastAWSRequestID(),
	}

	if p == nil {
		ev.Background = true
		ev.OwnerKey = rec.OwnerKey
		ev.AWSTarget = s.cfg.AWS.MaintenanceRoleARN
	} else {
		ev.AWSTarget = s.cfg.AWS.DataPlaneRoleARN
		ev.SourceIdentity = s.aws.SourceIdentity(p)
	}

	if err != nil {
		ev.Outcome = core.OutcomeError
		ev.Reason = step + ": " + errClass(err)
	}

	s.auditor.Record(ctx, ev)
}

// errClass is a short machine-readable class of an error for audit records.
// It never contains the error text, which may quote downstream messages.
func errClass(err error) string {
	switch core.AsError(err).Code {
	case core.CodeInvalid:
		return "invalid"
	case core.CodeUnauthenticated:
		return "unauthenticated"
	case core.CodeForbidden:
		return "forbidden"
	case core.CodeNotFound:
		return "not_found"
	case core.CodeConflict:
		return "conflict"
	case core.CodeQuota:
		return "quota"
	case core.CodeUnavailable:
		return "unknown_result"
	case core.CodeUnsupported:
		return "unsupported"
	case core.CodeNotImplemented:
		return "not_implemented"
	case core.CodeInternal:
		return "internal"
	}

	return "internal"
}

// mergeDownstream copies the identifiers of src that dst does not have.
func mergeDownstream(dst, src *core.Record) {
	if len(src.Downstream) == 0 {
		return
	}

	if dst.Downstream == nil {
		dst.Downstream = map[string]string{}
	}

	for k, v := range src.Downstream {
		if _, ok := dst.Downstream[k]; !ok {
			dst.Downstream[k] = v
		}
	}
}

func setMeta(rec *core.Record, key, value string) {
	rec.Meta = maps.Clone(rec.Meta)
	if rec.Meta == nil {
		rec.Meta = map[string]string{}
	}

	rec.Meta[key] = value
}

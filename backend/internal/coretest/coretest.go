// Package coretest has fakes of the core contracts for unit tests: a store in
// process memory, an authorizer with a fixed answer, a recording auditor, and
// stand-ins for the two downstream identity carriers. Tests only.
package coretest

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/aws300/agentbox/backend/internal/core"
)

// Principal returns a delegated principal with every scope, owned by owner.
// Two calls with different owner values never share resources.
func Principal(owner string, scopes ...string) *core.Principal {
	if len(scopes) == 0 {
		scopes = []string{
			core.ScopeBoxUse, core.ScopeBrowserUse, core.ScopeBrowserCDP, core.ScopeBrowserView,
			core.ScopeSearchUse, core.ScopeToolsetUse, core.ScopeAgentUse,
		}
	}

	return &core.Principal{
		IssuerName: "test",
		Issuer:     "https://issuer.test",
		Kind:       core.KindDelegated,
		Partition:  []string{"p1"},
		Subject:    "sub-" + owner,
		Actor:      "agent-1",
		OwnerKey:   "owner-" + owner,
		UserKey:    "user-" + owner,
		QuotaKey:   "quota-p1",
		Scopes:     scopes,
		Attributes: map[string]core.Attr{},
		AWSTags:    map[string]string{"Project": "p1"},
		TokenID:    "tok-" + owner,
		ExpiresAt:  time.Now().Add(5 * time.Minute),
	}
}

// Ctx returns a context carrying p.
func Ctx(p *core.Principal) context.Context {
	return core.WithPrincipal(core.WithRequestID(context.Background(), "req-test"), p)
}

// Authorizer answers every check the same way, unless Deny names the action.
// It still enforces scopes when Scopes is set (action -> required scope).
type Authorizer struct {
	mu     sync.Mutex
	Deny   map[core.Action]bool
	Scopes map[core.Action]string
	Checks []Check
}

// Check is one recorded Check call.
type Check struct {
	Owner    string
	Action   core.Action
	Resource core.Resource
	Allowed  bool
}

// Check implements core.Authorizer.
func (a *Authorizer) Check(ctx context.Context, p *core.Principal, action core.Action, res core.Resource) error {
	ok := a.Allowed(ctx, p, action, res)

	a.mu.Lock()
	a.Checks = append(a.Checks, Check{Owner: p.OwnerKey, Action: action, Resource: res, Allowed: ok})
	a.mu.Unlock()

	if !ok {
		return core.Forbidden()
	}

	return nil
}

// Allowed implements core.Authorizer.
func (a *Authorizer) Allowed(_ context.Context, p *core.Principal, action core.Action, _ core.Resource) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.Deny[action] {
		return false
	}

	if scope, ok := a.Scopes[action]; ok && !p.HasScope(scope) {
		return false
	}

	return true
}

// Auditor records events.
type Auditor struct {
	mu     sync.Mutex
	Events []core.AuditEvent
}

// Record implements core.Auditor.
func (a *Auditor) Record(_ context.Context, ev core.AuditEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.Events = append(a.Events, ev)
}

// All returns a copy of the recorded events.
func (a *Auditor) All() []core.AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()

	return append([]core.AuditEvent(nil), a.Events...)
}

// AWS is a core.AWSSessions that hands out one fixed config and counts calls.
type AWS struct {
	mu    sync.Mutex
	Cfg   aws.Config
	Err   error
	Calls int

	// Mounts are the calls of Workspace; MountErr fails them.
	Mounts   []core.WorkspaceMount
	MountErr error
	// MountClock, when set, is the clock the expiry of the credentials is
	// counted from.
	MountClock func() time.Time
}

// Config implements core.AWSSessions.
func (a *AWS) Config(_ context.Context, p *core.Principal) (aws.Config, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.Calls++

	if p.Expired(time.Now()) {
		return aws.Config{}, core.Unauthenticated("access token expired")
	}

	return a.Cfg, a.Err
}

// Maintenance implements core.AWSSessions.
func (a *AWS) Maintenance(context.Context, string) (aws.Config, error) { return a.Cfg, a.Err }

// Workspace implements core.AWSSessions with credentials that have the form
// of real ones and are recognisable in a log: every part contains
// "SECRETSECRET".
func (a *AWS) Workspace(_ context.Context, _ string, m core.WorkspaceMount) (aws.Credentials, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.MountErr != nil {
		return aws.Credentials{}, a.MountErr
	}

	a.Mounts = append(a.Mounts, m)

	now := time.Now()
	if a.MountClock != nil {
		now = a.MountClock()
	}

	return aws.Credentials{
		AccessKeyID:     "ASIASECRETSECRET0000",
		SecretAccessKey: "SECRETSECRETSECRETSECRETSECRETSECRETSECR",
		SessionToken:    "SECRETSECRETSECRETSECRETSECRETSECRETSECRETSECRETSECRET" + strconv.Itoa(len(a.Mounts)),
		CanExpire:       true,
		Expires:         now.Add(m.Duration),
	}, nil
}

// MountCalls returns how often Workspace was called.
func (a *AWS) MountCalls() int {
	a.mu.Lock()
	defer a.mu.Unlock()

	return len(a.Mounts)
}

// SourceIdentity implements core.AWSSessions.
func (a *AWS) SourceIdentity(p *core.Principal) string { return "src-" + p.OwnerKey }

// Region implements core.AWSSessions.
func (a *AWS) Region() string { return "us-west-2" }

// Relay is a core.Relay that returns a recognisable fake token.
type Relay struct {
	mu   sync.Mutex
	Hops []core.Hop
}

// Token implements core.Relay.
func (r *Relay) Token(_ context.Context, p *core.Principal, hop core.Hop) (string, time.Time, error) {
	if p.Expired(time.Now()) {
		return "", time.Time{}, core.Unauthenticated("access token expired")
	}

	r.mu.Lock()
	r.Hops = append(r.Hops, hop)
	r.mu.Unlock()

	return "relay." + hop.Audience + "." + p.OwnerKey, time.Now().Add(time.Minute), nil
}

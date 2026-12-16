// Package authz decides whether a principal may perform an action
// (docs/architecture.zh.md §5.6). It implements core.Authorizer.
//
// A call passes two gates, in this order:
//
//  1. The scope table (scopes.go). The access token must carry, as an exact
//     value of its scope claim, the scope the action needs. The table is
//     fixed in code and is the same for every entrance.
//  2. The Cedar policies of the deployment, evaluated by cedar-go. Default
//     deny; a forbid wins over any permit.
//
// # The Cedar request
//
//	principal  Principal::"<owner key>"
//	action     Action::"box:create", Action::"toolset:call", ...
//	resource   Environment::"<name>", Toolset::"<name>", Agent::"<name>",
//	           Search::"web"
//	context    {}
//
// The principal entity is the only entity in the request. Its id is the
// opaque owner key; the raw subject of the token is never handed to Cedar. It
// has two attributes and one tag per mapped claim:
//
//	principal.kind    "user", "delegated" or "workload"
//	principal.issuer  the registered name of the issuer
//	principal.getTag("<name>")  the claim mapped under issuers[].attributes
//
// A "string" attribute is a String tag and a "string_set" attribute is a
// Set<String> tag. cedar-go keeps tags as a record of arbitrary values and
// does not require them to be of one type, so the two can be mixed on one
// principal. A claim that was absent from the token has no tag, so a policy
// tests hasTag before getTag:
//
//	when { principal.hasTag("dept") && principal.getTag("dept").contains("d_17") }
//
// # Stricter than Cedar in two places
//
// Both exist because a mistake in a forbid policy would otherwise fail open.
//
//   - Loading checks the scope of every policy: the principal type must be
//     Principal, every action must be one of the scope table, and the
//     resource type must be one this package knows. A misspelt action or type
//     fails startup instead of silently never matching.
//   - Cedar skips a policy whose condition fails to evaluate (for example
//     getTag on a tag the principal does not have). Here, an evaluation error
//     in a forbid policy denies the request.
package authz

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/x/exp/ast"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// The Cedar entity types of the principal and the action. The resource types
// are the core.Resource* constants.
const (
	principalType = cedar.EntityType("Principal")
	actionType    = cedar.EntityType("Action")
)

// Values of AuditEvent.Policy for a decision made outside the policy set.
const (
	// PolicyScope is a denial by the scope table.
	PolicyScope = "scope"
	// PolicyDefaultDeny is a denial because no permit matched.
	PolicyDefaultDeny = "default-deny"
)

// Values of AuditEvent.Reason for a denial.
const (
	reasonNoPrincipal   = "no_principal"
	reasonUnknownAction = "unknown_action"
	reasonMissingScope  = "missing_scope"
	reasonResource      = "invalid_resource"
	reasonNoPermit      = "no_matching_permit"
	reasonForbid        = "forbid"
	reasonPolicyError   = "forbid_evaluation_error"
)

// idAnnotation is the annotation that names a policy: @id("no-direct-cdp").
const idAnnotation = "id"

// inlineName is the source name of policy.inline in policy ids and positions.
const inlineName = "inline"

var resourceTypes = map[cedar.EntityType]bool{
	core.ResourceEnvironment: true,
	core.ResourceSearch:      true,
	core.ResourceToolset:     true,
	core.ResourceAgent:       true,
}

// Engine is the authorizer. Its policies are parsed once, in New, and never
// change afterwards, so it is safe for concurrent use without locking.
type Engine struct {
	policies *cedar.PolicySet
	forbids  map[cedar.PolicyID]bool
	auditor  core.Auditor
	now      func() time.Time
}

var _ core.Authorizer = (*Engine)(nil)

// New loads the policies named by cfg.Policy: every file of policy.files, in
// order, then policy.inline. A file that cannot be read, a policy that does
// not parse, a policy whose scope names an unknown action or entity type, and
// a duplicate policy id are errors: agentbox must not start with a policy set
// other than the one the administrator wrote.
//
// A policy is identified in audit records by its @id annotation, or else by
// "<file name>#<n>" where n is its position in the file, from 1.
//
// auditor receives one event per Check. It may be nil in tests.
func New(cfg *config.Config, auditor core.Auditor) (*Engine, error) {
	e := &Engine{
		policies: cedar.NewPolicySet(),
		forbids:  map[cedar.PolicyID]bool{},
		auditor:  auditor,
		now:      time.Now,
	}

	for _, path := range cfg.Policy.Files {
		raw, err := os.ReadFile(path) //nolint:gosec // the path is the operator's
		if err != nil {
			return nil, fmt.Errorf("authz: policy file: %w", err)
		}

		err = e.add(filepath.Base(path), path, raw)
		if err != nil {
			return nil, err
		}
	}

	if strings.TrimSpace(cfg.Policy.Inline) != "" {
		err := e.add(inlineName, inlineName, []byte(cfg.Policy.Inline))
		if err != nil {
			return nil, err
		}
	}

	return e, nil
}

// add parses one policy document and adds its policies to the set.
func (e *Engine) add(name, path string, raw []byte) error {
	list, err := cedar.NewPolicyListFromBytes(path, raw)
	if err != nil {
		return fmt.Errorf("authz: policy %s: %w", path, err)
	}

	var errs []error

	for i, po := range list {
		id := cedar.PolicyID(fmt.Sprintf("%s#%d", name, i+1))
		if v, ok := po.Annotations()[idAnnotation]; ok && v != "" {
			id = cedar.PolicyID(v)
		}

		at := fmt.Sprintf("authz: policy %s:%d (%s)", path, po.Position().Line, id)

		err = checkScope((*ast.Policy)(po.AST()))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", at, err))

			continue
		}

		if !e.policies.Add(id, po) {
			errs = append(errs, fmt.Errorf("%s: duplicate policy id", at))

			continue
		}

		if po.Effect() == cedar.Forbid {
			e.forbids[id] = true
		}
	}

	return errors.Join(errs...)
}

// checkScope rejects a policy whose scope can never match a request this
// package makes. Conditions (when, unless) are not inspected.
func checkScope(po *ast.Policy) error {
	var errs []error

	switch s := po.Principal.(type) {
	case ast.ScopeTypeAll:
	case ast.ScopeTypeEq:
		errs = append(errs, checkType("principal", s.Entity.Type, principalType))
	case ast.ScopeTypeIs:
		errs = append(errs, checkType("principal", s.Type, principalType))
	default:
		// "in" needs a parent entity, and a principal has none.
		errs = append(errs, errors.New(`principal: "in" is not supported: principals have no groups; use tags`))
	}

	switch s := po.Action.(type) {
	case ast.ScopeTypeAll:
	case ast.ScopeTypeEq:
		errs = append(errs, checkAction(s.Entity))
	case ast.ScopeTypeIn:
		// Without action groups, "in" one action is that action.
		errs = append(errs, checkAction(s.Entity))
	case ast.ScopeTypeInSet:
		for _, uid := range s.Entities {
			errs = append(errs, checkAction(uid))
		}
	default:
		errs = append(errs, errors.New("action: unsupported scope"))
	}

	switch s := po.Resource.(type) {
	case ast.ScopeTypeAll:
	case ast.ScopeTypeEq:
		errs = append(errs, checkResourceType(s.Entity.Type))
	case ast.ScopeTypeIs:
		errs = append(errs, checkResourceType(s.Type))
	default:
		errs = append(errs, errors.New(`resource: "in" is not supported: resources have no hierarchy`))
	}

	return errors.Join(errs...)
}

func checkType(what string, got, want cedar.EntityType) error {
	if got != want {
		return fmt.Errorf("%s: unknown entity type %q, want %q", what, got, want)
	}

	return nil
}

func checkAction(uid cedar.EntityUID) error {
	if uid.Type != actionType {
		return fmt.Errorf("action: unknown entity type %q, want %q", uid.Type, actionType)
	}

	if _, ok := table[core.Action(uid.ID)]; !ok {
		return fmt.Errorf("action: unknown action %q", uid.ID)
	}

	return nil
}

func checkResourceType(t cedar.EntityType) error {
	if !resourceTypes[t] {
		return fmt.Errorf("resource: unknown entity type %q", t)
	}

	return nil
}

// decision is the outcome of one evaluation and what the audit record says
// about it.
type decision struct {
	allow  bool
	policy string
	reason string
}

func deny(policy, reason string) decision {
	return decision{policy: policy, reason: reason}
}

// Check implements core.Authorizer: it decides, records the decision, and
// returns nil or core.Forbidden. The error never says which rule decided; the
// audit record does.
func (e *Engine) Check(ctx context.Context, p *core.Principal, action core.Action, res core.Resource) error {
	d := e.decide(p, action, res)

	if e.auditor != nil {
		ev := core.AuditEvent{
			Time:      e.now(),
			RequestID: core.RequestID(ctx),
			Principal: p,
			Action:    action,
			Resource:  res,
			Outcome:   core.OutcomeDeny,
			Policy:    d.policy,
			Reason:    d.reason,
		}
		if d.allow {
			ev.Outcome = core.OutcomeAllow
		}

		e.auditor.Record(ctx, ev)
	}

	if !d.allow {
		return core.Forbidden()
	}

	return nil
}

// Allowed implements core.Authorizer: the decision of Check, without an audit
// record. It is for filtering what is listed.
func (e *Engine) Allowed(_ context.Context, p *core.Principal, action core.Action, res core.Resource) bool {
	return e.decide(p, action, res).allow
}

func (e *Engine) decide(p *core.Principal, action core.Action, res core.Resource) decision {
	if p == nil || p.OwnerKey == "" {
		return deny(PolicyScope, reasonNoPrincipal)
	}

	r, ok := table[action]
	if !ok {
		return deny(PolicyScope, reasonUnknownAction)
	}

	if !p.HasScope(r.scope) {
		return deny(PolicyScope, reasonMissingScope)
	}

	if res.Type != r.resource || res.ID == "" {
		return deny(PolicyScope, reasonResource)
	}

	principal := cedar.NewEntityUID(principalType, cedar.String(p.OwnerKey))
	req := cedar.Request{
		Principal: principal,
		Action:    cedar.NewEntityUID(actionType, cedar.String(action)),
		Resource:  cedar.NewEntityUID(cedar.EntityType(res.Type), cedar.String(res.ID)),
		Context:   cedar.NewRecord(nil),
	}
	entities := cedar.EntityMap{principal: principalEntity(principal, p)}

	result, diag := cedar.Authorize(e.policies, entities, req)

	// A forbid that could not be evaluated is treated as a forbid that
	// matched. Cedar itself would skip it and let a permit through.
	var failed []string

	for _, de := range diag.Errors {
		if e.forbids[de.PolicyID] {
			failed = append(failed, string(de.PolicyID))
		}
	}

	if len(failed) > 0 {
		return deny(joinIDs(failed), reasonPolicyError)
	}

	ids := make([]string, 0, len(diag.Reasons))
	for _, dr := range diag.Reasons {
		ids = append(ids, string(dr.PolicyID))
	}

	switch {
	case result == cedar.Allow:
		return decision{allow: true, policy: joinIDs(ids)}
	case len(ids) > 0:
		return deny(joinIDs(ids), reasonForbid)
	default:
		return deny(PolicyDefaultDeny, reasonNoPermit)
	}
}

// principalEntity builds the entity policies read. Only the mapped attributes
// and the two classification values go in: no subject, actor, partition or
// token id.
func principalEntity(uid cedar.EntityUID, p *core.Principal) cedar.Entity {
	tags := make(cedar.RecordMap, len(p.Attributes))

	for name, a := range p.Attributes {
		if !a.IsSet {
			tags[cedar.String(name)] = cedar.String(a.String)

			continue
		}

		vals := make([]cedar.Value, len(a.Set))
		for i, s := range a.Set {
			vals[i] = cedar.String(s)
		}

		tags[cedar.String(name)] = cedar.NewSet(vals...)
	}

	return cedar.Entity{
		UID: uid,
		Attributes: cedar.NewRecord(cedar.RecordMap{
			"kind":   cedar.String(p.Kind),
			"issuer": cedar.String(p.IssuerName),
		}),
		Tags: cedar.NewRecord(tags),
	}
}

// joinIDs gives the deciding policies a stable order: cedar-go reports them
// in map order.
func joinIDs(ids []string) string {
	slices.Sort(ids)

	return strings.Join(ids, ",")
}

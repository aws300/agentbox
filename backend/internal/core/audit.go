package core

import (
	"context"
	"time"
)

// Outcome of an audited step.
const (
	OutcomeAllow = "allow"
	OutcomeDeny  = "deny"
	OutcomeOK    = "ok"
	OutcomeError = "error"
)

// AuditEvent is one audit record (docs/architecture.zh.md §8.3). It must never
// hold a token, a ticket, a presigned address or a raw subject: the principal
// appears as its opaque owner key and its mapped tags only.
type AuditEvent struct {
	Time      time.Time
	RequestID string
	// Principal is recorded as issuer name, kind, owner key, mapped tags and
	// token id. Nil for a background step, which sets OwnerKey itself.
	Principal *Principal
	// OwnerKey is the owner of the resource when Principal is nil.
	OwnerKey string
	// Background marks a step started by the reaper, not by a request.
	Background bool

	Action   Action
	Resource Resource
	Outcome  string
	// Policy is the id of the policy or the rule that decided ("scope",
	// "default-deny", a Cedar policy id).
	Policy string
	// Reason is a short machine-readable cause for a deny or an error.
	Reason string

	// Downstream call, when one was made.
	AWSTarget      string // role ARN or relay audience
	SourceIdentity string
	AWSRequestID   string
}

// Auditor records audit events. Record never fails the request.
type Auditor interface {
	Record(ctx context.Context, ev AuditEvent)
}

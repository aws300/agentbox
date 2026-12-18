package core

import (
	"context"
	"slices"
	"time"
)

// Kind is the category of a principal. A verified token matches exactly one.
type Kind string

const (
	// KindUser is a person calling for themself.
	KindUser Kind = "user"
	// KindDelegated is an agent acting for a person (the token has act).
	KindDelegated Kind = "delegated"
	// KindWorkload is an unattended workload acting as itself.
	KindWorkload Kind = "workload"
)

// Attr is a claim value handed to policy: a string or a set of strings.
type Attr struct {
	String string
	Set    []string
	IsSet  bool
}

// Principal is the identity behind one request. It is derived from a verified
// access token by the issuer's claim mapping and from nothing else.
//
// Subject and Actor are opaque: compare them whole, never parse them.
type Principal struct {
	// IssuerName is the registered name of the issuer; Issuer is its URL.
	IssuerName string
	Issuer     string
	Kind       Kind
	// Partition is the tenant boundary inside the issuer, in mapping order.
	Partition []string
	Subject   string
	// Actor is the agent acting for Subject. Empty unless Kind is delegated.
	Actor string

	// OwnerKey is the digest of (issuer, partition, kind, subject, actor).
	// Every resource is stored and looked up under it.
	OwnerKey string
	// UserKey is the digest of (issuer, partition, subject) for a user or a
	// delegated principal, and empty for a workload. It is equal for a user
	// and for an agent acting for that user, which is what lets the user
	// redeem a Live View request made by their agent.
	UserKey string
	// QuotaKey is what usage is metered by.
	QuotaKey string

	// Scopes is the access token's scope, split. The upper bound of this call.
	Scopes []string
	// Attributes are the mapped claims policy may read, by tag name.
	Attributes map[string]Attr
	// AWSTags are the mapped scalar claims projected to AWS session tags.
	AWSTags map[string]string

	// TokenID is a digest identifying the token in audit and revocation. It is
	// never the token and cannot be turned back into it.
	TokenID string
	// TokenHash is the SHA-256 of the access token as the request carried it,
	// base64url without padding (the "ath" of RFC 9449 §4.2). It lets a
	// capability check that something was issued for this very token
	// without ever holding the token. Never logged or audited.
	TokenHash string
	// ExpiresAt is the access token's exp. No new downstream call is started
	// after it, including one that would use cached credentials.
	ExpiresAt time.Time
}

// HasScope reports whether the token carries scope exactly.
func (p *Principal) HasScope(scope string) bool {
	return p != nil && slices.Contains(p.Scopes, scope)
}

// Expired reports whether the access token is past its expiry at now.
func (p *Principal) Expired(now time.Time) bool {
	return !now.Before(p.ExpiresAt)
}

type principalKey struct{}

// WithPrincipal returns ctx carrying p. Only token verification calls it.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the verified principal of the request, if any.
func PrincipalFrom(ctx context.Context) (*Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(*Principal)

	return p, ok && p != nil
}

// MustPrincipal returns the principal or an Unauthenticated error. Handlers
// call it first; a nil principal never reaches a capability.
func MustPrincipal(ctx context.Context) (*Principal, error) {
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return nil, Unauthenticated("no verified access token")
	}

	return p, nil
}

type requestIDKey struct{}

// WithRequestID returns ctx carrying the request ID used in audit records.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the request ID, or "" when none was set.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)

	return id
}

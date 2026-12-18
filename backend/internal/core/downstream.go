package core

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// AWSSessions carries identity to the AgentCore components that only accept
// IAM (Code Interpreter, Browser, Web Search, an IAM Runtime): layer 1 of
// docs/architecture.zh.md §5.7. The pod's own role can only sign with KMS;
// every AgentCore call must use a config obtained here.
type AWSSessions interface {
	// Config returns an AWS config whose credentials are a role session for
	// this principal: session tags from the issuer mapping and a source
	// identity derived from the owner key. It fails when the principal's
	// token has expired, even if credentials are cached.
	Config(ctx context.Context, p *Principal) (aws.Config, error)
	// Maintenance returns a config for the reaper role, which can only look
	// up and stop sessions. ownerKey is recorded as the source identity.
	Maintenance(ctx context.Context, ownerKey string) (aws.Config, error)
	// Workspace returns temporary credentials of the mount role that open
	// one access point of one file system and nothing else: the role's
	// session is narrowed by a session policy naming that access point. They
	// are for the box that mounts it, not for agentbox: nothing here calls
	// AWS with them. ownerKey is recorded as the source identity. Never
	// cached, logged or stored.
	Workspace(ctx context.Context, ownerKey string, mount WorkspaceMount) (aws.Credentials, error)
	// SourceIdentity is the value CloudTrail records for the principal.
	SourceIdentity(p *Principal) string
	// Region is the region every AgentCore resource lives in.
	Region() string
}

// WorkspaceMount names what the credentials of AWSSessions.Workspace open.
type WorkspaceMount struct {
	// RoleARN is the mount role of the environment.
	RoleARN string
	// FileSystemARN and AccessPointARN are the one file system and the one
	// access point of it the credentials are good for.
	FileSystemARN  string
	AccessPointARN string
	// Duration asked for. The credential mode may give less.
	Duration time.Duration
}

// Hop describes the next hop a relay token is minted for.
type Hop struct {
	// Audience is the single audience of the token: a gateway, a harness, a
	// runtime. Never agentbox itself.
	Audience string
	// Scopes are the scopes to assert, already checked for this call.
	Scopes []string
	// Attributes names the principal attributes to include as claims. Only
	// attributes mapped for the principal's issuer exist; reserved claim
	// names cannot be overridden.
	Attributes []string
}

// Relay re-signs a verified identity for exactly one downstream hop: layer 2
// of §5.7. The inbound token is never forwarded; an agent never sees a relay
// token.
type Relay interface {
	// Token mints a JWT for hop. It expires at the earlier of the principal's
	// token expiry and five minutes from now, and is refused once the
	// principal's token has expired.
	Token(ctx context.Context, p *Principal, hop Hop) (token string, expiresAt time.Time, err error)
}

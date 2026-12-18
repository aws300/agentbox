package core

import (
	"context"
	"time"
)

// The words a refused workspace grant is answered with. Each is the first
// word of the error's message; a trusted caller product recognises a refusal
// by it. They are part of the public API (protos/agentbox/v1/box.proto).
const (
	// WorkspaceNotEnabled: the environment has no workspace.
	WorkspaceNotEnabled = "workspace_not_enabled"
	// WorkspaceGrantInvalid: not a compact JWS signed with ES256 by a known key.
	WorkspaceGrantInvalid = "workspace_grant_invalid"
	// WorkspaceGrantAudience: the issuer or the audience is not a configured one.
	WorkspaceGrantAudience = "workspace_grant_audience"
	// WorkspaceGrantExpired: a time claim is missing, the grant is not valid
	// now, or it lives longer than allowed.
	WorkspaceGrantExpired = "workspace_grant_expired"
	// WorkspaceGrantBinding: the grant was not issued for the access token of
	// this request.
	WorkspaceGrantBinding = "workspace_grant_binding"
	// WorkspaceGrantScope: the grant names something the environment's
	// workspace does not allow.
	WorkspaceGrantScope = "workspace_grant_scope"
	// WorkspaceGrantReplayed: the grant was used before.
	WorkspaceGrantReplayed = "workspace_grant_replayed"
	// WorkspaceGrantKeys: the signer's keys cannot be obtained.
	WorkspaceGrantKeys = "workspace_grant_keys"
	// WorkspaceGrantMismatch: the box of that name exists with another
	// workspace, or with none.
	WorkspaceGrantMismatch = "workspace_grant_mismatch"
	// WorkspaceMountFailed: the box could not mount. Nothing is left behind.
	WorkspaceMountFailed = "workspace_mount_failed"
	// WorkspaceFlushTimeout is not an answer to a caller: it is what logs
	// and audit records say of a mounted box whose writes had not reached
	// the file system when the wait for them ended.
	WorkspaceFlushTimeout = "workspace_flush_timeout"
)

// WorkspaceRefusal is the error of a refused workspace grant: word, then a
// sentence that holds nothing of the grant or of the token.
func WorkspaceRefusal(code Code, word, detail string) *Error {
	return &Error{Code: code, Message: word + ": " + detail}
}

// WorkspaceGrant is a verified grant: the one access point a box may mount.
// It names nobody. The grant itself is not kept.
type WorkspaceGrant struct {
	// Type is "efs"; Mode is "rw"; MountPath is "/workspace".
	Type      string
	Mode      string
	MountPath string
	// FileSystemID and Region are the environment's; AccessPointARN is the
	// grant's, already checked against them.
	FileSystemID   string
	Region         string
	AccessPointARN string
	// ReplayKey and ExpiresAt are what Consume remembers the grant by; the
	// key is a digest of the issuer and the grant's jti.
	ReplayKey string
	ExpiresAt time.Time
	// holder is this verification's claim on the grant's single use.
	Holder string
}

// WorkspaceGrants verifies the signed grant a box creation may carry
// (docs/architecture.zh.md §6.1). Identity never comes from a grant.
type WorkspaceGrants interface {
	// Verify checks the grant for the environment and for the access token
	// of this request (tokenHash is Principal.TokenHash). A refusal is a
	// WorkspaceRefusal. It does not use the grant up.
	Verify(ctx context.Context, environment, grant, tokenHash string) (*WorkspaceGrant, error)
	// Consume uses the grant up: of any number of creations that present
	// it, one succeeds; the others are answered WorkspaceGrantReplayed.
	Consume(ctx context.Context, g *WorkspaceGrant) error
	// Restore gives a consumed grant back when the creation it was consumed
	// for created nothing.
	Restore(ctx context.Context, g *WorkspaceGrant)
}

package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// WorkspaceEFS is the only workspace type.
const WorkspaceEFS = "efs"

// WorkspaceMountPath is the only place a workspace is mounted at: the image
// fixes it (images/base, boxd-init), no configuration and no request can
// name another.
const WorkspaceMountPath = "/workspace"

// Limits and defaults of WorkspaceEnv.
const (
	// DefaultWorkspaceCredentials is how long the credentials handed to a box
	// are valid. One hour is what every credential mode can obtain: a role
	// assumed from another role (assume_role from the pod role) gets no more.
	DefaultWorkspaceCredentials = time.Hour
	minWorkspaceCredentials     = 15 * time.Minute
	maxWorkspaceCredentials     = 12 * time.Hour

	// DefaultWorkspaceFlush is how long the end of a box waits for its
	// writes to reach the file system; MaxWorkspaceFlush is the ceiling.
	DefaultWorkspaceFlush = 120 * time.Second
	MaxWorkspaceFlush     = 300 * time.Second

	// DefaultWorkspaceGrantLifetime is the longest a grant may live
	// (exp - iat); DefaultWorkspaceGrantSkew is the clock difference allowed.
	DefaultWorkspaceGrantLifetime = 300 * time.Second
	DefaultWorkspaceGrantSkew     = 30 * time.Second
	maxWorkspaceGrantSkew         = 2 * time.Minute

	// The lifecycle AgentCore gives a runtime that names none: 15 minutes
	// idle, 8 hours in all.
	DefaultRuntimeIdle     = 15 * time.Minute
	DefaultRuntimeLifetime = 8 * time.Hour
	// WorkspaceStopMargin is how long before AgentCore's own limit agentbox
	// has begun to end a mounted box, on top of the flush wait: the reaper's
	// interval and the time a stop takes.
	WorkspaceStopMargin = 2 * time.Minute
)

// WorkspaceEnv is the shared workspace of an environment: which file system
// its boxes may mount an access point of, who may sign the grant that names
// the access point, and the role the credentials of the mount come from.
//
// Everything here is the administrator's. A request contributes the grant
// and nothing else; the grant contributes the access point and nothing else.
type WorkspaceEnv struct {
	// Enabled turns the feature on. Off: a creation that carries a grant is
	// refused (workspace_not_enabled) and every box is what it was.
	Enabled bool `yaml:"enabled"`
	// Type is "efs", the default and the only one.
	Type string `yaml:"type"`
	// FileSystemID is the file system (fs-…) every grant must name.
	FileSystemID string `yaml:"file_system_id"`
	// Region of the file system. Default: aws.region.
	Region string `yaml:"region"`
	// AccountID owns the file system and its access points. Default: the
	// account of MountRoleARN.
	AccountID string `yaml:"account_id"`
	// MountRoleARN is the role whose sessions open the file system. Each
	// session is narrowed to one access point by a session policy.
	MountRoleARN string `yaml:"mount_role_arn"`
	// MountPath is "/workspace", the default and the only value.
	MountPath string `yaml:"mount_path"`
	// GrantIssuers are the products whose signed grants are accepted.
	GrantIssuers []GrantIssuer `yaml:"grant_issuers"`
	// GrantMaxLifetime is the longest exp - iat accepted. Default 300s.
	// GrantSkew is the clock difference allowed. Default 30s.
	GrantMaxLifetime Duration `yaml:"grant_max_lifetime"`
	GrantSkew        Duration `yaml:"grant_skew"`
	// CredentialDuration of the credentials a box holds. Default 1h, between
	// 15m and 12h; more than 1h needs aws.credential_mode web_identity and a
	// role whose MaxSessionDuration allows it. They are replaced when half
	// of it has passed.
	CredentialDuration Duration `yaml:"credential_duration"`
	// FlushTimeout is how long the end of a mounted box waits for its writes
	// to reach the file system before its session is stopped anyway.
	// Default 120s, at most 300s.
	FlushTimeout Duration `yaml:"flush_timeout"`
	// RuntimeIdleTimeout and RuntimeMaxLifetime are the lifecycle settings
	// the AgentCore runtime of the environment is registered with
	// (idleRuntimeSessionTimeout, maxLifetime). Defaults 15m and 8h, which
	// are AgentCore's own. A mounted box is ended by agentbox, flushed,
	// before either can end its session: its idle timeout and its lifetime
	// are capped below them.
	RuntimeIdleTimeout Duration `yaml:"runtime_idle_timeout"`
	RuntimeMaxLifetime Duration `yaml:"runtime_max_lifetime"`
}

// GrantIssuer is one signer of workspace grants.
type GrantIssuer struct {
	// Issuer is the grant's iss, compared whole. An identifier only: keys
	// are never looked for under it.
	Issuer string `yaml:"issuer"`
	// JWKSURI is where the signer's public keys are. https, or http on a
	// loopback host. Never taken from a grant.
	JWKSURI string `yaml:"jwks_uri"`
	// Audience is the grant's aud, compared whole: how the signer names
	// this agentbox.
	Audience string `yaml:"audience"`
}

var (
	workspaceFileSystem = regexp.MustCompile(`^fs-[0-9a-f]{8,40}$`)
	workspaceRegion     = regexp.MustCompile(`^[a-z]{2}(-[a-z]{2,12}){1,3}-[0-9]{1,2}$`)
	workspaceAccount    = regexp.MustCompile(`^[0-9]{12}$`)
	workspaceRole       = regexp.MustCompile(`^arn:(aws[a-z-]*):iam::([0-9]{12}):role/[\w+=,.@/-]{1,512}$`)
)

// Partition is the AWS partition of the mount role.
func (w *WorkspaceEnv) Partition() string {
	if m := workspaceRole.FindStringSubmatch(w.MountRoleARN); m != nil {
		return m[1]
	}

	return "aws"
}

// Account is the account of the file system.
func (w *WorkspaceEnv) Account() string {
	if w.AccountID != "" {
		return w.AccountID
	}

	if m := workspaceRole.FindStringSubmatch(w.MountRoleARN); m != nil {
		return m[2]
	}

	return ""
}

// FileSystemARN is the ARN of the file system.
func (w *WorkspaceEnv) FileSystemARN() string {
	return fmt.Sprintf("arn:%s:elasticfilesystem:%s:%s:file-system/%s",
		w.Partition(), w.Region, w.Account(), w.FileSystemID)
}

// AccessPointPrefix is what the ARN of every access point of the file
// system's account and region begins with.
func (w *WorkspaceEnv) AccessPointPrefix() string {
	return fmt.Sprintf("arn:%s:elasticfilesystem:%s:%s:access-point/", w.Partition(), w.Region, w.Account())
}

// Flush is the flush wait in effect.
func (w *WorkspaceEnv) Flush() time.Duration { return w.FlushTimeout.Or(DefaultWorkspaceFlush) }

// Credentials is the credential duration in effect.
func (w *WorkspaceEnv) Credentials() time.Duration {
	return w.CredentialDuration.Or(DefaultWorkspaceCredentials)
}

// MaxIdle is the longest idle timeout of a mounted box: agentbox must have
// begun to end the box before AgentCore ends an idle session.
func (w *WorkspaceEnv) MaxIdle() time.Duration {
	return w.RuntimeIdleTimeout.Or(DefaultRuntimeIdle) - WorkspaceStopMargin
}

// MaxLifetime is the longest lifetime of a mounted box: the flush must be
// over before AgentCore ends the session.
func (w *WorkspaceEnv) MaxLifetime() time.Duration {
	return w.RuntimeMaxLifetime.Or(DefaultRuntimeLifetime) - w.Flush() - WorkspaceStopMargin
}

// applyDefaults fills what a configuration may leave out.
func (w *WorkspaceEnv) applyDefaults(region string) {
	if !w.Enabled {
		return
	}

	if w.Type == "" {
		w.Type = WorkspaceEFS
	}

	if w.Region == "" {
		w.Region = region
	}

	if w.MountPath == "" {
		w.MountPath = WorkspaceMountPath
	}
}

func (w *WorkspaceEnv) validate(at string, e *Environment) error {
	if !w.Enabled {
		return nil
	}

	var errs []error

	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(at+format, args...)) }

	if e.Backend != BackendRuntime || e.Runtime.Daemon != "boxd" {
		add(": needs backend runtime with daemon boxd (an image with boxd-init)")
	}

	if e.Runtime.Auth == "jwt" {
		// The credentials of a mount are replaced, and its writes flushed,
		// by background steps, which cannot call a runtime with a JWT
		// authorizer.
		add(": needs a runtime with IAM inbound authentication")
	}

	if w.Type != WorkspaceEFS {
		add(".type: efs")
	}

	if !workspaceFileSystem.MatchString(w.FileSystemID) {
		add(".file_system_id: an EFS file system id (fs-…)")
	}

	if !workspaceRegion.MatchString(w.Region) {
		add(".region: an AWS region")
	}

	if !workspaceRole.MatchString(w.MountRoleARN) {
		add(".mount_role_arn: the ARN of an IAM role")
	}

	if w.AccountID != "" && !workspaceAccount.MatchString(w.AccountID) {
		add(".account_id: twelve digits")
	}

	if w.MountPath != WorkspaceMountPath {
		add(".mount_path: %s", WorkspaceMountPath)
	}

	if len(w.GrantIssuers) == 0 {
		add(".grant_issuers: at least one")
	}

	seen := map[string]bool{}

	for i, gi := range w.GrantIssuers {
		if gi.Issuer == "" || gi.Audience == "" {
			add(".grant_issuers[%d]: issuer and audience are required", i)
		}

		if seen[gi.Issuer] {
			add(".grant_issuers[%d].issuer %q is listed twice", i, gi.Issuer)
		}

		seen[gi.Issuer] = true

		if err := checkJWKSURI(gi.JWKSURI); err != nil {
			add(".grant_issuers[%d].jwks_uri: %v", i, err)
		}
	}

	if d := w.GrantMaxLifetime.D(); d < 0 || d > DefaultWorkspaceGrantLifetime {
		add(".grant_max_lifetime: at most %s", DefaultWorkspaceGrantLifetime)
	}

	if d := w.GrantSkew.D(); d < 0 || d > maxWorkspaceGrantSkew {
		add(".grant_skew: at most %s", maxWorkspaceGrantSkew)
	}

	if d := w.CredentialDuration.D(); d != 0 && (d < minWorkspaceCredentials || d > maxWorkspaceCredentials) {
		add(".credential_duration: between %s and %s", minWorkspaceCredentials, maxWorkspaceCredentials)
	}

	if d := w.FlushTimeout.D(); d < 0 || d > MaxWorkspaceFlush {
		add(".flush_timeout: at most %s", MaxWorkspaceFlush)
	}

	if w.MaxIdle() < time.Minute {
		add(".runtime_idle_timeout: at least %s", WorkspaceStopMargin+time.Minute)
	}

	if w.MaxLifetime() < 5*time.Minute {
		add(".runtime_max_lifetime: too short for a flush of %s", w.Flush())
	}

	return errors.Join(errs...)
}

// checkJWKSURI accepts https, and http for a loopback host only.
func checkJWKSURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errors.New("an https URL")
	}

	host := strings.ToLower(u.Hostname())
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"

	if u.Scheme != "https" && (u.Scheme != "http" || !loopback) {
		return errors.New("an https URL")
	}

	return nil
}

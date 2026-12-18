package box

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// The shared workspace of a box (docs/architecture.zh.md §6.1).
//
// A creation that carries a signed grant makes a box whose /workspace is one
// access point of the environment's file system. What this file keeps:
//
//   - The grant is verified for the environment and for the access token of
//     the request before anything is reserved, and used up when the record
//     is. It is never stored. The record keeps the access point (not a
//     secret) and the box's refresh key (a secret: Record.Meta, like the
//     environment variables of a box that is being created).
//   - The credentials of the mount are never stored. They are obtained from
//     core.AWSSessions for the one access point when the box is started and
//     each time they are replaced, and go to the box and nowhere else.
//   - A box that was asked to mount and did not is not created: its session
//     is ended and the reservation cleared.
//   - The credentials are replaced when half their life has passed, by the
//     reaper (Record.WakeAt), for as long as the box is ready.
//   - A mounted box is ended in two steps, whoever ends it: its writes are
//     flushed to the file system first, in the background, then its session
//     is stopped (finish.go).
//
// Nothing of this reaches a log, an audit record or an error beyond the
// words "mounted", the access point id and a reason word.

// Keys of Record.Meta of a box with a workspace.
const (
	// metaWSAccessPoint is the ARN of the access point the grant named.
	metaWSAccessPoint = "ws_access_point"
	// metaWSFileSystem and metaWSRegion are the environment's at creation.
	metaWSFileSystem = "ws_file_system"
	metaWSRegion     = "ws_region"
	// metaWSKey is the box's refresh key. A secret.
	metaWSKey = "ws_refresh_key"
	// metaWSMounted is set once the box has said that it mounted.
	metaWSMounted = "ws_mounted"
	// metaWSExpires is when the credentials the box holds expire (RFC 3339).
	metaWSExpires = "ws_credentials_expire"
	// metaWSFailures counts the replacements that failed in a row.
	metaWSFailures = "ws_refresh_failures"
	// metaWSFlushBy is when the wait for the flush of a stopping box ends
	// (RFC 3339); metaWSFlush is what the flush came to. metaStopReason is
	// why the box was stopped.
	metaWSFlushBy  = "ws_flush_by"
	metaWSFlush    = "ws_flush"
	metaStopReason = "stop_reason"
)

const (
	// defaultMountStartTimeout bounds the creation request of a box that
	// mounts: the image gives the mount 45 s, and its client 60 s.
	defaultMountStartTimeout = 100 * time.Second
	// refreshRetryMin and refreshRetryMax space out the attempts to replace
	// credentials after a failure.
	refreshRetryMin = time.Minute
	refreshRetryMax = 10 * time.Minute
	// flushSlack is added to the flush wait for the deadline of the whole
	// step: the calls around the flush itself.
	flushSlack = 40 * time.Second
)

// HasWorkspace reports whether the box of rec was created with a workspace.
func HasWorkspace(rec *core.Record) bool {
	return rec != nil && rec.Meta[metaWSAccessPoint] != ""
}

// mounted reports whether the box of rec has said that it mounted.
func mounted(rec *core.Record) bool { return rec.Meta[metaWSMounted] != "" }

// accessPointID is the id at the end of an access point ARN.
func accessPointID(arn string) string {
	if i := strings.LastIndexByte(arn, '/'); i >= 0 {
		return arn[i+1:]
	}

	return ""
}

// newRefreshKey is 256 random bits, base64url: what the image accepts
// (images/base, initwire: 32 to 128 characters of that alphabet).
func newRefreshKey() string {
	var b [32]byte

	_, err := rand.Read(b[:])
	if err != nil {
		panic("agentbox: crypto/rand: " + err.Error())
	}

	return base64.RawURLEncoding.EncodeToString(b[:])
}

// verifyGrant checks the grant of a creation. Authentication and
// authorization have passed; the grant relaxes neither.
func (s *Service) verifyGrant(
	ctx context.Context, p *core.Principal, env *config.Environment, be Backend, grant string,
) (*core.WorkspaceGrant, error) {
	wb, can := be.(WorkspaceBackend)
	if s.grants == nil || !env.Workspace.Enabled || !can || !wb.SupportsWorkspace(env) {
		return nil, core.WorkspaceRefusal(core.CodeUnsupported, core.WorkspaceNotEnabled,
			"this environment has no workspace; create the box without a grant")
	}

	g, err := s.grants.Verify(ctx, env.Name, grant, p.TokenHash)
	if err != nil {
		return nil, asCoreError(err)
	}

	return g, nil
}

// withWorkspace puts the verified grant into a new record and caps its
// lifetime and its idle timeout below those of the runtime, so that agentbox
// ends the box, flushed, before AgentCore ends its session.
func withWorkspace(rec *core.Record, env *config.Environment, g *core.WorkspaceGrant) {
	setMeta(rec, metaWSAccessPoint, g.AccessPointARN)
	rec.Meta[metaWSFileSystem] = g.FileSystemID
	rec.Meta[metaWSRegion] = g.Region
	rec.Meta[metaWSKey] = newRefreshKey()

	ws := &env.Workspace

	if end := rec.CreatedAt.Add(ws.MaxLifetime()); end.Before(rec.ExpiresAt) {
		rec.ExpiresAt = end
	}

	rec.IdleTimeout = min(rec.IdleTimeout, ws.MaxIdle())
}

// mismatch answers a named creation with a grant that found a box with
// another workspace or with none.
func mismatch(name string) *core.Error {
	return core.WorkspaceRefusal(core.CodeUnsupported, core.WorkspaceGrantMismatch,
		"the box named \""+name+"\" exists with another workspace or with none")
}

// mountFailure is the answer to a creation whose box did not mount.
func mountFailure(code string, cause error) *core.Error {
	e := core.WorkspaceRefusal(core.CodeUnavailable, core.WorkspaceMountFailed,
		"the box could not mount its workspace ("+code+"); it was not created")
	e.Cause = cause

	return e
}

// mount obtains the credentials of rec's access point and returns what the
// backend hands to the box.
func (s *Service) mount(ctx context.Context, env *config.Environment, rec *core.Record) (*Mount, error) {
	ws := &env.Workspace
	if !ws.Enabled {
		return nil, core.Unsupported("the workspace of environment %q was turned off", env.Name)
	}

	arn := rec.Meta[metaWSAccessPoint]

	creds, err := s.aws.Workspace(ctx, rec.OwnerKey, core.WorkspaceMount{
		RoleARN:        ws.MountRoleARN,
		FileSystemARN:  ws.FileSystemARN(),
		AccessPointARN: arn,
		Duration:       ws.Credentials(),
	})
	if err != nil {
		return nil, asCoreError(err)
	}

	m := s.mountOf(rec)
	m.Credentials = creds

	return m, nil
}

// mountOf is the mount of rec without credentials.
func (s *Service) mountOf(rec *core.Record) *Mount {
	return &Mount{
		Type:          config.WorkspaceEFS,
		FileSystemID:  rec.Meta[metaWSFileSystem],
		AccessPointID: accessPointID(rec.Meta[metaWSAccessPoint]),
		Region:        rec.Meta[metaWSRegion],
		RefreshKey:    rec.Meta[metaWSKey],
	}
}

// delivered records in rec that the box holds credentials that expire at
// expires, and when to replace them: when half of what is left has passed.
func (s *Service) delivered(rec *core.Record, expires time.Time) {
	now := s.now()

	setMeta(rec, metaWSMounted, "1")
	rec.Meta[metaWSExpires] = expires.UTC().Format(time.RFC3339)
	delete(rec.Meta, metaWSFailures)

	rec.WakeAt = now.Add(max(expires.Sub(now)/2, time.Minute))
}

// mountFailed ends a creation whose box did not mount: nothing of it is
// left. The session was stopped by the backend, or is stopped here; when
// neither worked the record goes the way of every stop, for the reaper to
// finish.
func (s *Service) mountFailed(
	ctx context.Context, p *core.Principal, sess Session, be Backend, merr *MountError, holder string,
) error {
	rec := sess.Record

	s.log.WarnContext(ctx, "box: workspace not mounted", "box_id", rec.ID, "environment", rec.Environment,
		"access_point", accessPointID(rec.Meta[metaWSAccessPoint]), "code", merr.Code)

	stopped := merr.Stopped
	if !stopped {
		sctx, cancel := context.WithTimeout(ctx, s.stopTimeout)
		stopped = be.Stop(sctx, sess) == nil

		cancel()
	}

	if stopped {
		s.forget(ctx, rec)
	} else {
		_, err := s.shutdown(ctx, rec, p, holder, core.WorkspaceMountFailed)
		if err != nil {
			s.log.WarnContext(ctx, "box: stop a box that did not mount", "box_id", rec.ID, "error", err)
		}
	}

	return mountFailure(merr.Code, nil)
}

// refreshDue reports whether the credentials of a ready box are to be
// replaced now.
func refreshDue(rec *core.Record, now time.Time) bool {
	return rec.State == core.StateReady && mounted(rec) && !rec.WakeAt.IsZero() && !now.Before(rec.WakeAt)
}

// refresh replaces the credentials of a ready, mounted box. It is the
// reaper's: one replica at a time, with the maintenance credentials.
func (s *Service) refresh(ctx context.Context, rec *core.Record) error {
	env, be, ok := s.environment(rec.Environment)
	wb, can := be.(WorkspaceBackend)

	if !ok || !can {
		// The environment is gone: nothing can be sent to the box. It runs
		// on until it ends; look again later.
		return s.refreshFailed(ctx, rec, core.Unsupported("the environment of the box is gone"))
	}

	ctx, cancel := context.WithTimeout(ctx, s.stopTimeout)
	defer cancel()

	m, err := s.mount(ctx, env, rec)
	if err != nil {
		return s.refreshFailed(ctx, rec, err)
	}

	awsCfg, err := s.aws.Maintenance(ctx, rec.OwnerKey)
	if err != nil {
		return s.refreshFailed(ctx, rec, asCoreError(err))
	}

	tctx, trace := WithCallTrace(ctx)
	err = wb.RefreshWorkspace(tctx, Session{AWS: awsCfg, Env: env, Record: rec, Workspace: m})
	s.auditStep(ctx, nil, rec, core.ActionBoxCreate, "workspace_refresh", trace, err)

	if errors.Is(err, ErrWorkspaceGone) {
		// The mounted session has ended by itself; what answered is a new,
		// empty one. End the box.
		s.log.WarnContext(ctx, "box: the session of a mounted box has ended", "box_id", rec.ID)

		_, serr := s.shutdown(ctx, rec, nil, "", FlushGone)

		return serr
	}

	if err != nil {
		return s.refreshFailed(ctx, rec, err)
	}

	s.delivered(rec, m.Credentials.Expires)

	err = s.store.Update(ctx, rec)
	if err != nil && !core.IsCode(err, core.CodeConflict) {
		return storeErr(err)
	}

	// On a conflict the record changed under the reaper (it is being
	// stopped): the next sweep decides again.
	s.log.InfoContext(ctx, "box: workspace credentials replaced", "box_id", rec.ID,
		"expires_at", m.Credentials.Expires.UTC().Format(time.RFC3339))

	return nil
}

// refreshFailed records a replacement that failed and when to try again. A
// box whose credentials keep failing is reported, each time, by its id, the
// count and the class of the failure; never by anything of the credentials.
func (s *Service) refreshFailed(ctx context.Context, rec *core.Record, cause error) error {
	now := s.now()
	failures, _ := strconv.Atoi(rec.Meta[metaWSFailures])
	failures++

	wait := refreshRetryMin << min(failures-1, 4)
	wait = min(wait, refreshRetryMax)

	setMeta(rec, metaWSFailures, strconv.Itoa(failures))
	rec.WakeAt = now.Add(wait)

	class := errClass(cause)

	var merr *MountError
	if errors.As(cause, &merr) {
		class = merr.Code
	}

	expires, _ := time.Parse(time.RFC3339, rec.Meta[metaWSExpires])
	attrs := []any{
		"box_id", rec.ID, "environment", rec.Environment, "failures", failures, "class", class,
		"credentials_expire_at", rec.Meta[metaWSExpires], "retry_in", wait.String(),
	}

	if !expires.IsZero() && !now.Before(expires) {
		s.log.ErrorContext(ctx, "box: workspace credentials have expired and cannot be replaced", attrs...)
	} else {
		s.log.WarnContext(ctx, "box: workspace credentials not replaced", attrs...)
	}

	err := s.store.Update(ctx, rec)
	if err != nil && !core.IsCode(err, core.CodeConflict) {
		return storeErr(err)
	}

	return nil
}

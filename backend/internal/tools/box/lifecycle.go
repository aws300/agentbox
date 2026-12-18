package box

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// The lifecycle of a box (docs/architecture.zh.md §6.1):
//
//	Reserve ──► creating ──► ready ──► stopping ──► stopped ──► purged
//	               │                      ▲
//	               └──────────────────────┘ (stop during creation)
//
// Rules this file keeps:
//
//   - The record, its name and its quota slot exist before any downstream
//     request is sent, and the request only ever carries the identifiers
//     stored in the record.
//   - One creation lease per box decides who may send the downstream creation
//     request. Whoever holds it knows that no other request is in flight.
//   - Every state change compares the record version, so a late write never
//     overwrites a newer state.
//   - The quota slot is released by Store.Release only, which does it once.

// Create implements API.
func (s *Service) Create(ctx context.Context, req CreateRequest) (*Box, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	env, be, ok := s.environment(req.Environment)
	if !ok {
		return nil, core.NotFound("environment")
	}

	err = s.authz.Check(ctx, p, core.ActionBoxCreate, core.Environment(env.Name, ""))
	if err != nil {
		return nil, err
	}

	if be == nil {
		return nil, core.Unsupported("environment %q is not available", env.Name)
	}

	if req.IdleTimeout < 0 {
		return nil, core.Invalid("idle_timeout must not be negative")
	}

	if len(req.Name) > maxNameLen {
		return nil, core.Invalid("name is longer than %d characters", maxNameLen)
	}

	if len(req.Env) > 0 {
		err = checkEnv(req.Env)
		if err != nil {
			return nil, err
		}

		if eb, can := be.(EnvBackend); !can || !eb.SupportsEnv(env) {
			return nil, core.Unsupported("environment %q does not take environment variables", env.Name)
		}
	}

	// The grant, after authentication and authorization and before anything
	// is reserved. It adds the access point to mount and nothing else.
	var grant *core.WorkspaceGrant

	if req.WorkspaceGrant != "" {
		grant, err = s.verifyGrant(ctx, p, env, be, req.WorkspaceGrant)
		if err != nil {
			return nil, err
		}
	}

	now := s.now()
	rec := newRecord(p, env, req, now, s.createWindow)

	if grant != nil {
		withWorkspace(rec, env, grant)
	}

	be.Prepare(env, rec)

	// Two rounds: the second one is for a name whose retention has ended but
	// which the reaper has not purged yet.
	for range 2 {
		// A grant makes one box: it is used up before the reservation and
		// given back when the reservation made nothing new.
		if grant != nil {
			err = s.grants.Consume(ctx, grant)
			if err != nil {
				return nil, asCoreError(err)
			}
		}

		existing, created, rerr := s.store.Reserve(ctx, rec, s.cfg.Quotas.MaxBoxes)
		if rerr != nil {
			if grant != nil {
				s.grants.Restore(context.WithoutCancel(ctx), grant)
			}

			return nil, storeErr(rerr)
		}

		if created {
			return s.await(ctx, p, env, be, existing)
		}

		if grant != nil {
			s.grants.Restore(context.WithoutCancel(ctx), grant)
		}

		if existing.State == core.StateStopped && now.After(existing.RetainUntil) {
			rerr = s.purge(ctx, existing)
			if rerr != nil {
				return nil, rerr
			}

			continue
		}

		if existing.ParamsHash != rec.ParamsHash {
			return nil, core.Conflict("a box named %q already exists with other parameters", req.Name)
		}

		// The box of that name is returned with the workspace it has. A
		// grant for another access point, or for a box that has none, is
		// refused: it is never silently dropped.
		if grant != nil && existing.Meta[metaWSAccessPoint] != grant.AccessPointARN &&
			existing.State != core.StateStopping && existing.State != core.StateStopped {
			return nil, mismatch(req.Name)
		}

		return s.await(ctx, p, env, be, existing)
	}

	return nil, core.Unavailable("the box name is being released; retry", time.Second, nil)
}

// newRecord is the record of a new box. Everything in it comes from the
// verified principal, the environment and the clock; only the name and the
// requested idle timeout come from the caller.
func newRecord(
	p *core.Principal, env *config.Environment, req CreateRequest, now time.Time, createWindow time.Duration,
) *core.Record {
	ttl := env.MaxSessionTTL.Or(defaultSessionTTL)

	var meta map[string]string

	if len(req.Env) > 0 {
		// A map of strings always encodes.
		raw, _ := json.Marshal(req.Env)
		meta = map[string]string{metaEnv: string(raw)}
	}

	return &core.Record{
		Meta:               meta,
		ID:                 core.NewID(),
		Kind:               core.RecordBox,
		OwnerKey:           p.OwnerKey,
		QuotaKey:           p.QuotaKey,
		UserKey:            p.UserKey,
		Name:               req.Name,
		Environment:        env.Name,
		EnvironmentVersion: env.Version,
		ParamsHash:         paramsHash(env.Name, req.IdleTimeout, req.Env),
		Downstream:         map[string]string{},
		CreatedAt:          now,
		UpdatedAt:          now,
		CreateDeadline:     now.Add(createWindow),
		ExpiresAt:          now.Add(ttl),
		IdleTimeout:        effectiveIdle(env, req.IdleTimeout, ttl),
		LastActive:         now,
	}
}

// purge deletes a stopped record whose retention is over.
func (s *Service) purge(ctx context.Context, rec *core.Record) error {
	// Normally a no-op: the slot was released when the box stopped. It
	// covers a replica that died between the two writes.
	err := s.store.Release(ctx, rec, false)
	if err != nil {
		return storeErr(err)
	}

	return storeErr(s.store.Purge(ctx, rec))
}

// await brings a reserved record to ready, or waits for whoever is doing so.
// rec was created by this call or by an earlier one with the same parameters.
func (s *Service) await(
	ctx context.Context, p *core.Principal, env *config.Environment, be Backend, rec *core.Record,
) (*Box, error) {
	holder := core.NewID()

	wait := time.NewTimer(s.cfg.Quotas.CreateWait.Or(defaultCreateWait))
	defer wait.Stop()

	for {
		switch rec.State {
		case core.StateReady:
			return s.existingReady(ctx, p, rec)
		case core.StateStopping, core.StateStopped:
			return nil, retained(rec)
		case core.StateCreating:
		}

		got, err := s.store.AcquireLease(ctx, createLeaseKey(rec.ID), holder, s.leaseTTL())
		if err != nil {
			return nil, storeErr(err)
		}

		if got {
			b, derr := s.drive(ctx, p, env, be, rec.ID, holder)

			lerr := s.store.ReleaseLease(context.WithoutCancel(ctx), createLeaseKey(rec.ID), holder)
			if lerr != nil {
				s.log.WarnContext(ctx, "box: release creation lease", "box_id", rec.ID, "error", lerr)
			}

			return b, derr
		}

		// Another request is creating this box: share its result.
		select {
		case <-ctx.Done():
			return nil, core.Unavailable("box is being created; retry with the same name", time.Second, ctx.Err())
		case <-wait.C:
			return nil, core.Unavailable("box is being created; retry with the same name", 2*time.Second, nil)
		case <-time.After(s.poll):
		}

		rec, err = s.store.Get(ctx, p.OwnerKey, core.RecordBox, rec.ID)
		if err != nil {
			if core.IsCode(err, core.CodeNotFound) {
				// The creation failed for certain and its reservation is gone.
				return nil, core.Unavailable("box creation failed; retry", time.Second, nil)
			}

			return nil, storeErr(err)
		}
	}
}

// existingReady answers a repeated named creation whose box is ready.
func (s *Service) existingReady(ctx context.Context, p *core.Principal, rec *core.Record) (*Box, error) {
	reason := over(rec, s.now())
	if reason == "" {
		return s.view(rec), nil
	}

	// The box is over but not stopped yet. Stop it now; its name stays
	// retained like after any stop.
	_, err := s.shutdown(ctx, rec, p, "", reason)
	if err != nil {
		s.log.WarnContext(ctx, "box: stop expired box", "box_id", rec.ID, "error", err)
	}

	return nil, retained(rec)
}

func retained(rec *core.Record) *core.Error {
	if rec.Name == "" {
		return core.Conflict("the box was stopped while it was being created")
	}

	return core.Conflict("the box named %q was stopped and its name is still retained", rec.Name)
}

// drive sends the downstream creation request for the box and records the
// result. The caller holds the creation lease as holder.
func (s *Service) drive(
	ctx context.Context, p *core.Principal, env *config.Environment, be Backend, id, holder string,
) (*Box, error) {
	rec, first, done, err := s.claim(ctx, p, id, holder)
	if err != nil || done != nil {
		return done, err
	}

	// From here on the caller going away must not turn a creation into an
	// unknown result or lose the write-back.
	wctx := context.WithoutCancel(ctx)

	awsCfg, err := s.aws.Config(ctx, p)
	if err != nil {
		// Nothing was sent by this attempt.
		if first {
			s.forget(wctx, rec)
		}

		return nil, asCoreError(err)
	}

	// Make sure the lease outlives the request we are about to send.
	held, err := s.store.RenewLease(ctx, createLeaseKey(id), holder, s.leaseTTL())
	if err != nil || !held {
		if first {
			s.forget(wctx, rec)
		}

		return nil, core.Unavailable("box creation was interrupted; retry with the same name", time.Second, err)
	}

	sess := Session{AWS: awsCfg, Env: env, Record: rec, Principal: p, Vars: varsOf(rec)}
	timeout, step := s.startTimeout, "start"

	if HasWorkspace(rec) {
		// The credentials of the one access point, for the box alone.
		sess.Workspace, err = s.mount(ctx, env, rec)
		if err != nil {
			if first {
				s.forget(wctx, rec)

				return nil, mountFailure("workspace_credentials", err)
			}

			return nil, core.Unavailable("box creation result is not known yet; retry with the same name",
				5*time.Second, err)
		}

		timeout, step = s.mountStartTimeout, "start: workspace "+accessPointID(rec.Meta[metaWSAccessPoint])
	}

	sctx, cancel := context.WithTimeout(wctx, timeout)
	sctx, trace := WithCallTrace(sctx)
	err = be.Start(sctx, sess)

	cancel()
	s.auditStep(ctx, p, rec, core.ActionBoxCreate, step, trace, err)

	if merr, is := errors.AsType[*MountError](err); is {
		return nil, s.mountFailed(wctx, p, sess, be, merr, holder)
	}

	if err != nil {
		return nil, s.startFailed(wctx, rec, first, err)
	}

	return s.commitReady(wctx, p, sess, holder)
}

// claim re-reads the box under the creation lease and decides whether a
// creation request may be sent. It returns the record to create and whether
// this is the first request ever sent for it; or done, the answer when there
// is nothing to send.
func (s *Service) claim(
	ctx context.Context, p *core.Principal, id, holder string,
) (rec *core.Record, first bool, done *Box, err error) {
	for i := 0; ; i++ {
		rec, err = s.store.Get(ctx, p.OwnerKey, core.RecordBox, id)
		if err != nil {
			if core.IsCode(err, core.CodeNotFound) {
				return nil, false, nil, core.Unavailable("box creation failed; retry", time.Second, nil)
			}

			return nil, false, nil, storeErr(err)
		}

		if rec.State != core.StateCreating {
			done, err = s.settled(ctx, p, rec, holder)

			return nil, false, done, err
		}

		if !s.now().Before(rec.CreateDeadline) {
			// Past the window in which a re-sent request is known to be
			// idempotent: the reaper reconciles, nobody re-sends.
			return nil, false, nil,
				core.Unavailable("box creation is being reconciled; retry later", 10*time.Second, nil)
		}

		if rec.Meta[metaStartSent] != "" {
			return rec, false, nil, nil
		}

		// Record that a request is about to be sent, before sending it.
		setMeta(rec, metaStartSent, "1")

		err = s.store.Update(context.WithoutCancel(ctx), rec)
		if err == nil {
			return rec, true, nil, nil
		}

		if !core.IsCode(err, core.CodeConflict) || i >= 3 {
			return nil, false, nil, storeErr(err)
		}
	}
}

// settled answers a creation whose record has left the creating state while
// the caller was acquiring the lease.
func (s *Service) settled(ctx context.Context, p *core.Principal, rec *core.Record, holder string) (*Box, error) {
	switch rec.State {
	case core.StateReady:
		return s.existingReady(ctx, p, rec)
	case core.StateStopping:
		// Stopped during creation and nobody is creating any more: finish
		// the stop.
		_, err := s.shutdown(ctx, rec, p, holder, "stop")
		if err != nil {
			s.log.WarnContext(ctx, "box: finish interrupted stop", "box_id", rec.ID, "error", err)
		}
	case core.StateStopped, core.StateCreating:
	}

	return nil, retained(rec)
}

// startFailed decides what a failed creation request means for the
// reservation.
func (s *Service) startFailed(ctx context.Context, rec *core.Record, first bool, err error) error {
	if core.IsCode(err, core.CodeUnavailable) {
		// Unknown result: keep the name and the slot.
		e := core.AsError(err)
		if e.RetryAfter == 0 {
			e.RetryAfter = 2 * time.Second
		}

		return e
	}

	if first {
		// No session was created, by this attempt or by any other.
		s.forget(ctx, rec)

		return asCoreError(err)
	}

	// This attempt created nothing, but an earlier one may have.
	return core.Unavailable("box creation result is not known yet; retry with the same name", 5*time.Second, err)
}

// forget clears a reservation that provably created nothing.
func (s *Service) forget(ctx context.Context, rec *core.Record) {
	err := s.store.Release(ctx, rec, true)
	if err != nil {
		// The reaper writes the reservation off after the create deadline.
		s.log.WarnContext(ctx, "box: clear failed reservation", "box_id", rec.ID, "error", err)
	}
}

// commitReady records a successful creation. If the box was stopped in the
// meantime, the session that was just created is only stopped.
func (s *Service) commitReady(ctx context.Context, p *core.Principal, sess Session, holder string) (*Box, error) {
	rec := sess.Record

	for range 4 {
		rec.State = core.StateReady
		rec.LastActive = s.now()
		// Delivered by Start; nothing needs them any more.
		dropVars(rec)

		if sess.Workspace != nil {
			s.delivered(rec, sess.Workspace.Credentials.Expires)
		}

		err := s.store.Update(ctx, rec)
		if err == nil {
			return s.view(rec), nil
		}

		if !core.IsCode(err, core.CodeConflict) && !core.IsCode(err, core.CodeNotFound) {
			// The session exists but could not be recorded. The slot is
			// kept; a retry re-sends the same identifiers and gets it back.
			return nil, storeErr(err)
		}

		cur, gerr := s.store.Get(ctx, rec.OwnerKey, core.RecordBox, rec.ID)
		if gerr != nil {
			if !core.IsCode(gerr, core.CodeNotFound) {
				return nil, storeErr(gerr)
			}

			// The reservation was written off. Do not leave a session behind.
			s.stopOrphan(ctx, p, sess)

			return nil, core.Conflict("the box was removed while it was being created")
		}

		mergeDownstream(cur, rec)

		if cur.State == core.StateCreating {
			rec = cur
			sess.Record = cur

			continue
		}

		// A late success after a stop request: only stop the session.
		sess.Record = cur
		if cur.State == core.StateStopped {
			s.stopOrphan(ctx, p, sess)
		} else {
			_, serr := s.shutdown(ctx, cur, p, holder, "stop")
			if serr != nil {
				s.log.WarnContext(ctx, "box: stop after late creation", "box_id", cur.ID, "error", serr)
			}
		}

		return nil, retained(cur)
	}

	return nil, core.Unavailable("box is busy; retry with the same name", time.Second, nil)
}

// stopOrphan ends a session whose record no longer wants it.
func (s *Service) stopOrphan(ctx context.Context, p *core.Principal, sess Session) {
	_, be, ok := s.environment(sess.Record.Environment)
	if !ok || be == nil {
		return
	}

	sctx, cancel := context.WithTimeout(ctx, s.stopTimeout)
	defer cancel()

	sctx, trace := WithCallTrace(sctx)
	err := be.Stop(sctx, sess)
	s.auditStep(ctx, p, sess.Record, core.ActionBoxStop, "stop", trace, err)

	if err != nil {
		s.log.WarnContext(ctx, "box: stop orphaned session", "box_id", sess.Record.ID, "error", err)
	}
}

// Stop implements API.
func (s *Service) Stop(ctx context.Context, boxID string) (*Box, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	rec, err := s.load(ctx, p, boxID)
	if err != nil {
		return nil, err
	}

	err = s.authz.Check(ctx, p, core.ActionBoxStop, core.Environment(rec.Environment, rec.ID))
	if err != nil {
		return nil, err
	}

	if rec.State == core.StateStopped {
		return s.view(rec), nil
	}

	rec, err = s.shutdown(ctx, rec, p, "", "stop")
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return nil, core.NotFound("box")
		}

		return nil, err
	}

	return s.view(rec), nil
}

// shutdown drives rec to stopped: mark stopping, end the downstream session,
// release the quota slot once, mark stopped. It is the one path for a stop
// request, an expiry, a late creation and the reaper.
//
// p is nil for a background step, which uses the maintenance credentials.
// holder is the creation lease the caller already holds, or "". It returns
// the latest record; a box whose creation is still in flight elsewhere is
// left in stopping for the creator to finish.
func (s *Service) shutdown(
	ctx context.Context, rec *core.Record, p *core.Principal, holder, reason string,
) (*core.Record, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.stopTimeout)
	defer cancel()

	// 1. Refuse new work first.
	rec, err := s.markStopping(ctx, rec, reason)
	if err != nil || rec.State == core.StateStopped {
		return rec, err
	}

	// 2. A box stopped during its creation: the downstream request may still
	// be in flight. Only the holder of the creation lease knows it is not.
	if rec.Meta[metaInterrupted] != "" && holder == "" {
		holder = core.NewID()

		got, lerr := s.store.AcquireLease(ctx, createLeaseKey(rec.ID), holder, s.leaseTTL())
		if lerr != nil {
			return rec, storeErr(lerr)
		}

		if !got {
			return rec, nil
		}

		defer func() {
			lerr = s.store.ReleaseLease(ctx, createLeaseKey(rec.ID), holder)
			if lerr != nil {
				s.log.WarnContext(ctx, "box: release creation lease", "error", lerr)
			}
		}()

		// The creator may have finished the stop while we took the lease.
		cur, gerr := s.store.Get(ctx, rec.OwnerKey, core.RecordBox, rec.ID)
		if gerr != nil || cur.State == core.StateStopped {
			return cur, storeErr(gerr)
		}

		rec = cur
	}

	// 2a. A box with a mounted workspace is flushed first, in the
	// background (finish.go), which then comes back here. The caller is
	// answered now, with the box stopping.
	if flushPending(rec) {
		s.finishLater(rec)

		return rec, nil
	}

	// 3. End the downstream session.
	err = s.stopDownstream(ctx, rec, p, reason)
	if err != nil {
		return rec, err
	}

	// 4. Release the slot, then record the final state. In this order a
	// replica dying in between leaves a stopping record that the reaper
	// finishes; Release does nothing the second time.
	err = s.store.Release(ctx, rec, false)
	if err != nil {
		return rec, storeErr(err)
	}

	return s.markStopped(ctx, rec)
}

// markStopping moves a creating or ready record to stopping. A record that
// is already stopping or stopped is returned as it is.
//
// For a box with a mounted workspace the same write records why it is
// stopped and until when its flush is waited for, so that the wait is one
// wait however many replicas take the step up.
func (s *Service) markStopping(ctx context.Context, rec *core.Record, reason string) (*core.Record, error) {
	for i := 0; rec.State == core.StateCreating || rec.State == core.StateReady; i++ {
		if rec.State == core.StateCreating {
			setMeta(rec, metaInterrupted, "1")
		} else if mounted(rec) {
			by := s.now().Add(s.flushWait(rec.Environment) + flushSlack)
			setMeta(rec, metaWSFlushBy, by.UTC().Format(time.RFC3339Nano))
			rec.Meta[metaStopReason] = reason
		}

		rec.State = core.StateStopping
		rec.WakeAt = time.Time{}

		err := s.store.Update(ctx, rec)
		if err == nil {
			break
		}

		if !core.IsCode(err, core.CodeConflict) || i >= 3 {
			return rec, storeErr(err)
		}

		cur, err := s.store.Get(ctx, rec.OwnerKey, core.RecordBox, rec.ID)
		if err != nil {
			return rec, storeErr(err)
		}

		rec = cur
	}

	return rec, nil
}

// markStopped records the final state and starts the name retention.
func (s *Service) markStopped(ctx context.Context, rec *core.Record) (*core.Record, error) {
	for i := 0; ; i++ {
		rec.State = core.StateStopped
		rec.RetainUntil = s.now().Add(s.retention())
		dropVars(rec)

		err := s.store.Update(ctx, rec)
		if err == nil {
			return rec, nil
		}

		if !core.IsCode(err, core.CodeConflict) || i >= 3 {
			return rec, storeErr(err)
		}

		cur, gerr := s.store.Get(ctx, rec.OwnerKey, core.RecordBox, rec.ID)
		if gerr != nil {
			return rec, storeErr(gerr)
		}

		rec = cur
		if rec.State == core.StateStopped {
			return rec, nil
		}
	}
}

// stopDownstream ends the session of rec with the caller's or the
// maintenance credentials.
func (s *Service) stopDownstream(ctx context.Context, rec *core.Record, p *core.Principal, reason string) error {
	env, be, ok := s.environment(rec.Environment)
	if !ok || be == nil {
		// The environment was removed from the configuration. The session
		// cannot be addressed any more and ends at its own timeout.
		s.log.WarnContext(ctx, "box: environment of a stopping box is gone", "box_id", rec.ID,
			"environment", rec.Environment)

		return nil
	}

	var (
		sess = Session{Env: env, Record: rec, Principal: p}
		err  error
	)

	if p != nil {
		sess.AWS, err = s.aws.Config(ctx, p)
	} else {
		sess.AWS, err = s.aws.Maintenance(ctx, rec.OwnerKey)
	}

	if err != nil {
		return asCoreError(err)
	}

	tctx, trace := WithCallTrace(ctx)
	err = be.Stop(tctx, sess)
	s.auditStep(ctx, p, rec, core.ActionBoxStop, reason, trace, err)

	if err != nil {
		return core.Unavailable("the box is stopping", 5*time.Second, err)
	}

	return nil
}

// asCoreError returns err as an *core.Error; anything else is internal.
func asCoreError(err error) error {
	if err == nil {
		return nil
	}

	return core.AsError(err)
}

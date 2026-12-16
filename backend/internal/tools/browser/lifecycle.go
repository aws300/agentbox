package browser

import (
	"context"
	"fmt"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// StartRequest selects a browser environment by name. Nothing else about the
// browser can be chosen by a caller.
type StartRequest struct {
	// Environment defaults to DefaultEnvironment.
	Environment string
	// Name is optional and makes the start safe to retry.
	Name string
	// Profile is the optional name of a saved profile of the caller.
	Profile string
}

// Start starts a browser session (actions browser:start, and browser:profile
// when a profile is named).
//
// A named start is idempotent within the owner: the same name with the same
// parameters returns the existing browser, with other parameters or after a
// stop it is a conflict. The record, the name and the quota slot are written
// before AWS is called; when the result of the AWS call is not known the slot
// stays held and the caller retries with the same name.
func (s *Service) Start(ctx context.Context, req StartRequest) (*Browser, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	if req.Environment == "" {
		req.Environment = DefaultEnvironment
	}

	if !validName(req.Name) || !validName(req.Profile) || !validName(req.Environment) {
		return nil, core.Invalid("name, profile and environment: letters, digits, '.', '_' and '-', at most 63")
	}

	res := core.Environment(req.Environment, "")

	err = s.authz.Check(ctx, p, core.ActionBrowserStart, res)
	if err != nil {
		return nil, err
	}

	if req.Profile != "" {
		err = s.authz.Check(ctx, p, core.ActionBrowserProfile, res)
		if err != nil {
			return nil, err
		}
	}

	env, ok := s.environment(req.Environment)
	if !ok {
		return nil, core.NotFound("browser environment")
	}

	now := s.now()
	rec := s.newRecord(p, env, req, now)

	stored, created, err := s.store.Reserve(ctx, rec, s.cfg.Quotas.MaxBrowsers)
	if err != nil {
		return nil, err
	}

	if stored != nil {
		rec = stored
	}

	if !created {
		return s.join(ctx, p, rec, paramsHash(req.Environment, req.Profile))
	}

	holder := core.NewID()

	got, err := s.store.AcquireLease(ctx, createLeaseKey(rec.ID), holder, callTimeout+10*time.Second)
	if err != nil {
		// Nothing was sent downstream by this call: the reservation can be
		// dropped.
		s.forget(ctx, rec, true)

		return nil, err
	}

	if !got {
		// A concurrent start with the same name found the reservation and is
		// already sending the creation. The record is theirs now: wait for
		// them like any other caller that joins.
		return s.join(ctx, p, rec, rec.ParamsHash)
	}

	return s.create(ctx, p, rec, holder, true)
}

func (s *Service) newRecord(p *core.Principal, env *config.Environment, req StartRequest, now time.Time) *core.Record {
	width, height := env.Browser.ViewportWidth, env.Browser.ViewportHeight
	if width <= 0 || height <= 0 {
		width, height = defaultViewportWidth, defaultViewportHeight
	}

	identifier := env.Browser.Identifier
	if identifier == "" {
		identifier = "aws.browser.v1"
	}

	rec := &core.Record{
		ID:                 core.NewID(),
		Kind:               core.RecordBrowser,
		OwnerKey:           p.OwnerKey,
		QuotaKey:           p.QuotaKey,
		UserKey:            p.UserKey,
		Name:               req.Name,
		Environment:        env.Name,
		EnvironmentVersion: env.Version,
		ParamsHash:         paramsHash(env.Name, req.Profile),
		State:              core.StateCreating,
		Downstream: map[string]string{
			dsBrowser:     identifier,
			dsClientToken: newClientToken(),
			dsStopToken:   newClientToken(),
			// The session name is random and server-side, so the reaper can
			// find the session of a creation whose answer was lost.
			dsSessionName: "agentbox-" + core.NewID(),
		},
		Meta: map[string]string{
			metaControl:  controlAgent,
			metaEpoch:    "0",
			metaViewport: fmt.Sprintf("%dx%d", width, height),
		},
		CreatedAt:      now,
		UpdatedAt:      now,
		CreateDeadline: now.Add(createWindow),
		ExpiresAt:      now.Add(sessionTTL(env)),
		// The idle limit of the environment, 15 minutes when it names none.
		// What resets the clock is described at over.
		IdleTimeout: min(env.DefaultIdleTimeout.Or(defaultIdleTimeout), sessionTTL(env)),
		LastActive:  now,
		QuotaHeld:   true,
	}

	if req.Profile != "" {
		rec.Meta[metaProfile] = req.Profile
	}

	return rec
}

func sessionTTL(env *config.Environment) time.Duration {
	return min(env.MaxSessionTTL.Or(defaultSessionTTL), defaultSessionTTL)
}

func paramsHash(environment, profile string) string {
	return digest("agentbox/browser/params/v1", environment, profile)
}

// join handles a named start that found a record: return the browser if it
// is ready, wait a bounded time for a creation in flight, and take over a
// creation whose replica is gone.
func (s *Service) join(ctx context.Context, p *core.Principal, rec *core.Record, hash string) (*Browser, error) {
	if rec.ParamsHash != hash {
		return nil, core.Conflict("a browser named %q exists with other parameters", rec.Name)
	}

	deadline := s.now().Add(s.cfg.Quotas.CreateWait.Or(defaultCreateWait))

	for {
		switch rec.State {
		case core.StateReady:
			if s.now().Before(rec.ExpiresAt) {
				return s.view(rec), nil
			}

			return nil, core.Conflict("the name %q is still held by a browser that has ended", rec.Name)
		case core.StateStopping, core.StateStopped:
			return nil, core.Conflict("the name %q is still held by a stopped browser", rec.Name)
		case core.StateCreating:
		}

		// Still creating. Before the create deadline a retry may send the
		// same creation again (same client token), but only if no other
		// replica is doing so right now.
		if s.now().Before(rec.CreateDeadline) {
			holder := core.NewID()

			got, err := s.store.AcquireLease(ctx, createLeaseKey(rec.ID), holder, callTimeout+10*time.Second)
			if err != nil {
				return nil, err
			}

			if got {
				return s.create(ctx, p, rec, holder, false)
			}
		}

		if !s.now().Before(deadline) {
			return nil, core.Unavailable("the browser is still starting; retry with the same name", 5*time.Second, nil)
		}

		err := sleep(ctx, s.pollInterval)
		if err != nil {
			return nil, err
		}

		rec, err = s.store.Get(ctx, p.OwnerKey, core.RecordBrowser, rec.ID)
		if err != nil {
			if core.IsCode(err, core.CodeNotFound) {
				// The creation failed for certain and its reservation is gone.
				return nil, core.Unavailable("the browser could not be started; retry", time.Second, nil)
			}

			return nil, err
		}
	}
}

// create sends the creation of rec downstream. The caller holds the create
// lease as holder.
//
// fresh is true for the first attempt of a creation. Only then does a
// definite failure prove that no session exists, so only then is the
// reservation dropped. On a later attempt an earlier one may have reached
// AWS (a throttled retry says nothing about it): the record stays, and the
// reaper looks the session up by its name before the slot is written off.
func (s *Service) create(
	ctx context.Context, p *core.Principal, rec *core.Record, holder string, fresh bool,
) (*Browser, error) {
	defer func() {
		_ = s.store.ReleaseLease(context.WithoutCancel(ctx), createLeaseKey(rec.ID), holder)
	}()

	// Another replica may have finished while this one waited for the lease.
	cur, err := s.store.Get(ctx, p.OwnerKey, core.RecordBrowser, rec.ID)
	if err != nil {
		return nil, storeErr(err, "browser")
	}

	if cur.State != core.StateCreating {
		return s.join(ctx, p, cur, cur.ParamsHash)
	}

	rec = cur

	client, err := s.client(ctx, p)
	if err != nil {
		s.forget(ctx, rec, fresh)

		return nil, err
	}

	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	in, err := s.startInput(callCtx, client, rec)
	if err != nil {
		s.forget(ctx, rec, fresh)

		return nil, err
	}

	out, err := client.StartSession(callCtx, in)
	s.auditAWS(ctx, p, core.ActionBrowserStart, rec, "start_session", out.RequestID, err)

	if err != nil {
		switch kindOf(err) {
		case ErrorUnknown:
			// The session may exist. Keep the record and the slot; a retry
			// with the same name re-sends the same client token, and the
			// reaper reconciles what nobody retries.
			return nil, core.Unavailable(
				"the result of starting the browser is not known yet; retry with the same name", 5*time.Second, err)
		case ErrorQuota:
			s.forget(ctx, rec, fresh)

			return nil, core.Quota("the browser service is at its limit; retry later", 10*time.Second)
		case ErrorRejected, ErrorNotFound, ErrorConflict:
		}

		s.forget(ctx, rec, fresh)

		return nil, core.Internal(fmt.Errorf("start browser session: %w", err))
	}

	return s.markReady(ctx, p, client, rec, out.SessionID)
}

// startInput builds the StartBrowserSession call from the record alone.
func (s *Service) startInput(ctx context.Context, client AgentCore, rec *core.Record) (StartSessionInput, error) {
	in := StartSessionInput{
		BrowserIdentifier: rec.Downstream[dsBrowser],
		ClientToken:       rec.Downstream[dsClientToken],
		Name:              rec.Downstream[dsSessionName],
		// The lifetime is always explicit, and counted from the first
		// attempt so that a retry does not extend it.
		TimeoutSeconds: int32(max(rec.ExpiresAt.Sub(rec.CreatedAt), time.Minute) / time.Second), //nolint:gosec // at most 8h
	}

	_, err := fmt.Sscanf(rec.Meta[metaViewport], "%dx%d", &in.ViewportWidth, &in.ViewportHeight)
	if err != nil {
		in.ViewportWidth, in.ViewportHeight = defaultViewportWidth, defaultViewportHeight
	}

	if name := rec.Meta[metaProfile]; name != "" {
		id, err := s.profileID(ctx, client, rec.OwnerKey, name, false)
		if err != nil {
			return in, err
		}

		in.ProfileID = id
	}

	return in, nil
}

// forget drops a reservation that provably created nothing downstream. It
// does nothing unless sure is true.
func (s *Service) forget(ctx context.Context, rec *core.Record, sure bool) {
	if sure {
		_ = s.store.Release(context.WithoutCancel(ctx), rec, true)
	}
}

// markReady records the session id of a successful creation. It never
// overwrites a newer state: when the browser was stopped meanwhile, the late
// success is used only to end the session.
func (s *Service) markReady(
	ctx context.Context, p *core.Principal, client AgentCore, rec *core.Record, sessionID string,
) (*Browser, error) {
	ctx = context.WithoutCancel(ctx)
	stopped := core.Conflict("the browser was stopped while it was starting")

	for range 5 {
		switch rec.State {
		case core.StateCreating:
			rec.State = core.StateReady
			rec.Downstream[dsSessionID] = sessionID
		case core.StateReady:
			// Another replica recorded the same creation.
			s.stopStray(ctx, client, rec, sessionID)

			return s.view(rec), nil
		case core.StateStopping:
			if rec.Downstream[dsSessionID] != "" {
				s.stopStray(ctx, client, rec, sessionID)
				s.finishStop(ctx, p, client, rec, "stop_session")

				return nil, stopped
			}

			rec.Downstream[dsSessionID] = sessionID
		case core.StateStopped:
			s.stopStray(ctx, client, rec, sessionID)

			return nil, stopped
		}

		err := s.store.Update(ctx, rec)
		if err == nil {
			if rec.State == core.StateStopping {
				s.finishStop(ctx, p, client, rec, "stop_session")

				return nil, stopped
			}

			return s.view(rec), nil
		}

		if !core.IsCode(err, core.CodeConflict) {
			return nil, core.Unavailable("the browser started but could not be recorded; retry with the same name",
				time.Second, err)
		}

		rec, err = s.store.Get(ctx, rec.OwnerKey, core.RecordBrowser, rec.ID)
		if err != nil {
			return nil, storeErr(err, "browser")
		}
	}

	return nil, core.Unavailable("the browser is busy; retry", time.Second, nil)
}

// stopStray ends a session this replica got from AWS when the record already
// holds another one.
//
// Measured 2026-12-16 in us-west-2 (architecture §12 item 18): a repeat of
// StartBrowserSession with the same client token and parameters returns the
// original session id, also after that session has ended, so this does not
// fire for a retry. It stays for a record whose client token was replaced.
func (s *Service) stopStray(ctx context.Context, client AgentCore, rec *core.Record, sessionID string) {
	if sessionID == "" || sessionID == rec.Downstream[dsSessionID] {
		return
	}

	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	_, _ = client.StopSession(callCtx, rec.Downstream[dsBrowser], sessionID, newClientToken())
}

// hasBrowserScope reports whether the token carries any browser scope. Get
// and List have no action of their own; they need one of these.
func hasBrowserScope(p *core.Principal) bool {
	return p.HasScope(core.ScopeBrowserUse) || p.HasScope(core.ScopeBrowserCDP) || p.HasScope(core.ScopeBrowserView)
}

// Get returns one of the caller's browsers.
func (s *Service) Get(ctx context.Context, browserID string) (*Browser, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	if !hasBrowserScope(p) {
		return nil, core.Forbidden()
	}

	rec, err := s.record(ctx, p, browserID, "")
	if err != nil {
		return nil, err
	}

	return s.view(rec), nil
}

// List returns the caller's browsers that are not stopped.
func (s *Service) List(ctx context.Context) ([]*Browser, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	if !hasBrowserScope(p) {
		return nil, core.Forbidden()
	}

	recs, err := s.store.List(ctx, p.OwnerKey, core.RecordBrowser)
	if err != nil {
		return nil, err
	}

	out := make([]*Browser, 0, len(recs))
	for _, rec := range recs {
		out = append(out, s.view(rec))
	}

	return out, nil
}

// Stop ends a browser session (action browser:stop). With saveProfile it
// first saves cookies and local storage under that profile name of the caller
// (action browser:profile); when saving fails the browser is not stopped.
//
// The record goes to "stopping" and CDP connections are dropped before AWS
// is asked to stop. A stop that AWS has not confirmed returns the browser in
// the stopping state; the reaper finishes it. Stopping a stopped browser
// succeeds for as long as its record is retained.
func (s *Service) Stop(ctx context.Context, browserID, saveProfile string) (*Browser, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	if !validName(saveProfile) {
		return nil, core.Invalid("save_profile: letters, digits, '.', '_' and '-', at most 63")
	}

	rec, err := s.record(ctx, p, browserID, core.ScopeBrowserUse)
	if err != nil {
		return nil, err
	}

	res := core.Environment(rec.Environment, rec.ID)

	err = s.authz.Check(ctx, p, core.ActionBrowserStop, res)
	if err != nil {
		return nil, err
	}

	if saveProfile != "" {
		err = s.authz.Check(ctx, p, core.ActionBrowserProfile, res)
		if err != nil {
			return nil, err
		}
	}

	if rec.State == core.StateStopped {
		return s.view(rec), nil
	}

	var client AgentCore

	if saveProfile != "" || rec.Downstream[dsSessionID] != "" {
		client, err = s.client(ctx, p)
		if err != nil {
			return nil, err
		}
	}

	if saveProfile != "" {
		err = s.saveProfile(ctx, p, client, rec, saveProfile)
		if err != nil {
			return nil, err
		}
	}

	rec, err = s.markStopping(ctx, rec)
	if err != nil {
		return nil, err
	}

	// Best effort: ending the session below closes the stream in any case.
	_ = s.dropConnections(ctx, rec, "stopped")

	if rec.State == core.StateStopped {
		return s.view(rec), nil
	}

	return s.finishStop(context.WithoutCancel(ctx), p, client, rec, "stop_session"), nil
}

// markStopping moves a record to "stopping" with compare-and-set. A record
// that is already stopping or stopped is returned as it is.
func (s *Service) markStopping(ctx context.Context, rec *core.Record) (*core.Record, error) {
	for range 5 {
		if rec.State == core.StateStopping || rec.State == core.StateStopped {
			return rec, nil
		}

		rec.State = core.StateStopping

		err := s.store.Update(ctx, rec)
		if err == nil {
			return rec, nil
		}

		if !core.IsCode(err, core.CodeConflict) {
			return nil, err
		}

		rec, err = s.store.Get(ctx, rec.OwnerKey, core.RecordBrowser, rec.ID)
		if err != nil {
			return nil, storeErr(err, "browser")
		}
	}

	return nil, core.Unavailable("the browser is busy; retry", time.Second, nil)
}

// finishStop ends the downstream session of a stopping record and, once AWS
// confirmed, marks it stopped and releases its quota slot. p is nil when the
// reaper calls. reason is the step for the audit record. It returns the
// browser as it now is; a stop that is not confirmed leaves it stopping.
func (s *Service) finishStop(
	ctx context.Context, p *core.Principal, client AgentCore, rec *core.Record, reason string,
) *Browser {
	sessionID := rec.Downstream[dsSessionID]
	if sessionID == "" || client == nil {
		// No session id yet: the creation is in flight or its answer was
		// lost. The creator's late answer or the reaper ends the session.
		return s.view(rec)
	}

	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	reqID, err := client.StopSession(callCtx, rec.Downstream[dsBrowser], sessionID, rec.Downstream[dsStopToken])
	if err != nil && kindOf(err) == ErrorNotFound {
		// Already gone, which is what was asked for.
		reqID, err = requestIDOf(err), nil
	}

	s.auditStop(ctx, p, rec, reason, reqID, err)

	if err != nil {
		return s.view(rec)
	}

	return s.view(s.markStopped(ctx, rec))
}

// markStopped writes the final state and releases the quota slot. Release is
// idempotent in the store, so two replicas finishing the same stop free the
// slot once.
func (s *Service) markStopped(ctx context.Context, rec *core.Record) *core.Record {
	for range 5 {
		if rec.State != core.StateStopped {
			rec.State = core.StateStopped
			rec.RetainUntil = s.now().Add(s.cfg.Quotas.NameRetention.Or(defaultNameRetention))

			err := s.store.Update(ctx, rec)
			if err != nil {
				if !core.IsCode(err, core.CodeConflict) {
					return rec
				}

				cur, getErr := s.store.Get(ctx, rec.OwnerKey, core.RecordBrowser, rec.ID)
				if getErr != nil {
					return rec
				}

				rec = cur

				continue
			}
		}

		_ = s.store.Release(ctx, rec, false)

		return rec
	}

	return rec
}

func (s *Service) auditStop(
	ctx context.Context, p *core.Principal, rec *core.Record, reason, reqID string, err error,
) {
	if p != nil {
		s.auditAWS(ctx, p, core.ActionBrowserStop, rec, reason, reqID, err)

		return
	}

	ev := core.AuditEvent{
		Time:         s.now(),
		OwnerKey:     rec.OwnerKey,
		Background:   true,
		Action:       core.ActionBrowserStop,
		Resource:     core.Environment(rec.Environment, rec.ID),
		Outcome:      core.OutcomeOK,
		Reason:       reason,
		AWSTarget:    s.cfg.AWS.MaintenanceRoleARN,
		AWSRequestID: reqID,
	}

	if err != nil {
		ev.Outcome = core.OutcomeError
		ev.AWSRequestID = requestIDOf(err)
	}

	s.auditor.Record(ctx, ev)
}

// sessionGone records a browser whose session AWS has already ended: when a
// stream of a ready browser cannot be reached, AWS is asked whether the
// session is still there, and if it is not the record is closed like after a
// stop, so that the browser does not look alive and hold its quota slot until
// its lifetime ends. It reports whether the browser was found ended.
func (s *Service) sessionGone(ctx context.Context, p *core.Principal, rec *core.Record) bool {
	sessionID := rec.Downstream[dsSessionID]
	if sessionID == "" {
		return false
	}

	ctx = context.WithoutCancel(ctx)

	client, err := s.client(ctx, p)
	if err != nil {
		return false
	}

	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	ended, err := client.SessionEnded(callCtx, rec.Downstream[dsBrowser], sessionID)
	if err != nil || !ended {
		return false
	}

	stopping, err := s.markStopping(ctx, rec)
	if err != nil {
		return true
	}

	_ = s.dropConnections(ctx, stopping, "stopped")

	if stopping.State == core.StateStopping {
		// The stop of a session that is gone is confirmed at once.
		s.finishStop(ctx, p, client, stopping, "session_gone")
	}

	return true
}

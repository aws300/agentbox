package browser

import (
	"context"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	defaultReapInterval = 30 * time.Second
	reapBatch           = 100
	reaperLease         = "browser:reaper"
)

// Reaper ends browsers nobody will end: expired or idle sessions, stops that
// AWS did not confirm, and creations whose result was never learned. It also
// returns a browser to the agent when the person who took it over is gone
// (returnControl in heartbeat.go). It uses the maintenance role, which can
// only look sessions up and stop them, and audits each step as a background
// step with the original owner.
//
// Every replica runs one; a lease in the store lets one of them work at a
// time.
type Reaper struct {
	svc      *Service
	interval time.Duration
	holder   string
}

// NewReaper returns the reaper of svc. interval <= 0 means 30 seconds.
func NewReaper(svc *Service, interval time.Duration) *Reaper {
	if interval <= 0 {
		interval = defaultReapInterval
	}

	return &Reaper{svc: svc, interval: interval, holder: core.NewID()}
}

// Run sweeps every interval until ctx ends. It returns nil.
func (r *Reaper) Run(ctx context.Context) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			_ = r.svc.store.ReleaseLease(context.WithoutCancel(ctx), reaperLease, r.holder)

			return nil
		case <-ticker.C:
			r.Sweep(ctx)
		}
	}
}

// Sweep looks once at every browser that is due, if this replica holds the
// reaper lease. It returns how many records it handled.
func (r *Reaper) Sweep(ctx context.Context) int {
	s := r.svc

	got, err := s.store.AcquireLease(ctx, reaperLease, r.holder, 3*r.interval)
	if err != nil || !got {
		return 0
	}

	recs, err := s.store.Due(ctx, core.RecordBrowser, s.now(), reapBatch)
	if err != nil {
		return 0
	}

	for _, rec := range recs {
		if ctx.Err() != nil {
			break
		}

		r.reap(ctx, rec)
	}

	return len(recs)
}

func (r *Reaper) reap(ctx context.Context, rec *core.Record) {
	s := r.svc
	now := s.now()

	switch rec.State {
	case core.StateStopped:
		if now.After(rec.RetainUntil) {
			// Normally the slot went when the browser stopped; this covers
			// a replica that died between the two writes.
			_ = s.store.Release(ctx, rec, false)
			_ = s.store.Purge(ctx, rec)
		}
	case core.StateReady:
		reason := over(rec, now)

		switch reason {
		case "":
			// Used since the store reported it.
			return
		case reasonUnattended:
			r.returnControl(ctx, rec)

			return
		}

		// Expired or idle: the same path as a stop by the owner.
		stopping, err := s.markStopping(ctx, rec)
		if err != nil {
			return
		}

		_ = s.dropConnections(ctx, stopping, "stopped")
		r.finish(ctx, stopping, reason)
	case core.StateStopping:
		r.finish(ctx, rec, "finish_stop")
	case core.StateCreating:
		// Due means the create deadline has passed: nobody may send this
		// creation again. Allow a call that started just before the
		// deadline to come back, then reconcile.
		if now.Before(rec.CreateDeadline.Add(2 * callTimeout)) {
			return
		}

		stopping, err := s.markStopping(ctx, rec)
		if err != nil {
			return
		}

		r.finish(ctx, stopping, "reconcile")
	}
}

// finish ends the session of a stopping record with the maintenance role.
// reason is why, for the audit record: idle, expired, finish_stop (a stop
// somebody left half done) or reconcile (a creation nobody finished).
func (r *Reaper) finish(ctx context.Context, rec *core.Record, reason string) {
	s := r.svc

	if rec.State != core.StateStopping {
		return
	}

	cfg, err := s.aws.Maintenance(ctx, rec.OwnerKey)
	if err != nil {
		r.writeOff(ctx, rec)

		return
	}

	client := s.newClient(cfg)

	if rec.Downstream[dsSessionID] == "" {
		rec = r.reconcile(ctx, client, rec)
		if rec == nil {
			return
		}
	}

	if s.finishStop(ctx, nil, client, rec, reason).State != core.StateStopped {
		r.writeOff(ctx, rec)
	}
}

// writeOff closes a record whose stop cannot be confirmed (the maintenance
// role is missing or refused, AWS keeps failing) once the session has
// certainly ended by itself: AWS ends a browser session at its
// sessionTimeoutSeconds whatever happens, and that is the record's lifetime,
// counted from a creation that was sent at the latest at the end of the
// create window. Until then the record stays "stopping" and keeps its slot,
// and every sweep tries again.
func (r *Reaper) writeOff(ctx context.Context, rec *core.Record) {
	s := r.svc

	if !s.now().After(rec.ExpiresAt.Add(createWindow + 2*callTimeout)) {
		return
	}

	s.auditor.Record(ctx, core.AuditEvent{
		Time:       s.now(),
		OwnerKey:   rec.OwnerKey,
		Background: true,
		Action:     core.ActionBrowserStop,
		Resource:   core.Environment(rec.Environment, rec.ID),
		Outcome:    core.OutcomeOK,
		Reason:     "written_off",
	})

	s.markStopped(ctx, rec)
}

// reconcile handles a record without a session id: a creation whose answer
// was lost, or one that was stopped before it finished. The session, if it
// exists, carries the random name agentbox gave it.
//
// It returns the record with the session id filled in when the session was
// found, and nil when there is nothing (more) to stop now.
func (r *Reaper) reconcile(ctx context.Context, client AgentCore, rec *core.Record) *core.Record {
	s := r.svc
	now := s.now()

	// A creation may still be in flight; one miss proves nothing until the
	// window for sending it has closed.
	if now.Before(rec.CreateDeadline.Add(2 * callTimeout)) {
		return nil
	}

	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	sessionID, found, err := client.FindSession(callCtx, rec.Downstream[dsBrowser], rec.Downstream[dsSessionName])

	switch {
	case err != nil:
		// The result cannot be confirmed. Keep the quota slot until the
		// session, if there is one, has certainly ended by itself: the
		// latest moment it could have been created plus its lifetime.
		if now.After(rec.ExpiresAt.Add(createWindow + 2*callTimeout)) {
			s.markStopped(ctx, rec)
		}

		return nil
	case !found:
		// UNVERIFIED (architecture §12 item 18): that a session started
		// with this name is always visible to ListBrowserSessions by now.
		s.markStopped(ctx, rec)

		return nil
	}

	rec.Downstream[dsSessionID] = sessionID

	err = s.store.Update(ctx, rec)
	if err != nil {
		// Someone else changed the record; the next sweep sees the result.
		return nil
	}

	return rec
}

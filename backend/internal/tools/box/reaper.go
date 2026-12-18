package box

import (
	"context"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	reaperLeaseKey      = "box:reaper"
	defaultReapInterval = 30 * time.Second
	defaultReapBatch    = 100
	// probeGrace is how long after the create deadline the reaper waits
	// before it believes that a session it cannot find was never created.
	//
	// UNVERIFIED (architecture §12 item 18): how soon a session started with
	// a lost response shows up in a lookup has not been measured.
	probeGrace = time.Minute

	// A stop that keeps failing is tried again after retryMin, then after
	// twice as long each time, up to retryMax.
	retryMin = time.Minute
	retryMax = 15 * time.Minute
)

// Reaper is the background half of the box lifecycle. It stops boxes that
// are expired or idle, finishes stops that a replica left half done,
// reconciles creations whose result nobody learned, purges stopped records
// whose name retention is over, and replaces the credentials of mounted
// workspaces before they expire (workspace.go). A box with a mounted
// workspace is not stopped here but handed to the background step that
// flushes it first (finish.go); the reaper comes back to it until it is
// stopped, which is how that step survives the replica that started it.
//
// It never creates anything and never re-sends a creation. It acts with the
// maintenance credentials, which can only look sessions up and stop them, and
// audits every step as a background step of the box's original owner.
//
// Every replica runs one; a lease in the store lets one of them work at a
// time.
type Reaper struct {
	svc      *Service
	holder   string
	interval time.Duration
	batch    int

	// retry spaces out the attempts to stop a box whose stop keeps failing,
	// by box id. It is this replica's memory only: another replica that
	// takes over starts with an attempt.
	retry map[string]backoff
}

type backoff struct {
	next time.Time
	wait time.Duration
}

// ReaperOption adjusts a Reaper.
type ReaperOption func(*Reaper)

// WithReapInterval sets how often the reaper looks for work.
func WithReapInterval(d time.Duration) ReaperOption {
	return func(r *Reaper) { r.interval = d }
}

// WithReapBatch sets how many records one sweep handles at most.
func WithReapBatch(n int) ReaperOption {
	return func(r *Reaper) { r.batch = n }
}

// NewReaper returns the reaper of svc's boxes. It shares the service's store,
// backends, clock and auditor.
func NewReaper(svc *Service, opts ...ReaperOption) *Reaper {
	r := &Reaper{
		svc: svc, holder: core.NewID(), interval: defaultReapInterval, batch: defaultReapBatch,
		retry: map[string]backoff{},
	}

	for _, opt := range opts {
		opt(r)
	}

	return r
}

// Run sweeps until ctx is done, then gives up the lease. It returns nil.
func (r *Reaper) Run(ctx context.Context) error {
	tick := time.NewTicker(r.interval)
	defer tick.Stop()

	for {
		_, err := r.Sweep(ctx)
		if err != nil && ctx.Err() == nil {
			r.svc.log.WarnContext(ctx, "box reaper: sweep", "error", err)
		}

		select {
		case <-ctx.Done():
			_ = r.svc.store.ReleaseLease(context.WithoutCancel(ctx), reaperLeaseKey, r.holder)

			return nil
		case <-tick.C:
		}
	}
}

func (r *Reaper) leaseTTL() time.Duration {
	// Long enough for the slowest single step, so that a renewal between
	// steps keeps the lease.
	return max(2*r.interval, 2*r.svc.stopTimeout)
}

// Sweep makes one pass over the records that are due and returns how many
// it handled. A replica that does not hold the lease does nothing.
func (r *Reaper) Sweep(ctx context.Context) (int, error) {
	s := r.svc

	got, err := s.store.AcquireLease(ctx, reaperLeaseKey, r.holder, r.leaseTTL())
	if err != nil {
		return 0, storeErr(err)
	}

	if !got {
		return 0, nil
	}

	recs, err := s.store.Due(ctx, core.RecordBox, s.now(), r.batch)
	if err != nil {
		return 0, storeErr(err)
	}

	handled := 0

	for _, rec := range recs {
		if ctx.Err() != nil {
			break
		}

		held, rerr := s.store.RenewLease(ctx, reaperLeaseKey, r.holder, r.leaseTTL())
		if rerr != nil {
			return handled, storeErr(rerr)
		}

		if !held {
			// Another replica took over.
			break
		}

		rerr = r.reap(ctx, rec)
		if rerr != nil {
			s.log.WarnContext(ctx, "box reaper: record left for the next sweep", "box_id", rec.ID,
				"state", string(rec.State), "error", rerr)

			continue
		}

		handled++
	}

	return handled, nil
}

// reap handles one due record.
func (r *Reaper) reap(ctx context.Context, rec *core.Record) error {
	s := r.svc
	now := s.now()

	switch rec.State {
	case core.StateStopped:
		if !now.After(rec.RetainUntil) {
			return nil
		}

		return s.purge(ctx, rec)

	case core.StateStopping:
		return r.stop(ctx, rec, "", "finish_stop")

	case core.StateReady:
		reason := over(rec, now)
		if reason == "" {
			if refreshDue(rec, now) {
				// Not over: woken to replace the credentials of its
				// mounted workspace.
				return s.refresh(ctx, rec)
			}

			// Touched since the store reported it.
			return nil
		}

		return r.stop(ctx, rec, "", reason)

	case core.StateCreating:
		return r.reconcile(ctx, rec, now)
	}

	return nil
}

// stop drives rec to stopped with the maintenance credentials.
//
// A stop that fails leaves the record "stopping" with its quota slot held:
// the session may still be running, and agentbox does not report as stopped
// what it could not stop. It is tried again, less and less often. This is
// the normal course for an environment whose runtime has JWT inbound
// authentication: only the owner's relay token can stop such a session, the
// maintenance role cannot (runtime/agentcore.go), so a box of it that is
// reaped here ends at the runtime's own idle timeout.
//
// Once the session has certainly ended by itself (writeOffAt) the record is
// written off: marked stopped and its slot released.
func (r *Reaper) stop(ctx context.Context, rec *core.Record, holder, reason string) error {
	s := r.svc
	now := s.now()

	if b, waiting := r.retry[rec.ID]; waiting && now.Before(b.next) && now.Before(s.writeOffAt(rec)) {
		return nil
	}

	cur, err := s.shutdown(ctx, rec, nil, holder, reason)
	if err == nil {
		delete(r.retry, rec.ID)

		return nil
	}

	if cur == nil {
		cur = rec
	}

	if cur.State != core.StateStopping || !now.After(s.writeOffAt(cur)) {
		wait := min(max(2*r.retry[rec.ID].wait, retryMin), retryMax)
		r.retry[rec.ID] = backoff{next: now.Add(wait), wait: wait}

		return err
	}

	delete(r.retry, rec.ID)
	s.auditBackground(ctx, cur, reason+": written_off")

	werr := s.store.Release(ctx, cur, false)
	if werr != nil {
		return storeErr(werr)
	}

	_, werr = s.markStopped(ctx, cur)

	return werr
}

// writeOffAt is when the downstream session of rec has ended whatever
// happened to it, so that a record whose stop cannot be confirmed may be
// closed:
//
//   - Code Interpreter ends a session at its sessionTimeoutSeconds, which
//     is the record's lifetime, counted from a creation that was sent
//     during the create window at the latest.
//   - A runtime session ends at the runtime's idle timeout after its last
//     invocation and at its maximum lifetime; both are at most eight hours
//     (reference/sources/aws-agentcore-devguide/harness-operations.md gives
//     the range of the same lifecycle settings), and agentbox does not know
//     what the runtime was given. The last invocation was not after the
//     last recorded activity of a box that takes no new work.
func (s *Service) writeOffAt(rec *core.Record) time.Time {
	margin := s.createWindow + s.startTimeout

	env, _, ok := s.environment(rec.Environment)
	if ok && env.Backend == config.BackendCodeInterpreter {
		return rec.ExpiresAt.Add(margin)
	}

	at := rec.LastActive.Add(defaultSessionTTL)
	if rec.ExpiresAt.After(at) {
		at = rec.ExpiresAt
	}

	return at.Add(margin)
}

// reconcile settles a creation that is past its create deadline and whose
// result was never recorded.
func (r *Reaper) reconcile(ctx context.Context, rec *core.Record, now time.Time) error {
	s := r.svc

	if now.Before(rec.CreateDeadline.Add(probeGrace)) {
		return nil
	}

	// Holding the creation lease means no creation request is in flight.
	key := createLeaseKey(rec.ID)

	got, err := s.store.AcquireLease(ctx, key, r.holder, s.leaseTTL())
	if err != nil {
		return storeErr(err)
	}

	if !got {
		return nil
	}

	defer func() {
		lerr := s.store.ReleaseLease(context.WithoutCancel(ctx), key, r.holder)
		if lerr != nil {
			s.log.WarnContext(ctx, "box reaper: release creation lease", "error", lerr)
		}
	}()

	// Re-read under the lease: a creator may have just finished.
	rec, err = s.store.Get(ctx, rec.OwnerKey, core.RecordBox, rec.ID)
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return nil
		}

		return storeErr(err)
	}

	if rec.State != core.StateCreating {
		return nil
	}

	exists, perr := r.probe(ctx, rec)

	switch {
	case perr == nil && exists:
		// A session nobody claimed: reclaim it. Probe has put what it
		// found into the record, so the stop can address the session.
		return r.stop(ctx, rec, r.holder, "reconcile")

	case perr == nil:
		// Provably nothing was created: clear the reservation.
		s.auditBackground(ctx, rec, "reconcile: not_created")

		return storeErr(s.store.Release(ctx, rec, true))

	case now.After(rec.CreateDeadline.Add(defaultSessionTTL)):
		// The result could never be confirmed, and any session that was
		// created has outlived the longest lifetime a session can have.
		s.auditBackground(ctx, rec, "reconcile: written_off")

		return storeErr(s.store.Release(ctx, rec, true))
	}

	return perr
}

// probe asks the backend whether the session of rec exists.
func (r *Reaper) probe(ctx context.Context, rec *core.Record) (bool, error) {
	s := r.svc

	env, be, ok := s.environment(rec.Environment)
	if !ok || be == nil {
		return false, core.Unsupported("environment %q is not available", rec.Environment)
	}

	awsCfg, err := s.aws.Maintenance(ctx, rec.OwnerKey)
	if err != nil {
		return false, asCoreError(err)
	}

	pctx, cancel := context.WithTimeout(ctx, s.stopTimeout)
	defer cancel()

	pctx, trace := WithCallTrace(pctx)
	exists, err := be.Probe(pctx, Session{AWS: awsCfg, Env: env, Record: rec})
	s.auditStep(ctx, nil, rec, core.ActionBoxStop, "probe", trace, err)

	return exists, err
}

// auditBackground records a reaper decision that made no downstream call.
func (s *Service) auditBackground(ctx context.Context, rec *core.Record, reason string) {
	s.auditor.Record(ctx, core.AuditEvent{
		Time:       s.now(),
		OwnerKey:   rec.OwnerKey,
		Background: true,
		Action:     core.ActionBoxStop,
		Resource:   core.Environment(rec.Environment, rec.ID),
		Outcome:    core.OutcomeOK,
		Reason:     reason,
	})
}

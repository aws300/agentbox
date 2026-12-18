package box

import (
	"context"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// The end of a box with a mounted workspace.
//
// StopRuntimeSession reaches a box as a signal, and the box is gone a few
// seconds later: writes the box had accepted and not yet sent to the file
// system are lost (measured, images/base/README.md). Such a box is therefore
// ended in two steps, whoever ends it — its owner, its idle timeout, its
// lifetime, the reaper:
//
//  1. shutdown marks the record stopping, with the instant the wait for the
//     flush ends, and returns: the caller is answered at once. From then on
//     the box takes no work, its name is not given to a new creation, and it
//     still holds its quota slot.
//  2. finish, in the background: the box is asked to flush (it stops its
//     processes, waits until its writes have reached the file system, and
//     unmounts), the outcome is recorded, and then the stop goes the way of
//     every stop: the session is ended, the slot released, the record marked
//     stopped. When the wait ends first the session is stopped anyway and
//     the record, the log and the audit record say workspace_flush_timeout.
//
// What "no loss" means: every byte a process of the box had handed to the
// kernel (a write that returned) before the process was stopped by the flush
// is in the file system when the session is ended, provided the flush
// finished in time. Data a program still held in its own memory is the
// program's.
//
// One replica at a time works on a box: the finish lease, renewed while the
// step runs. A replica that dies or shuts down gives it up, and the reaper of
// any replica — a stopping record is always due — starts the step again with
// what is left of the wait. The flush is safe to repeat (the box answers a
// second request with the result of the first), and so is the stop.

const (
	// finishLeaseTTL is short, so that the work of a replica that died is
	// taken over soon; it is renewed every finishRenew.
	finishLeaseTTL = 45 * time.Second
	finishRenew    = 15 * time.Second
	// flushRetry is the pause between two attempts of a flush whose result
	// is not known.
	flushRetry = 2 * time.Second
)

func finishLeaseKey(id string) string { return "box:finish:" + id }

// flushPending reports whether the stop of rec must wait for a flush: a
// stopping box that had mounted, whose flush has no outcome yet. A box
// stopped while it was being created has run nothing and is not flushed.
func flushPending(rec *core.Record) bool {
	return rec.State == core.StateStopping && mounted(rec) && rec.Meta[metaWSFlush] == "" &&
		rec.Meta[metaInterrupted] == ""
}

// flushWait is how long the flush of a box of the environment may take.
func (s *Service) flushWait(environment string) time.Duration {
	env, _, ok := s.environment(environment)
	if !ok {
		return 0
	}

	return env.Workspace.Flush()
}

// finishLater starts the background step for rec unless this replica is
// already running it.
func (s *Service) finishLater(rec *core.Record) {
	if _, running := s.finishing.LoadOrStore(rec.ID, struct{}{}); running {
		return
	}

	ownerKey, id := rec.OwnerKey, rec.ID

	s.background.Go(func() {
		defer s.finishing.Delete(id)

		s.finish(s.bg, ownerKey, id)
	})
}

// Close ends the background steps of this replica and waits for them, at
// most until ctx is done. What they had not finished is taken over by
// another replica, or by this one when it starts again.
func (s *Service) Close(ctx context.Context) error {
	s.bgCancel()

	done := make(chan struct{})

	go func() {
		s.background.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}

	return nil
}

// finish flushes a stopping box and then ends it.
func (s *Service) finish(ctx context.Context, ownerKey, id string) {
	holder := core.NewID()
	key := finishLeaseKey(id)

	got, err := s.store.AcquireLease(ctx, key, holder, finishLeaseTTL)
	if err != nil || !got {
		// Another replica is at it, or the store is away: the reaper comes
		// back to the record.
		return
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	go s.keepLease(ctx, cancel, key, holder)

	defer func() {
		lerr := s.store.ReleaseLease(context.WithoutCancel(ctx), key, holder)
		if lerr != nil {
			s.log.Warn("box: release finish lease", "box_id", id, "error", lerr)
		}
	}()

	rec, err := s.store.Get(ctx, ownerKey, core.RecordBox, id)
	if err != nil || rec.State != core.StateStopping {
		return
	}

	if flushPending(rec) {
		outcome, took := s.flush(ctx, rec)
		if ctx.Err() != nil {
			// Shutting down, or the lease was lost: no outcome is
			// recorded, the step starts again elsewhere.
			return
		}

		rec, err = s.recordFlush(ctx, rec, outcome, took)
		if err != nil {
			s.log.WarnContext(ctx, "box: record the flush", "box_id", id, "error", err)

			return
		}
	}

	_, err = s.shutdown(ctx, rec, nil, "", rec.Meta[metaStopReason])
	if err != nil {
		// Left stopping: the reaper tries the stop again.
		s.log.WarnContext(ctx, "box: stop after the flush", "box_id", id, "error", err)
	}
}

// keepLease renews the finish lease until ctx is done, and cancels the step
// when the lease is lost.
func (s *Service) keepLease(ctx context.Context, cancel context.CancelFunc, key, holder string) {
	tick := time.NewTicker(s.finishRenew)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}

		held, err := s.store.RenewLease(ctx, key, holder, finishLeaseTTL)
		if err == nil && !held {
			cancel()

			return
		}
	}
}

// flush asks the box of rec to flush and waits, at most until the instant
// the record names. It returns one of the Flush outcomes.
func (s *Service) flush(ctx context.Context, rec *core.Record) (outcome string, took time.Duration) {
	env, be, ok := s.environment(rec.Environment)
	wb, can := be.(WorkspaceBackend)

	if !ok || !can {
		return FlushUnsupported, 0
	}

	deadline, err := time.Parse(time.RFC3339Nano, rec.Meta[metaWSFlushBy])
	if err != nil {
		deadline = s.now().Add(env.Workspace.Flush() + flushSlack)
	}

	begin := s.now()

	for {
		left := deadline.Sub(s.now())
		if left <= flushSlack/2 {
			return FlushTimeout, s.now().Sub(begin)
		}

		wait := min(left-flushSlack/2, env.Workspace.Flush())

		res, ferr := s.flushOnce(ctx, env, wb, rec, wait)
		if ferr == nil {
			took = res.Took
			if took == 0 {
				took = s.now().Sub(begin)
			}

			return res.Outcome, took
		}

		// The result is not known: the box may be flushing. Ask again;
		// it answers with the result of the flush that is running.
		s.log.WarnContext(ctx, "box: flush request failed", "box_id", rec.ID, "class", errClass(ferr))

		if ctx.Err() != nil {
			// This replica gives the step up; nothing is concluded.
			return FlushTimeout, s.now().Sub(begin)
		}

		select {
		case <-ctx.Done():
			return FlushTimeout, s.now().Sub(begin)
		case <-s.after(flushRetry):
		}
	}
}

func (s *Service) flushOnce(
	ctx context.Context, env *config.Environment, wb WorkspaceBackend, rec *core.Record, wait time.Duration,
) (FlushResult, error) {
	ctx, cancel := context.WithTimeout(ctx, wait+flushSlack/2)
	defer cancel()

	awsCfg, err := s.aws.Maintenance(ctx, rec.OwnerKey)
	if err != nil {
		return FlushResult{}, asCoreError(err)
	}

	tctx, trace := WithCallTrace(ctx)
	res, err := wb.FlushWorkspace(tctx, Session{AWS: awsCfg, Env: env, Record: rec, Workspace: s.mountOf(rec)}, wait)
	s.auditStep(ctx, nil, rec, core.ActionBoxStop, "workspace_flush", trace, err)

	return res, err
}

// recordFlush writes the outcome of the flush into the record, the log and
// the audit trail, and returns the record as stored.
func (s *Service) recordFlush(
	ctx context.Context, rec *core.Record, outcome string, took time.Duration,
) (*core.Record, error) {
	attrs := []any{
		"box_id", rec.ID, "environment", rec.Environment, "outcome", outcome,
		"seconds", took.Round(10 * time.Millisecond).Seconds(), "reason", rec.Meta[metaStopReason],
	}

	if outcome == FlushDone || outcome == FlushGone {
		s.log.InfoContext(ctx, "box: workspace flush", attrs...)
	} else {
		// The session is stopped all the same; writes of the box that had
		// not reached the file system may be lost.
		s.log.ErrorContext(ctx, "box: workspace flush did not finish", attrs...)
	}

	s.auditBackground(ctx, rec, "workspace_flush: "+outcome)

	wctx := context.WithoutCancel(ctx)

	for i := 0; ; i++ {
		setMeta(rec, metaWSFlush, outcome)
		// The box holds nothing any more that the key could change.
		delete(rec.Meta, metaWSKey)

		err := s.store.Update(wctx, rec)
		if err == nil {
			return rec, nil
		}

		if !core.IsCode(err, core.CodeConflict) || i >= 3 {
			return rec, storeErr(err)
		}

		cur, gerr := s.store.Get(wctx, rec.OwnerKey, core.RecordBox, rec.ID)
		if gerr != nil {
			return rec, storeErr(gerr)
		}

		rec = cur
	}
}

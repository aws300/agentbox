package state

import (
	"maps"
	"math"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	// defaultRetainMargin is how long past RetainUntil a stopped record is
	// kept when no reaper purges it.
	defaultRetainMargin = 24 * time.Hour
	// quotaRetryAfter is the retry hint of a Quota error: a slot frees only
	// when another resource of the same quota key stops.
	quotaRetryAfter = 30 * time.Second
	// unavailableRetryAfter is the retry hint when the store cannot answer.
	unavailableRetryAfter = time.Second

	maxRateInterval  = 365 * 24 * time.Hour
	maxRateTolerance = 10 * maxRateInterval
)

func clone(r *core.Record) *core.Record {
	c := *r
	c.Downstream = maps.Clone(r.Downstream)
	c.Meta = maps.Clone(r.Meta)

	return &c
}

// validate rejects a record that cannot be stored under its own keys.
func validate(rec *core.Record) error {
	if rec == nil || rec.ID == "" || rec.Kind == "" || rec.OwnerKey == "" || rec.QuotaKey == "" {
		return core.Invalid("record needs an id, a kind, an owner key and a quota key")
	}

	return nil
}

// prepare returns the copy of rec that Reserve stores: creating, holding its
// slot, at version 1, with the timestamps the caller left unset filled in.
func prepare(rec *core.Record, now time.Time) *core.Record {
	c := clone(rec)
	c.State = core.StateCreating
	c.QuotaHeld = true
	c.Version = 1

	if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}

	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now
	}

	if c.LastActive.IsZero() {
		c.LastActive = now
	}

	return c
}

// dueInputs returns what decides when the reaper should look at rec: a fixed
// instant, and the idle timeout when activity can bring the time forward or
// push it back (only for a ready record).
func dueInputs(rec *core.Record) (fixed time.Time, idle time.Duration) {
	switch rec.State {
	case core.StateCreating:
		return rec.CreateDeadline, 0
	case core.StateReady:
		fixed = rec.ExpiresAt
		if !rec.WakeAt.IsZero() && rec.WakeAt.Before(fixed) {
			fixed = rec.WakeAt
		}

		if rec.IdleTimeout > 0 {
			return fixed, rec.IdleTimeout
		}

		return fixed, 0
	case core.StateStopping:
		// Always due: the downstream session still has to end.
		return time.Time{}, 0
	case core.StateStopped:
		return rec.RetainUntil, 0
	}

	// An unknown state is surfaced to the reaper rather than left forever.
	return time.Time{}, 0
}

// isDue is the exact predicate of Store.Due.
func isDue(rec *core.Record, now time.Time) bool {
	fixed, idle := dueInputs(rec)
	if rec.State == core.StateStopping {
		return true
	}

	if now.After(fixed) {
		return true
	}

	return idle > 0 && now.Sub(rec.LastActive) > idle
}

// dueTime is the instant from which isDue holds; it orders Due results.
func dueTime(rec *core.Record) time.Time {
	fixed, idle := dueInputs(rec)
	if idle > 0 {
		if t := rec.LastActive.Add(idle); t.Before(fixed) {
			return t
		}
	}

	return fixed
}

// gcra turns a rate and a burst into the two parameters of the generic cell
// rate algorithm, which is a token bucket that stores one number: interval is
// the time one token takes to refill, tolerance is how far ahead of the clock
// the bucket may run (burst-1 tokens).
func gcra(perSecond float64, burst int) (interval, tolerance time.Duration) {
	if burst < 1 {
		burst = 1
	}

	iv := float64(time.Second) / perSecond
	if math.IsNaN(iv) || iv > float64(maxRateInterval) {
		iv = float64(maxRateInterval)
	}

	if iv < float64(time.Microsecond) {
		iv = float64(time.Microsecond)
	}

	tol := iv * float64(burst-1)
	if tol > float64(maxRateTolerance) {
		tol = float64(maxRateTolerance)
	}

	return time.Duration(iv), time.Duration(tol)
}

func unavailable(cause error) error {
	return core.Unavailable("state store unavailable", unavailableRetryAfter, cause)
}

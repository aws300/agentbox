package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	// defaultTurnLeaseTTL is how long the lease of a turn lasts without a
	// renewal. A turn may run for StreamTimeout, far longer, so the lease is
	// renewed every third of it while the turn runs; the TTL only decides how
	// soon a conversation is free again after a replica died mid-turn.
	defaultTurnLeaseTTL = time.Minute

	// turnReleaseTimeout bounds the release of the lease, which runs after
	// the turn's own context may already be cancelled.
	turnReleaseTimeout = 5 * time.Second
)

// errTurnLeaseLost ends a turn whose lease could not be kept: another turn may
// now be running on the conversation.
var errTurnLeaseLost = errors.New("agent: the lease of the conversation was lost")

// errConversationEnded ends a turn whose conversation its owner ended.
var errConversationEnded = errors.New("agent: the conversation was ended")

// WithTurnLeaseTTL sets how long the lease that serialises the turns of one
// conversation lasts without a renewal. Default one minute.
func WithTurnLeaseTTL(ttl time.Duration) Option {
	return func(s *Service) {
		if ttl > 0 {
			s.turnLeaseTTL = ttl
		}
	}
}

// turnKey is the lease key of a conversation. Like conversationKey it is a
// digest of (owner key, agent, handle), so the lease of one principal's
// conversation can never collide with another's.
func turnKey(ownerKey, agent, handle string) string {
	sum := sha256.Sum256([]byte("agent-turn\x00" + ownerKey + "\x00" + agent + "\x00" + handle))

	return "agent:turn:" + hex.EncodeToString(sum[:])
}

// beginTurn takes the lease of the conversation for one turn, so that two
// turns never run on it at the same time, on this replica or on another: the
// harness would interleave their messages in one session.
//
// The returned context is cancelled, with errTurnLeaseLost as its cause, when
// the lease cannot be kept. end releases the lease; it must be called when
// the turn is over, however it ended.
//
// A conversation that already has a turn running is a Conflict, not
// Unavailable. Unavailable is HTTP 503 and gRPC UNAVAILABLE, which client
// transports, gRPC retry policies and proxies replay on their own; the replay
// would land once the first turn is over and deliver the same message as a
// second turn the caller never decided to send. Conflict (HTTP 409, gRPC
// ALREADY_EXISTS, the MCP tool error "conflict", HTTP 409 on A2A) is not
// replayed by anything, and says what happened: the request collides with the
// state of the conversation. The caller decides whether to send the message
// again when the running turn has ended.
func (s *Service) beginTurn(
	ctx context.Context, p *core.Principal, agent, handle string,
) (context.Context, func(), error) {
	key, holder := turnKey(p.OwnerKey, agent, handle), core.NewID()
	ended := endedKey(p.OwnerKey, agent, handle)

	ok, err := s.store.AcquireLease(ctx, key, holder, s.turnLeaseTTL)
	if err != nil {
		return nil, nil, core.AsError(err)
	}

	if !ok {
		return nil, nil, core.Conflict("another turn of this conversation is still running; wait for it to end")
	}

	ctx, cancel := context.WithCancelCause(ctx)
	renewed := make(chan struct{})

	// End, on this replica, cancels the turn through this entry; on another
	// replica it is seen by keepTurn.
	s.turnMu.Lock()
	s.turns[key] = cancel
	s.turnMu.Unlock()

	go func() {
		defer close(renewed)

		s.keepTurn(ctx, cancel, key, holder, ended)
	}()

	end := func() {
		cancel(nil)
		<-renewed

		s.turnMu.Lock()
		delete(s.turns, key)
		s.turnMu.Unlock()

		// The turn's context may be cancelled; the lease must still go.
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), turnReleaseTimeout)
		defer rcancel()

		err := s.store.ReleaseLease(rctx, key, holder)
		if err != nil {
			// It expires by itself after the TTL.
			s.log.WarnContext(rctx, "agent: the lease of a conversation was not released", "error", err)
		}
	}

	return ctx, end, nil
}

// keepTurn renews the lease until ctx ends. It cancels the turn when the
// lease is held by someone else, or when the store has not confirmed it for
// a whole TTL: from then on the store may have given it away. It also ends
// the turn when the conversation was ended through another replica.
func (s *Service) keepTurn(ctx context.Context, cancel context.CancelCauseFunc, key, holder, ended string) {
	ticker := time.NewTicker(s.turnLeaseTTL / 3)
	defer ticker.Stop()

	confirmed := time.Now()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		if gone, rerr := s.store.Revoked(ctx, ended); rerr == nil && gone {
			cancel(errConversationEnded)

			return
		}

		ok, err := s.store.RenewLease(ctx, key, holder, s.turnLeaseTTL)

		switch {
		case ctx.Err() != nil:
			return
		case err == nil && ok:
			confirmed = time.Now()
		case err == nil, time.Since(confirmed) >= s.turnLeaseTTL:
			s.log.WarnContext(ctx, "agent: the lease of a conversation was lost; ending the turn", "error", err)
			cancel(errTurnLeaseLost)

			return
		}
	}
}

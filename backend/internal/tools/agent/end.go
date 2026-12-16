package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	// endedRetention is how long an ended conversation is remembered: for
	// that long a repeated End succeeds, and a turn still running on another
	// replica learns that it must stop.
	endedRetention = 10 * time.Minute

	// defaultEndWait is how long End waits for a running turn of the
	// conversation to stop before it stops the session regardless.
	defaultEndWait = 5 * time.Second
	endPoll        = 50 * time.Millisecond
	// stopTimeout bounds the downstream stop of End.
	stopTimeout = 30 * time.Second
)

// WithEndWait sets how long End waits for a running turn to stop.
func WithEndWait(d time.Duration) Option {
	return func(s *Service) {
		if d > 0 {
			s.endWait = d
		}
	}
}

// endedKey marks an ended conversation on the revocation list. Like
// conversationKey it is a digest of (owner key, agent, handle). Handles are
// random and never issued twice, so the mark never meets a later
// conversation.
func endedKey(ownerKey, agent, handle string) string {
	sum := sha256.Sum256([]byte("agent-ended\x00" + ownerKey + "\x00" + agent + "\x00" + handle))

	return "agent:ended:" + hex.EncodeToString(sum[:])
}

// End ends a conversation of the principal in ctx with the agent (action
// agent:invoke: whoever may talk to the agent may stop talking to it). It
// reports whether the agent's session was stopped downstream.
//
// In this order:
//
//  1. The handle is taken out of the store. From here on it is NotFound for
//     an invocation, whatever happens next.
//  2. A turn still running on the conversation is cancelled: at once on this
//     replica, at its next lease renewal on another.
//  3. The runtime session behind the harness is stopped, with the same kind
//     of credential an invocation uses. When that fails the conversation is
//     ended all the same: nothing can reach the session any more, and it
//     ends at the harness's idle timeout (15 minutes unless the harness sets
//     another, reference/sources/aws-agentcore-devguide/harness-operations.md).
//     The failure is audited and logged, and stopped is false.
//
// A handle of another principal, of another agent, or one that never existed
// or has expired is NotFound. Ending a conversation again within
// endedRetention succeeds with stopped false.
//
// The harness's memory of the principal (its actorId) is not touched: it is
// the administrator's choice whether the harness keeps one.
func (s *Service) End(ctx context.Context, name, conversation string) (stopped bool, err error) {
	p, a, err := s.authorize(ctx, name)
	if err != nil {
		return false, err
	}

	if !validHandle(conversation) {
		return false, core.NotFound("conversation")
	}

	ended := endedKey(p.OwnerKey, a.Name, conversation)

	raw, err := s.store.TakeOnce(ctx, conversationKey(p.OwnerKey, a.Name, conversation))
	if err != nil {
		if !core.IsCode(err, core.CodeNotFound) {
			return false, core.AsError(err)
		}

		again, rerr := s.store.Revoked(ctx, ended)
		if rerr != nil {
			return false, core.AsError(rerr)
		}

		if again {
			return false, nil
		}

		return false, core.NotFound("conversation")
	}

	// The handle is gone; nothing below may leave the session running
	// because the caller went away.
	ctx = context.WithoutCancel(ctx)

	err = s.store.Revoke(ctx, ended, endedRetention)
	if err != nil {
		// Only the repeat and the cancellation across replicas depend on it.
		s.log.WarnContext(ctx, "agent: an ended conversation was not marked", "agent", a.Name, "error", err)
	}

	key := turnKey(p.OwnerKey, a.Name, conversation)

	s.turnMu.Lock()
	cancel := s.turns[key]
	s.turnMu.Unlock()

	if cancel != nil {
		cancel(errConversationEnded)
	}

	// Holding the turn lease means no invocation is in flight, so none can
	// bring the session back after the stop. A turn on another replica may
	// take longer to notice than this waits; the stop then ends its stream.
	holder := core.NewID()
	if s.awaitTurn(ctx, key, holder) {
		defer func() {
			rctx, rcancel := context.WithTimeout(ctx, turnReleaseTimeout)
			defer rcancel()

			_ = s.store.ReleaseLease(rctx, key, holder)
		}()
	}

	req := HarnessRequest{ARN: a.HarnessARN, SessionID: string(raw), ActorID: actorID(p.OwnerKey)}
	ev := core.AuditEvent{
		RequestID: core.RequestID(ctx),
		Principal: p,
		Action:    core.ActionAgentInvoke,
		Resource:  resource(a.Name),
	}

	reason, err := s.credentials(ctx, p, a, &req, &ev)
	if err != nil {
		s.log.WarnContext(ctx, "agent: the session of an ended conversation was not stopped",
			"agent", a.Name, "reason", reason, "error", err)
		s.audit(ctx, ev, core.OutcomeError, "end_conversation: "+reason, "")

		return false, nil
	}

	sctx, scancel := context.WithTimeout(ctx, stopTimeout)
	defer scancel()

	requestID, err := s.harness.Stop(sctx, req)
	if err != nil {
		_, reason = mapHarnessError(err)
		if requestID == "" {
			requestID = requestIDOfError(err)
		}

		s.log.WarnContext(ctx, "agent: the session of an ended conversation was not stopped",
			"agent", a.Name, "reason", reason, "error", err)
		s.audit(ctx, ev, core.OutcomeError, "end_conversation: "+reason, requestID)

		return false, nil
	}

	s.audit(ctx, ev, core.OutcomeOK, "end_conversation", requestID)

	return true, nil
}

// awaitTurn takes the turn lease of a conversation for holder, waiting up to
// endWait for a running turn to give it up.
func (s *Service) awaitTurn(ctx context.Context, key, holder string) bool {
	deadline := time.Now().Add(s.endWait)

	for {
		ok, err := s.store.AcquireLease(ctx, key, holder, stopTimeout+turnReleaseTimeout)
		if err != nil {
			return false
		}

		if ok || !time.Now().Before(deadline) {
			return ok
		}

		time.Sleep(endPoll)
	}
}

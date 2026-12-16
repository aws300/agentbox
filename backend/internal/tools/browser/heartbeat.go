package browser

import (
	"context"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

// The heartbeat of the view page (docs/architecture.zh.md §6.2).
//
// What a person does in a Live View goes from their browser straight to AWS;
// agentbox sees none of it. Without a signal of its own, a browser a person
// took over could only be kept for its whole lifetime (up to eight hours,
// also when the person closed the tab) or be cut off in the middle of a
// sign-in. So the view page says that it is open:
//
//   - The page sends Heartbeat about every 25 seconds while it shows the
//     browser, and stops when it is closed or hidden for a while.
//   - A heartbeat is activity on the browser, whoever holds control, like a
//     CDP message is. It never moves the absolute lifetime.
//   - Under human control (or an unconfirmed pause) the idle limit of the
//     record is viewGrace, 90 seconds: three missed heartbeats and slack.
//     When it passes, the reaper returns control to the agent and the
//     environment's idle limit runs from that moment. Control is returned
//     rather than the browser stopped: a network that was only flaky costs
//     the person one more click on "Take control", not their session, and a
//     browser that really was abandoned still ends when the idle limit passes
//     without the agent using it.
//   - The reaper works with the maintenance role, which may look sessions up
//     and stop them and nothing else; it cannot resume the automation stream
//     (bedrock-agentcore:UpdateBrowserStream). It therefore changes only
//     agentbox's own record, and marks it: the next CDP connection resumes
//     the stream with the session of the agent that connects, before it
//     dials. No permission is added to the maintenance role.

// ViewStatus is the answer to a heartbeat: what the view page shows.
type ViewStatus struct {
	// Control is who drives the browser now.
	Control Control
	// Ended is true when the browser no longer runs. Control and ExpiresAt
	// are then unset.
	Ended bool
	// ExpiresAt is the absolute end of the browser.
	ExpiresAt time.Time
}

// Heartbeat records that the view page holding handle is open (action
// browser:view). The caller is verified exactly like for SetBrowserControl:
// the signed-in user of the view request, with a valid control handle;
// anyone else is told the handle does not exist.
//
// It counts as activity on the browser and renews the handle. It issues no
// Live View address and does not extend the lifetime of the browser. It
// returns who drives the browser now, which the page cannot know by itself:
// the reaper may have returned control, the owner may have stopped the
// browser.
func (s *Service) Heartbeat(ctx context.Context, handle string) (*ViewStatus, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	g, rec, err := s.grant(ctx, p, handle)
	if err != nil {
		return nil, err
	}

	err = s.authz.Check(ctx, p, core.ActionBrowserView, core.Environment(rec.Environment, rec.ID))
	if err != nil {
		return nil, err
	}

	if s.requireReady(rec) != nil || over(rec, s.now()) == reasonIdle {
		// Ended, or about to be ended by the reaper: a heartbeat does not
		// bring a browser back.
		return &ViewStatus{Ended: true}, nil
	}

	s.touch(ctx, rec)
	// Best effort: the handle is still valid for what is left of its time.
	_ = s.putGrant(ctx, handle, g, rec)

	return &ViewStatus{Control: s.view(rec).Control, ExpiresAt: rec.ExpiresAt}, nil
}

// returnControl gives a browser back to the agent when the person who took
// it over is gone: no heartbeat for the view grace. Only agentbox's record
// changes; see the note at the top of this file for why AWS is not called.
func (r *Reaper) returnControl(ctx context.Context, rec *core.Record) {
	s := r.svc

	// Read again: a heartbeat moves the activity time without changing the
	// version, and may have arrived since the store reported the record.
	rec, err := s.store.Get(ctx, rec.OwnerKey, core.RecordBrowser, rec.ID)
	if err != nil || rec.State != core.StateReady || over(rec, s.now()) != reasonUnattended {
		return
	}

	applyControl(rec, controlAgent, "", s.now(), false)

	err = s.store.Update(ctx, rec)
	if err != nil {
		// Someone changed the record; the next sweep sees the result.
		return
	}

	s.auditor.Record(ctx, core.AuditEvent{
		Time:       s.now(),
		OwnerKey:   rec.OwnerKey,
		Background: true,
		Action:     core.ActionBrowserControl,
		Resource:   core.Environment(rec.Environment, rec.ID),
		Outcome:    core.OutcomeOK,
		Reason:     "control_returned_view_gone",
	})
}

// resumeAutomation resumes the automation stream of a browser whose control
// the reaper returned, with the session of p, the agent that is connecting.
// It returns the record without the mark. The caller holds the browser's
// connection lease, so no other connection does the same at the same time.
func (s *Service) resumeAutomation(ctx context.Context, p *core.Principal, rec *core.Record) (*core.Record, error) {
	err := s.setAutomation(ctx, p, rec, true)
	if err != nil {
		if s.sessionGone(ctx, p, rec) {
			return nil, core.Unsupported("the browser has ended")
		}

		return nil, core.Unavailable("the browser's automation could not be resumed yet; retry", 2*time.Second, err)
	}

	for range 5 {
		// A person may have taken the browser again meanwhile.
		err = s.requireAutomatable(rec)
		if err != nil {
			return nil, err
		}

		if rec.Meta[metaResume] == "" {
			return rec, nil
		}

		delete(rec.Meta, metaResume)

		err = s.store.Update(ctx, rec)
		if err == nil {
			s.audit(ctx, p, core.ActionBrowserAutomate, rec, core.OutcomeOK, "automation_resumed")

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

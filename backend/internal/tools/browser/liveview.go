package browser

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

// Live View (docs/architecture.zh.md §6.2). A presigned Live View address
// lets whoever holds it watch and operate the browser, so asking for a view
// and receiving the address are two separate steps:
//
//  1. RequestLiveView (public API, MCP tool) records who asked and returns a
//     link to the view page. The link holds a random reference and grants
//     nothing: opening it, fetching it or previewing it changes nothing.
//  2. The view page signs the user in and asks them to confirm. Its backend
//     then calls ViewService on the internal listener with that user's own
//     access token. RedeemLiveView checks that this user is the user of the
//     principal that asked, consumes the reference atomically, and returns
//     the presigned address to the page, and to nothing a model reads.

// viewRequest is what is stored, under the digest of the reference, for a
// pending view request.
type viewRequest struct {
	BrowserID   string    `json:"browser_id"`
	OwnerKey    string    `json:"owner_key"`
	UserKey     string    `json:"user_key"`
	Environment string    `json:"environment"`
	Name        string    `json:"name,omitempty"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// controlGrant is what is stored, under the digest of the control handle,
// after a redemption. It is not a bearer capability: SetBrowserControl and
// Heartbeat also require the same signed-in user. ExpiresAt moves forward
// with every use of the handle; see grant.
type controlGrant struct {
	BrowserID   string    `json:"browser_id"`
	OwnerKey    string    `json:"owner_key"`
	UserKey     string    `json:"user_key"`
	Environment string    `json:"environment"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// metaControlHandle is the store key of the handle that took the browser
// over, kept in the record while a person holds it.
const metaControlHandle = "control_handle_key"

// ViewRequestInfo describes a pending view request for the confirmation text.
type ViewRequestInfo struct {
	BrowserName string
	Environment string
	ExpiresAt   time.Time
}

// LiveView is the result of a redemption. URL is a bearer capability: it
// goes to the view component and nowhere else, and is never logged.
type LiveView struct {
	URL            string
	ExpiresAt      time.Time
	ViewportWidth  int
	ViewportHeight int
	ControlHandle  string
}

// RequestLiveView records a request to watch the caller's browser and
// returns a link to the view page (action browser:view). Only a user or an
// agent acting for a user may ask: a workload has no person who could
// confirm, so it is refused. The request is valid for five minutes.
func (s *Service) RequestLiveView(ctx context.Context, browserID string) (pageURL string, expiresAt time.Time, err error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return "", time.Time{}, err
	}

	rec, err := s.record(ctx, p, browserID, core.ScopeBrowserView)
	if err != nil {
		return "", time.Time{}, err
	}

	err = s.authz.Check(ctx, p, core.ActionBrowserView, core.Environment(rec.Environment, rec.ID))
	if err != nil {
		return "", time.Time{}, err
	}

	if (p.Kind != core.KindUser && p.Kind != core.KindDelegated) || p.UserKey == "" {
		s.audit(ctx, p, core.ActionBrowserView, rec, core.OutcomeDeny, "no_user")

		return "", time.Time{}, core.Forbidden()
	}

	base := strings.TrimRight(s.cfg.Server.ViewPageURL, "/")
	if base == "" {
		return "", time.Time{}, core.Unsupported("Live View is not enabled on this server")
	}

	err = s.requireReady(rec)
	if err != nil {
		return "", time.Time{}, err
	}

	now := s.now()
	ttl := min(viewRequestTTL, rec.ExpiresAt.Sub(now))
	ref := core.NewID()

	raw, err := json.Marshal(viewRequest{
		BrowserID:   rec.ID,
		OwnerKey:    rec.OwnerKey,
		UserKey:     p.UserKey,
		Environment: rec.Environment,
		Name:        rec.Name,
		ExpiresAt:   now.Add(ttl),
	})
	if err != nil {
		return "", time.Time{}, core.Internal(err)
	}

	err = s.store.PutOnce(ctx, viewKey(ref), raw, ttl)
	if err != nil {
		return "", time.Time{}, err
	}

	s.audit(ctx, p, core.ActionBrowserView, rec, core.OutcomeOK, "view_requested")

	return base + "/view/" + ref, now.Add(ttl), nil
}

// errNoView is the one answer to every reference that the caller may not
// redeem: unknown, spent, expired, someone else's, or presented by a
// workload or an agent.
func errNoView() *core.Error { return core.NotFound("live view request") }

// pendingView returns the view request behind ref if the caller is the user
// it was made for. It consumes nothing.
func (s *Service) pendingView(ctx context.Context, p *core.Principal, ref string) (*viewRequest, error) {
	// Only a person signed in as themself: not an agent acting for them and
	// not a workload. A principal without a user key cannot be compared.
	if p.Kind != core.KindUser || p.UserKey == "" || !validID(ref) {
		return nil, errNoView()
	}

	raw, err := s.store.PeekOnce(ctx, viewKey(ref))
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return nil, errNoView()
		}

		return nil, err
	}

	var vr viewRequest

	err = json.Unmarshal(raw, &vr)
	if err != nil || vr.UserKey == "" || !sameKey(vr.UserKey, p.UserKey) || !s.now().Before(vr.ExpiresAt) {
		return nil, errNoView()
	}

	return &vr, nil
}

func sameKey(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// GetLiveViewRequest describes a pending view request to the user it was
// made for, so the view page can ask for confirmation. It consumes nothing
// and reveals only the browser's name, its environment and the expiry.
func (s *Service) GetLiveViewRequest(ctx context.Context, ref string) (*ViewRequestInfo, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	vr, err := s.pendingView(ctx, p, ref)
	if err != nil {
		return nil, err
	}

	return &ViewRequestInfo{BrowserName: vr.Name, Environment: vr.Environment, ExpiresAt: vr.ExpiresAt}, nil
}

// RedeemLiveView consumes a view request and returns a presigned Live View
// address (action browser:view). The caller is the signed-in user, calling
// through the view page's backend on the internal listener.
//
// Checks, in order: the caller is a user (not an agent, not a workload) and
// is the user of the principal that asked (same issuer, partition and
// subject, compared as user keys); the token carries browser:view and policy
// permits it on the browser's environment; the browser is still ready and
// still belongs to the owner key that asked. Then the reference is consumed
// atomically: of two replicas handling the same confirmation at most one
// issues an address.
func (s *Service) RedeemLiveView(ctx context.Context, ref string) (*LiveView, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	vr, err := s.pendingView(ctx, p, ref)
	if err != nil {
		return nil, err
	}

	res := core.Environment(vr.Environment, vr.BrowserID)

	err = s.authz.Check(ctx, p, core.ActionBrowserView, res)
	if err != nil {
		return nil, err
	}

	// The browser is looked up under the owner key recorded with the
	// request, never under anything the caller sent.
	rec, err := s.store.Get(ctx, vr.OwnerKey, core.RecordBrowser, vr.BrowserID)
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return nil, errNoView()
		}

		return nil, err
	}

	if rec.OwnerKey != vr.OwnerKey || s.requireReady(rec) != nil || rec.Downstream[dsSessionID] == "" {
		return nil, errNoView()
	}

	now := s.now()
	ttl := liveViewDefaultTTL

	if env, ok := s.environment(rec.Environment); ok {
		ttl = env.Browser.LiveViewTTL.Or(liveViewDefaultTTL)
	}

	ttl = min(ttl, liveViewMaxTTL, p.ExpiresAt.Sub(now), rec.ExpiresAt.Sub(now))

	// Whose AWS session signs the address. The browser was started by the
	// requesting owner (usually an agent acting for the user), but the one
	// who will hold and use the address is the user who just confirmed, and
	// only that user's verified token is present here. Signing with the
	// user's own tagged session is therefore both the only option that
	// needs no stored credential and the truthful one: CloudTrail attributes
	// the Live View connection to the person watching (their source identity
	// and session tags), and agentbox's audit record of this redemption ties
	// that person to the browser id, whose record names the requesting
	// owner. The user is entitled to the browser by the checks above, not by
	// IAM: the data plane role is the same for every principal.
	//
	// UNVERIFIED (architecture §12 items 2 and 6): if AWS-side tag
	// conditions are later added to browser sessions, the user's session
	// tags must satisfy them for a browser their agent started.
	cfg, err := s.aws.Config(ctx, p)
	if err != nil {
		return nil, err
	}

	if cfg.Credentials == nil {
		return nil, core.Internal(errors.New("aws session of the principal has no credentials"))
	}

	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return nil, core.Unavailable("AWS credentials are not available; retry", 5*time.Second, err)
	}

	if creds.CanExpire {
		ttl = min(ttl, creds.Expires.Sub(now))
	}

	ttl = ttl.Truncate(time.Second)
	if ttl < time.Second {
		return nil, core.Unauthenticated("access token expired")
	}

	// Everything that can fail has been done. Consume the reference: the
	// loser of a race gets the same answer as a stranger.
	_, err = s.store.TakeOnce(ctx, viewKey(ref))
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return nil, errNoView()
		}

		return nil, err
	}

	signed, err := presignLiveView(ctx, creds, s.aws.Region(),
		s.streamURL(rec.Downstream[dsBrowser], rec.Downstream[dsSessionID], "live-view"), ttl, now)
	if err != nil {
		s.audit(ctx, p, core.ActionBrowserView, rec, core.OutcomeError, "presign_failed")

		return nil, core.Internal(err)
	}

	out := &LiveView{URL: signed, ExpiresAt: now.Add(ttl)}

	_, err = fmt.Sscanf(rec.Meta[metaViewport], "%dx%d", &out.ViewportWidth, &out.ViewportHeight)
	if err != nil {
		out.ViewportWidth, out.ViewportHeight = defaultViewportWidth, defaultViewportHeight
	}

	out.ControlHandle = s.issueControlHandle(ctx, rec, p)

	s.touch(ctx, rec)

	ev := core.AuditEvent{
		Time:           now,
		RequestID:      core.RequestID(ctx),
		Principal:      p,
		Action:         core.ActionBrowserView,
		Resource:       res,
		Outcome:        core.OutcomeOK,
		Reason:         "view_redeemed",
		AWSTarget:      s.cfg.AWS.DataPlaneRoleARN,
		SourceIdentity: s.aws.SourceIdentity(p),
	}
	s.auditor.Record(ctx, ev)

	return out, nil
}

// issueControlHandle stores a control grant and returns its handle, or ""
// when it could not be stored (the view still works; taking over does not).
func (s *Service) issueControlHandle(ctx context.Context, rec *core.Record, p *core.Principal) string {
	handle := core.NewID()

	err := s.putGrant(ctx, handle, &controlGrant{
		BrowserID:   rec.ID,
		OwnerKey:    rec.OwnerKey,
		UserKey:     p.UserKey,
		Environment: rec.Environment,
	}, rec)
	if err != nil {
		return ""
	}

	return handle
}

// putGrant stores g under the handle, valid for controlHandleTTL from now
// and never beyond the lifetime of the browser.
func (s *Service) putGrant(ctx context.Context, handle string, g *controlGrant, rec *core.Record) error {
	now := s.now()

	ttl := min(controlHandleTTL, rec.ExpiresAt.Sub(now))
	if ttl <= 0 {
		return errNoHandle()
	}

	g.ExpiresAt = now.Add(ttl)

	raw, err := json.Marshal(g)
	if err != nil {
		return core.Internal(err)
	}

	return s.store.PutOnce(ctx, controlKey(handle), raw, ttl)
}

// errNoHandle is the one answer to every control handle the caller may not
// use: unknown, expired, someone else's, or presented by a workload or an
// agent.
func errNoHandle() *core.Error { return core.NotFound("control handle") }

// grant returns the control grant behind handle and the record of its
// browser, if the caller is the signed-in user the handle was issued to.
//
// A handle is valid for controlHandleTTL after its last use, and every use
// (a heartbeat, a control change) renews it: it lives as long as the view
// page that holds it is open and expires a bounded time after the page is
// gone. No handle outlives that because it once took the browser over: when
// its page is gone the reaper returns control (see returnControl), so there
// is nothing left that only this handle could hand back.
func (s *Service) grant(ctx context.Context, p *core.Principal, handle string) (*controlGrant, *core.Record, error) {
	// Only a person signed in as themself: not an agent acting for them and
	// not a workload.
	if p.Kind != core.KindUser || p.UserKey == "" || !validID(handle) {
		return nil, nil, errNoHandle()
	}

	raw, err := s.store.PeekOnce(ctx, controlKey(handle))
	if err != nil {
		return nil, nil, storeErr(err, "control handle")
	}

	var g controlGrant

	err = json.Unmarshal(raw, &g)
	if err != nil || g.UserKey == "" || !sameKey(g.UserKey, p.UserKey) || !s.now().Before(g.ExpiresAt) {
		return nil, nil, errNoHandle()
	}

	// The browser is looked up under the owner key recorded with the grant,
	// never under anything the caller sent.
	rec, err := s.store.Get(ctx, g.OwnerKey, core.RecordBrowser, g.BrowserID)
	if err != nil {
		return nil, nil, storeErr(err, "control handle")
	}

	if rec.OwnerKey != g.OwnerKey {
		return nil, nil, errNoHandle()
	}

	return &g, rec, nil
}

// SetBrowserControl hands the browser to the person watching it, or back to
// the agent (action browser:control). Only the signed-in user of the view
// request, holding the control handle of a redemption, may call it.
//
// Taking over (ControlHuman): first the record is marked so that new CDP
// connections are refused and the existing one is dropped; then AWS is asked
// to pause the automation stream; and only when AWS confirmed is the browser
// reported as under human control. When the pause is not confirmed the
// browser stays closed to automation until a later call succeeds, or until
// the view page is gone and the reaper returns control.
//
// Handing back (ControlAgent): AWS is asked to resume the stream, and only
// after it confirmed are CDP connections accepted again.
//
// From the takeover on, the browser stays with the person only while the
// view page sends heartbeats; see Heartbeat.
func (s *Service) SetBrowserControl(ctx context.Context, handle string, want Control) (Control, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return "", err
	}

	if want != ControlAgent && want != ControlHuman {
		return "", core.Invalid("control: agent or human")
	}

	g, rec, err := s.grant(ctx, p, handle)
	if err != nil {
		return "", err
	}

	if s.requireReady(rec) != nil {
		return "", errNoHandle()
	}

	err = s.authz.Check(ctx, p, core.ActionBrowserControl, core.Environment(rec.Environment, rec.ID))
	if err != nil {
		return "", err
	}

	s.touch(ctx, rec)
	// Best effort: the handle is still valid for what is left of its time.
	_ = s.putGrant(ctx, handle, g, rec)

	if want == ControlHuman {
		return s.takeOver(ctx, p, rec, controlKey(handle))
	}

	return s.handBack(ctx, p, rec)
}

func (s *Service) takeOver(ctx context.Context, p *core.Principal, rec *core.Record, handleKey string) (Control, error) {
	if rec.Meta[metaControl] == controlHuman {
		return ControlHuman, nil
	}

	// 1. Close the door: refuse new CDP connections, drop the current one.
	rec, err := s.setControl(ctx, rec, controlPausing, handleKey)
	if err != nil {
		return "", err
	}

	err = s.dropConnections(ctx, rec, "human_control")
	if err != nil {
		return "", core.Unavailable("the browser could not be taken over yet; retry", time.Second, err)
	}

	// 2. Ask AWS to pause the automation stream, with the session of the
	// user who is taking over (see RedeemLiveView for why theirs).
	err = s.setAutomation(ctx, p, rec, false)
	if err != nil {
		// Not confirmed: the record stays "pausing", automation stays shut.
		return "", core.Unavailable(
			"the pause was not confirmed; automation stays blocked. Retry, or hand the browser back",
			5*time.Second, err)
	}

	// 3. Confirmed: now it is under human control.
	_, err = s.setControl(context.WithoutCancel(ctx), rec, controlHuman, handleKey)
	if err != nil {
		return "", err
	}

	s.audit(ctx, p, core.ActionBrowserControl, rec, core.OutcomeOK, "human_control")

	return ControlHuman, nil
}

func (s *Service) handBack(ctx context.Context, p *core.Principal, rec *core.Record) (Control, error) {
	// Control that the reaper returned is with the agent already, but the
	// stream is still paused at AWS: handing back resumes it.
	if c := rec.Meta[metaControl]; (c == "" || c == controlAgent) && rec.Meta[metaResume] == "" {
		return ControlAgent, nil
	}

	err := s.setAutomation(ctx, p, rec, true)
	if err != nil {
		// Not confirmed: nothing changes, automation stays shut.
		return "", core.Unavailable("the browser could not be handed back yet; retry", 5*time.Second, err)
	}

	_, err = s.setControl(context.WithoutCancel(ctx), rec, controlAgent, "")
	if err != nil {
		return "", err
	}

	s.audit(ctx, p, core.ActionBrowserControl, rec, core.OutcomeOK, "agent_control")

	return ControlAgent, nil
}

func (s *Service) setAutomation(ctx context.Context, p *core.Principal, rec *core.Record, enabled bool) error {
	client, err := s.client(ctx, p)
	if err != nil {
		return err
	}

	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	reason := "pause_automation"
	if enabled {
		reason = "resume_automation"
	}

	reqID, err := client.SetAutomation(callCtx, rec.Downstream[dsBrowser], rec.Downstream[dsSessionID], enabled)
	s.auditAWS(ctx, p, core.ActionBrowserControl, rec, reason, reqID, err)

	return err
}

// setControl writes the control state of a ready browser with
// compare-and-set, as applyControl describes, with the automation stream
// confirmed running whenever control goes to the agent.
func (s *Service) setControl(ctx context.Context, rec *core.Record, control, handleKey string) (*core.Record, error) {
	for range 5 {
		if rec.State != core.StateReady {
			return nil, errNoHandle()
		}

		applyControl(rec, control, handleKey, s.now(), true)

		err := s.store.Update(ctx, rec)
		if err == nil {
			return rec, nil
		}

		if !core.IsCode(err, core.CodeConflict) {
			return nil, err
		}

		rec, err = s.store.Get(ctx, rec.OwnerKey, core.RecordBrowser, rec.ID)
		if err != nil {
			return nil, storeErr(err, "control handle")
		}
	}

	return nil, core.Unavailable("the browser is busy; retry", time.Second, nil)
}

// applyControl changes the control state in rec.
//
// Leaving the agent's control, the idle limit of the record becomes the view
// grace and the environment's limit is remembered; returning to the agent
// restores it. Either way the clock starts at now. Returning to the agent
// also starts a new connection epoch, because the revocation of the old one
// cannot be withdrawn. resumed says whether AWS confirmed that the
// automation stream runs again; when it did not, the record says so and the
// next CDP connection resumes the stream.
func applyControl(rec *core.Record, control, handleKey string, now time.Time, resumed bool) {
	if rec.Meta == nil {
		rec.Meta = map[string]string{}
	}

	prev := rec.Meta[metaControl]
	rec.Meta[metaControl] = control

	if control == controlAgent {
		delete(rec.Meta, metaControlHandle)

		if d, err := time.ParseDuration(rec.Meta[metaIdle]); err == nil {
			rec.IdleTimeout = d
		}

		delete(rec.Meta, metaIdle)

		if prev != "" && prev != controlAgent {
			rec.Meta[metaEpoch] = nextEpoch(epochOf(rec))
		}

		if resumed {
			delete(rec.Meta, metaResume)
		} else {
			rec.Meta[metaResume] = "1"
		}
	} else {
		rec.Meta[metaControlHandle] = handleKey

		if _, kept := rec.Meta[metaIdle]; !kept {
			rec.Meta[metaIdle] = rec.IdleTimeout.String()
		}

		rec.IdleTimeout = viewGrace
	}

	if now.After(rec.LastActive) {
		rec.LastActive = now
	}
}

func nextEpoch(epoch string) string {
	var n int

	_, _ = fmt.Sscanf(epoch, "%d", &n)

	return fmt.Sprintf("%d", n+1)
}

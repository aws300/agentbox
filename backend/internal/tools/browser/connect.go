package browser

import (
	"context"
	"encoding/json"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/identity"
)

// Connect returns the CDP address of a browser: agentbox's own WebSocket
// proxy, with no credential in it (action browser:automate). The upgrade
// request must carry the access token, or a ticket from CreateTicket.
//
// The direct AWS address is not implemented. The design allows it only when
// the environment sets allow_direct_cdp and policy permits browser:direct,
// and the default policy forbids that action for everyone; no method of this
// package returns an AWS address or SigV4 headers.
func (s *Service) Connect(ctx context.Context, browserID string) (cdpURL string, expiresAt time.Time, err error) {
	_, rec, err := s.automate(ctx, browserID)
	if err != nil {
		return "", time.Time{}, err
	}

	return s.cdpURL(rec.ID), rec.ExpiresAt, nil
}

// automate authorizes browser:automate on the caller's browser and checks
// that it can be automated now.
func (s *Service) automate(ctx context.Context, browserID string) (*core.Principal, *core.Record, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, nil, err
	}

	rec, err := s.record(ctx, p, browserID, core.ScopeBrowserCDP)
	if err != nil {
		return nil, nil, err
	}

	err = s.authz.Check(ctx, p, core.ActionBrowserAutomate, core.Environment(rec.Environment, rec.ID))
	if err != nil {
		return nil, nil, err
	}

	err = s.requireAutomatable(rec)
	if err != nil {
		return nil, nil, err
	}

	s.touch(ctx, rec)

	return p, rec, nil
}

// ticket is what is stored, under the digest of the ticket, for a one-time
// CDP ticket. It binds the browser, the action, the owner and the principal
// that was authorized when the ticket was issued.
type ticket struct {
	BrowserID string          `json:"browser_id"`
	Action    core.Action     `json:"action"`
	OwnerKey  string          `json:"owner_key"`
	Principal *core.Principal `json:"principal"`
	ExpiresAt time.Time       `json:"expires_at"`
}

// CreateTicket issues a one-time ticket for a CDP client that cannot send an
// Authorization header and returns the proxy address with the ticket in its
// query string (action browser:automate). The ticket is valid for the
// shorter of 60 seconds and the remaining life of the access token, and is
// consumed by the first upgrade that presents it. Only its digest is stored.
//
// The returned address is a bearer capability: it must not be logged and is
// never returned by an MCP tool.
func (s *Service) CreateTicket(ctx context.Context, browserID string) (cdpURL string, expiresAt time.Time, err error) {
	p, rec, err := s.automate(ctx, browserID)
	if err != nil {
		return "", time.Time{}, err
	}

	now := s.now()

	ttl := min(ticketMaxTTL, p.ExpiresAt.Sub(now), rec.ExpiresAt.Sub(now))
	if ttl <= 0 {
		return "", time.Time{}, core.Unauthenticated("access token expired")
	}

	secret := core.NewID()

	raw, err := json.Marshal(ticket{
		BrowserID: rec.ID,
		Action:    core.ActionBrowserAutomate,
		OwnerKey:  p.OwnerKey,
		Principal: p,
		ExpiresAt: now.Add(ttl),
	})
	if err != nil {
		return "", time.Time{}, core.Internal(err)
	}

	err = s.store.PutOnce(ctx, ticketKey(rec.ID, secret), raw, ttl)
	if err != nil {
		return "", time.Time{}, err
	}

	s.audit(ctx, p, core.ActionBrowserAutomate, rec, core.OutcomeOK, "ticket_issued")

	return s.cdpURL(rec.ID) + "?ticket=" + secret, now.Add(ttl), nil
}

// redeemTicket consumes a ticket presented for browserID and returns the
// principal it was issued to. The browser id is part of the stored key, so a
// ticket presented for another browser is simply unknown. Of any number of
// concurrent upgrades with the same ticket at most one succeeds.
//
// The caller re-authorizes the returned principal: a ticket proves that it
// was allowed when the ticket was issued, not that it still is.
func (s *Service) redeemTicket(ctx context.Context, browserID, secret string) (*core.Principal, error) {
	bad := core.Unauthenticated("the ticket is not valid")

	if !validID(browserID) || !validID(secret) {
		return nil, bad
	}

	raw, err := s.store.TakeOnce(ctx, ticketKey(browserID, secret))
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return nil, bad
		}

		return nil, err
	}

	var t ticket

	err = json.Unmarshal(raw, &t)
	if err != nil || t.Principal == nil {
		return nil, bad
	}

	now := s.now()
	if t.BrowserID != browserID || t.Action != core.ActionBrowserAutomate || t.OwnerKey != t.Principal.OwnerKey ||
		!now.Before(t.ExpiresAt) || t.Principal.Expired(now) {
		return nil, bad
	}

	revoked, err := s.revoked(ctx, t.Principal)
	if err != nil {
		return nil, err
	}

	if revoked {
		return nil, bad
	}

	return t.Principal, nil
}

// principalRevoked reports whether the token or the subject of p is on the
// revocation list, with the keys the token verifier uses.
func (s *Service) principalRevoked(ctx context.Context, p *core.Principal) (bool, error) {
	keys := []string{
		identity.TokenRevocationKey(p.TokenID),
		identity.SubjectRevocationKey(p.Issuer, p.Partition, p.Subject),
	}

	for _, key := range keys {
		revoked, err := s.store.Revoked(ctx, key)
		if err != nil || revoked {
			return revoked, err
		}
	}

	return false, nil
}

// touch records activity on a browser, for the idle limit. Best effort.
func (s *Service) touch(ctx context.Context, rec *core.Record) {
	_ = s.store.Touch(ctx, rec.OwnerKey, core.RecordBrowser, rec.ID, s.now())
}

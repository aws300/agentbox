package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// A box ticket lets a client that cannot set an Authorization header (a
// browser WebSocket, a page served from the sandbox domain) open the
// interactive shell or a port of one box, once.
//
// The ticket is 256 random bits. The store never holds it: the key is
// "box-ticket:" + hex(SHA-256(ticket)) and the value is the JSON form of
// TicketBinding. The proxy redeems it with RedeemTicket, compares BoxID (and
// Port) with the address it was presented on, puts Binding.Principal() in the
// context with core.WithPrincipal and calls API.Shell or API.Port, which
// authorize again.

// Purposes of a ticket.
const (
	TicketShell = "shell"
	TicketPort  = "port"
)

// maxTicketTTL is the longest a ticket can be redeemed.
const maxTicketTTL = 60 * time.Second

// TicketParam is the query parameter that carries a ticket.
const TicketParam = "ticket"

// TicketBinding is what a ticket stands for. It is the documented JSON value
// stored for the ticket.
type TicketBinding struct {
	// OwnerKey and BoxID name the box; Purpose is TicketShell or TicketPort;
	// Port is set for TicketPort.
	OwnerKey string `json:"owner_key"`
	BoxID    string `json:"box_id"`
	Purpose  string `json:"purpose"`
	Port     int    `json:"port,omitempty"`
	// ExpiresAt is when the ticket ends: at most 60 s after it was issued
	// and never after the access token it was issued for.
	ExpiresAt time.Time `json:"expires_at"`
	// Caller is the principal the ticket was issued to.
	Caller PrincipalSnapshot `json:"caller"`
}

// PrincipalSnapshot is a verified principal as stored with a ticket, so the
// redeeming connection is authorized as the same identity with the same
// scopes and the same token expiry. It holds no token.
type PrincipalSnapshot struct {
	IssuerName string               `json:"issuer_name"`
	Issuer     string               `json:"issuer"`
	Kind       core.Kind            `json:"kind"`
	Partition  []string             `json:"partition,omitempty"`
	Subject    string               `json:"subject"`
	Actor      string               `json:"actor,omitempty"`
	OwnerKey   string               `json:"owner_key"`
	UserKey    string               `json:"user_key,omitempty"`
	QuotaKey   string               `json:"quota_key"`
	Scopes     []string             `json:"scopes,omitempty"`
	Attributes map[string]core.Attr `json:"attributes,omitempty"`
	AWSTags    map[string]string    `json:"aws_tags,omitempty"`
	TokenID    string               `json:"token_id"`
	ExpiresAt  time.Time            `json:"expires_at"`
}

func snapshot(p *core.Principal) PrincipalSnapshot {
	return PrincipalSnapshot{
		IssuerName: p.IssuerName,
		Issuer:     p.Issuer,
		Kind:       p.Kind,
		Partition:  p.Partition,
		Subject:    p.Subject,
		Actor:      p.Actor,
		OwnerKey:   p.OwnerKey,
		UserKey:    p.UserKey,
		QuotaKey:   p.QuotaKey,
		Scopes:     p.Scopes,
		Attributes: p.Attributes,
		AWSTags:    p.AWSTags,
		TokenID:    p.TokenID,
		ExpiresAt:  p.ExpiresAt,
	}
}

// Principal returns the principal the ticket was issued to. Its expiry is
// that of the original access token.
func (b *TicketBinding) Principal() *core.Principal {
	c := b.Caller

	return &core.Principal{
		IssuerName: c.IssuerName,
		Issuer:     c.Issuer,
		Kind:       c.Kind,
		Partition:  c.Partition,
		Subject:    c.Subject,
		Actor:      c.Actor,
		OwnerKey:   c.OwnerKey,
		UserKey:    c.UserKey,
		QuotaKey:   c.QuotaKey,
		Scopes:     c.Scopes,
		Attributes: c.Attributes,
		AWSTags:    c.AWSTags,
		TokenID:    c.TokenID,
		ExpiresAt:  c.ExpiresAt,
	}
}

func ticketKey(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))

	return "box-ticket:" + hex.EncodeToString(sum[:])
}

func badTicket() *core.Error {
	return core.Unauthenticated("invalid or expired ticket")
}

// RedeemTicket consumes a ticket and returns what it is bound to. Of any
// number of concurrent redemptions exactly one succeeds. A ticket that is
// unknown, used, expired or issued for another purpose is Unauthenticated,
// without saying which.
//
// The caller must still compare BoxID (and Port) with the address the ticket
// came in on, and must authorize through API.Shell or API.Port as
// Binding.Principal().
func RedeemTicket(ctx context.Context, store core.Store, ticket, purpose string) (*TicketBinding, error) {
	if ticket == "" {
		return nil, badTicket()
	}

	raw, err := store.TakeOnce(ctx, ticketKey(ticket))
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return nil, badTicket()
		}

		return nil, storeErr(err)
	}

	var b TicketBinding

	err = json.Unmarshal(raw, &b)
	if err != nil {
		return nil, badTicket()
	}

	if b.Purpose != purpose || !time.Now().Before(b.ExpiresAt) || b.OwnerKey == "" ||
		b.OwnerKey != b.Caller.OwnerKey {
		return nil, badTicket()
	}

	return &b, nil
}

// Tickets issues box tickets for the RPC entrance.
type Tickets struct {
	store     core.Store
	authz     core.Authorizer
	publicURL string
	hosts     config.HostPattern
	now       func() time.Time
}

// NewTickets returns the ticket issuer. Addresses are built from
// server.public_url and the sandbox host pattern (server.sandbox_domain or
// server.sandbox_suffix).
func NewTickets(cfg *config.Config, store core.Store, authz core.Authorizer) *Tickets {
	return &Tickets{
		store:     store,
		authz:     authz,
		publicURL: cfg.Server.PublicURL,
		hosts:     cfg.Server.SandboxHosts(),
		now:       time.Now,
	}
}

// Issue creates a ticket for the caller's box and returns the address to
// open, with the ticket in its query string, and when it expires. The
// address is a bearer capability: it is returned to the caller of the RPC
// and goes nowhere else.
func (t *Tickets) Issue(ctx context.Context, api API, boxID, purpose string, port int) (string, time.Time, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return "", time.Time{}, err
	}

	// Get answers NotFound for a box of another principal.
	b, err := api.Get(ctx, boxID)
	if err != nil {
		return "", time.Time{}, err
	}

	address, err := t.address(ctx, p, b, purpose, port)
	if err != nil {
		return "", time.Time{}, err
	}

	if b.State != core.StateReady {
		return "", time.Time{}, ended()
	}

	now := t.now()

	expires := now.Add(maxTicketTTL)
	if p.ExpiresAt.Before(expires) {
		expires = p.ExpiresAt
	}

	ttl := expires.Sub(now)
	if ttl <= 0 {
		return "", time.Time{}, core.Unauthenticated("access token expired")
	}

	binding := TicketBinding{
		OwnerKey:  p.OwnerKey,
		BoxID:     b.ID,
		Purpose:   purpose,
		ExpiresAt: expires,
		Caller:    snapshot(p),
	}
	if purpose == TicketPort {
		binding.Port = port
	}

	raw, err := json.Marshal(binding)
	if err != nil {
		return "", time.Time{}, core.Internal(err)
	}

	ticket := core.NewID() + core.NewID()

	err = t.store.PutOnce(ctx, ticketKey(ticket), raw, ttl)
	if err != nil {
		return "", time.Time{}, storeErr(err)
	}

	return address + "?" + TicketParam + "=" + ticket, expires, nil
}

// address authorizes the purpose for the box and returns the address a
// ticket for it is used on, without the ticket.
func (t *Tickets) address(ctx context.Context, p *core.Principal, b *Box, purpose string, port int) (string, error) {
	var action core.Action

	switch purpose {
	case TicketShell:
		action = core.ActionBoxShell
	case TicketPort:
		action = core.ActionBoxPort
	default:
		return "", core.Invalid("purpose must be shell or port")
	}

	err := t.authz.Check(ctx, p, action, core.Environment(b.Environment, b.ID))
	if err != nil {
		return "", err
	}

	if purpose == TicketShell {
		if !b.Capabilities.Shell {
			return "", core.Unsupported("environment %q has no interactive shell", b.Environment)
		}

		return t.shellURL(b.ID)
	}

	if !slices.Contains(b.Capabilities.Ports, port) {
		return "", core.NotFound("port")
	}

	if !t.hosts.Enabled() {
		return "", core.Unsupported("port addresses are not enabled")
	}

	return "https://" + t.hosts.Format(port, b.ID) + "/", nil
}

// shellURL is the WebSocket address of the box's shell on the public host.
func (t *Tickets) shellURL(boxID string) (string, error) {
	u, err := url.Parse(t.publicURL)
	if err != nil || u.Host == "" {
		return "", core.Internal(fmt.Errorf("server.public_url %q is not a URL", t.publicURL))
	}

	scheme := "wss"
	if u.Scheme == "http" {
		scheme = "ws"
	}

	return scheme + "://" + u.Host + "/v1/boxes/" + boxID + "/shell", nil
}

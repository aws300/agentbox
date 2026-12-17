// Package ports serves the ports inside boxes on the sandbox domain:
// https://<port>-<box id>.<sandbox domain>/... (docs/architecture.zh.md §6.1,
// §7.1, §8.1).
//
// What a port returns is untrusted web content, written by whoever controls
// the box. It is therefore served only under the sandbox domain, which is
// separate from the domain of agentbox itself: the handler refuses every
// other host, so mounting it on the main domain by mistake serves nothing.
//
// # Authentication
//
// Every request needs one of:
//
//   - A verified principal in the request context ("Authorization: Bearer",
//     through the identity middleware in optional mode).
//   - A one-time ticket in the query (?ticket=...), issued for this box and
//     this port. A browser opens the address with the ticket once; the
//     handler redeems it, starts a session and redirects to the same address
//     without the ticket.
//   - The session cookie set by that exchange.
//
// Each request is then authorized again through box.API.Port as the
// principal, so stopping the box, revoking the token or changing policy
// takes effect on the next request.
//
// # The session
//
// The cookie holds 256 random bits and nothing else. The store holds, under
// the SHA-256 of that value, the principal the ticket was issued to, the box
// and the port, with a time to live: it is written with PutOnce and read
// with PeekOnce, which does not consume it, so one entry serves every
// request of the session and disappears by itself. A session ends at the
// earlier of the session lifetime (default 15 minutes) and the expiry of the
// access token the ticket was issued for; after that the client needs a new
// ticket. Without a session store (WithSessions) there is no cookie: a
// ticket then authorizes exactly one request, and browsers cannot load a
// page's sub-resources, so use Bearer.
//
// The cookie is named with the __Host- prefix and is HttpOnly, Secure,
// SameSite=Lax, Path=/ and has no Domain: browsers keep it to the exact host
// of one port of one box.
//
// # Isolation between boxes
//
// All boxes share the sandbox domain, so to a browser they are the same
// site and SameSite does not separate them. A request that authenticates
// with the cookie is therefore refused when the browser says it was started
// by another origin (Sec-Fetch-Site, or Origin when that is absent), except
// for a top-level navigation with a safe method. Cookies an application
// tries to set for a whole domain, or under the session cookie's name, are
// dropped from its responses.
//
// What reaches the box never includes the caller's Authorization header,
// the session cookie or the ticket.
//
// # Being embedded
//
// By default a port cannot be shown in a frame of another origin: the
// navigation of a frame is refused like any other request another origin
// starts. WithFrameAncestors names the origins that may embed a port (an
// application that shows a box's desktop or preview inside its own page).
// A request cannot prove which page frames it, so the rule is enforced by
// the browser: with the option set, the navigation of a frame is let
// through like a followed link, and every response carries
// "Content-Security-Policy: frame-ancestors" with exactly those origins, so
// a browser refuses to render the port inside any other page. The header is
// added next to whatever policy the application sends, and policies combine
// by intersection: an application can narrow the rule, never widen it. An
// X-Frame-Options header of the application is dropped, since frame-ancestors
// replaces it. Requests from inside the frame to its own origin are
// same-origin and were never restricted; requests another origin makes
// (fetch, images, forms, WebSockets) stay refused.
//
// The session cookie is SameSite=Lax, so it is sent inside a frame only
// when the embedding page is on the same site as the sandbox hosts (a
// sandbox suffix under the same registrable domain). An embedder on another
// site gets the first response of the ticket and then no session.
package ports

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

const (
	// PurposePort is the purpose a port ticket is issued for. It equals
	// box.TicketPort.
	PurposePort = "port"
	// TicketParam is the query parameter that carries a ticket.
	TicketParam = "ticket"
	// CookieName is the session cookie. The __Host- prefix makes browsers
	// refuse it unless it is Secure, has Path=/ and no Domain.
	CookieName = "__Host-agentbox-port"

	defaultSessionTTL = 15 * time.Minute
	sessionKeyPrefix  = "port-session:"
)

// TicketRedeemer consumes a one-time ticket. It returns the principal the
// ticket was issued to, only if the ticket was issued for purpose, for the
// box boxID and for port; anything else is an Unauthenticated error. It has
// the same shape as the one of entry/shell, so one adapter of
// box.RedeemTicket serves both (see entry/shell.TicketRedeemer).
type TicketRedeemer interface {
	Redeem(ctx context.Context, ticket, purpose, boxID string, port int) (*core.Principal, error)
}

// SessionStore is the part of core.Store that sessions use.
type SessionStore interface {
	PutOnce(ctx context.Context, key string, value []byte, ttl time.Duration) error
	PeekOnce(ctx context.Context, key string) ([]byte, error)
}

// Option configures the handler.
type Option func(*handler)

// WithSessions turns on cookie sessions, kept in store (a core.Store).
func WithSessions(store SessionStore) Option {
	return func(h *handler) { h.sessions = store }
}

// WithSessionTTL sets the longest a session lasts. Default 15 minutes. A
// session never outlives the access token its ticket was issued for.
func WithSessionTTL(d time.Duration) Option {
	return func(h *handler) {
		if d > 0 {
			h.sessionTTL = d
		}
	}
}

// WithFrameAncestors names the origins whose pages may show a port in a
// frame (scheme://host[:port], as config.Server validates them). Empty, the
// default, keeps ports unframeable by other origins. See "Being embedded".
func WithFrameAncestors(origins []string) Option {
	return func(h *handler) {
		h.frameAncestors = ""
		if len(origins) > 0 {
			h.frameAncestors = "frame-ancestors " + strings.Join(origins, " ")
		}
	}
}

// WithLogger sets the logger. Nothing logged contains a URL, a ticket or a
// cookie.
func WithLogger(l *slog.Logger) Option {
	return func(h *handler) {
		if l != nil {
			h.log = l
		}
	}
}

type handler struct {
	api        box.API
	redeem     TicketRedeemer
	hosts      config.HostPattern
	sessions   SessionStore
	sessionTTL time.Duration
	// frameAncestors is the Content-Security-Policy directive that lists
	// the origins allowed to embed a port, or "" when none is.
	frameAncestors string
	log            *slog.Logger
	now            func() time.Time
}

// NewHandler returns the handler of the sandbox domain, for hosts of the
// form <port>-<box id>.<sandboxDomain>. See NewHostHandler.
func NewHandler(api box.API, redeem TicketRedeemer, sandboxDomain string, opts ...Option) http.Handler {
	return NewHostHandler(api, redeem, config.DomainHosts(sandboxDomain), opts...)
}

// NewHostHandler returns the handler of the sandbox hosts, in either of
// their forms (config.Server.SandboxHosts). Route requests to it by host
// (everything the pattern covers except hosts the integrator reserves, such
// as the E2B API host), behind the identity middleware in optional mode. A
// host that does not parse strictly as a port of a box is answered 404, and
// with the zero pattern the handler serves nothing. redeem may be nil, which
// turns tickets off.
func NewHostHandler(api box.API, redeem TicketRedeemer, hosts config.HostPattern, opts ...Option) http.Handler {
	h := &handler{
		api:        api,
		redeem:     redeem,
		hosts:      hosts,
		sessionTTL: defaultSessionTTL,
		log:        slog.Default(),
		now:        time.Now,
	}

	for _, opt := range opts {
		opt(h)
	}

	return h
}

// session is what the store keeps for a cookie.
type session struct {
	BoxID     string          `json:"box_id"`
	Port      int             `json:"port"`
	Principal *core.Principal `json:"principal"`
}

func sessionKey(id string) string {
	sum := sha256.Sum256([]byte(id))

	return sessionKeyPrefix + hex.EncodeToString(sum[:])
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	port, boxID, ok := h.hosts.Parse(r.Host)
	if !ok {
		// Not a port address: the main domain, another domain, or a
		// malformed label. Say nothing about what exists.
		deny(w, core.NotFound("page"))

		return
	}

	ctx := r.Context()
	query := r.URL.Query()
	ticket := query.Get(TicketParam)

	p, bearer := core.PrincipalFrom(ctx)

	switch {
	case bearer:
		// A client with a token is not a browser session: no cookie, no
		// cross-origin concern.
	case ticket != "":
		if h.redeem == nil {
			deny(w, core.Unauthenticated("an access token is required"))

			return
		}

		tp, err := h.redeem.Redeem(ctx, ticket, PurposePort, boxID, port)
		if err != nil || tp == nil {
			if err == nil {
				err = core.Unauthenticated("invalid or expired ticket")
			}

			// A reload of the address the ticket came in on: the ticket
			// is spent, the session it started may still be there.
			sp, serr := h.session(ctx, r, boxID, port)
			if serr != nil || !h.sameOrigin(r) {
				deny(w, err)

				return
			}

			p = sp

			break
		}

		p = tp

		if h.sessions != nil {
			err = h.startSession(ctx, w, p, boxID, port)
			if err != nil {
				deny(w, err)

				return
			}

			// Take the ticket out of the address bar, the history and any
			// Referer before the page loads.
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				query.Del(TicketParam)

				target := url.URL{Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: query.Encode()}
				if !strings.HasPrefix(target.Path, "/") || strings.HasPrefix(target.Path, "//") {
					target.Path, target.RawPath = "/", ""
				}

				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Referrer-Policy", "no-referrer")
				h.frame(w.Header())
				http.Redirect(w, r, target.RequestURI(), http.StatusSeeOther)

				return
			}
		}
	default:
		sp, err := h.session(ctx, r, boxID, port)
		if err != nil {
			deny(w, err)

			return
		}

		if !h.sameOrigin(r) {
			deny(w, core.Forbidden())

			return
		}

		p = sp
	}

	// Authorize as the principal, on every request.
	target, err := h.api.Port(core.WithPrincipal(ctx, p), boxID, port)
	if err != nil {
		deny(w, err)

		return
	}

	base, err := url.Parse(target.BaseURL)
	if err != nil || base.Host == "" {
		h.log.ErrorContext(ctx, "ports: invalid port target", "box_id", boxID, "port", port)
		deny(w, core.Internal(err))

		return
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(base)
			stripCredentials(pr.Out)
		},
		Transport:     target.Transport,
		FlushInterval: -1, // streams and server-sent events pass as they come
		ModifyResponse: func(resp *http.Response) error {
			isolate(resp.Header)
			h.frame(resp.Header)

			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, perr error) {
			h.log.WarnContext(ctx, "ports: upstream failed", "box_id", boxID, "port", port, "error", redact(perr))
			deny(w, core.Unavailable("the port did not answer", time.Second, nil))
		},
	}

	proxy.ServeHTTP(w, r)
}

// startSession stores a new session and sets its cookie.
func (h *handler) startSession(
	ctx context.Context, w http.ResponseWriter, p *core.Principal, boxID string, port int,
) error {
	ttl := h.sessionTTL
	if left := p.ExpiresAt.Sub(h.now()); left < ttl {
		ttl = left
	}

	if ttl <= 0 {
		return core.Unauthenticated("access token expired")
	}

	raw, err := json.Marshal(session{BoxID: boxID, Port: port, Principal: p})
	if err != nil {
		return core.Internal(err)
	}

	id := core.NewID() + core.NewID()

	err = h.sessions.PutOnce(ctx, sessionKey(id), raw, ttl)
	if err != nil {
		return err //nolint:wrapcheck // already a core error; the caller fails closed
	}

	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    id,
		Path:     "/",
		MaxAge:   int(ttl.Seconds()),
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	return nil
}

// session returns the principal of the request's session cookie, if the
// session exists and was started for this box and this port.
func (h *handler) session(ctx context.Context, r *http.Request, boxID string, port int) (*core.Principal, error) {
	unauthenticated := core.Unauthenticated("an access token, a ticket or a session is required")

	if h.sessions == nil {
		return nil, unauthenticated
	}

	c, err := r.Cookie(CookieName)
	if err != nil || c.Value == "" {
		return nil, unauthenticated
	}

	raw, err := h.sessions.PeekOnce(ctx, sessionKey(c.Value))
	if err != nil {
		if core.IsCode(err, core.CodeNotFound) {
			return nil, unauthenticated
		}

		return nil, err //nolint:wrapcheck // the store is unreachable: fail closed
	}

	var s session

	err = json.Unmarshal(raw, &s)
	if err != nil || s.Principal == nil || s.BoxID != boxID || s.Port != port {
		return nil, unauthenticated
	}

	if s.Principal.Expired(h.now()) {
		return nil, unauthenticated
	}

	return s.Principal, nil
}

// sameOrigin decides whether a cookie-authenticated request may proceed. A
// page of another box (the same site, another origin) or of another site
// must not be able to act on this one with the user's session.
func (h *handler) sameOrigin(r *http.Request) bool {
	safe := r.Method == http.MethodGet || r.Method == http.MethodHead

	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "same-site", "cross-site":
		// Following a link or typing the address is fine; being fetched or
		// posted to by another origin is not. Being framed is fine only
		// where the operator named who may embed a port: the response then
		// tells the browser which pages those are (frame).
		if !safe || r.Header.Get("Sec-Fetch-Mode") != "navigate" || isUpgrade(r) {
			return false
		}

		switch r.Header.Get("Sec-Fetch-Dest") {
		case "document":
			return true
		case "iframe":
			return h.frameAncestors != ""
		}

		return false
	}

	// A client without fetch metadata: fall back to Origin, which browsers
	// send on every cross-origin request that is not a plain navigation.
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}

	u, err := url.Parse(origin)

	return err == nil && strings.EqualFold(u.Host, r.Host)
}

// frame states, on a response, which origins may embed it. It does nothing
// unless WithFrameAncestors named some. The policy is added, not set: with
// the application's own policies a browser enforces all of them.
func (h *handler) frame(header http.Header) {
	if h.frameAncestors == "" {
		return
	}

	header.Del("X-Frame-Options")
	header.Add("Content-Security-Policy", h.frameAncestors)
}

func isUpgrade(r *http.Request) bool {
	return r.Header.Get("Upgrade") != ""
}

// stripCredentials removes from the outbound request what authenticated the
// caller to agentbox: the Authorization header, the session cookie and the
// ticket. Other cookies belong to the application.
func stripCredentials(out *http.Request) {
	out.Header.Del("Authorization")
	out.Header.Del("Proxy-Authorization")

	var kept []string

	for _, line := range out.Header.Values("Cookie") {
		for part := range strings.SplitSeq(line, ";") {
			part = strings.TrimSpace(part)

			name, _, _ := strings.Cut(part, "=")
			if part == "" || strings.EqualFold(strings.TrimSpace(name), CookieName) {
				continue
			}

			kept = append(kept, part)
		}
	}

	out.Header.Del("Cookie")

	if len(kept) > 0 {
		out.Header.Set("Cookie", strings.Join(kept, "; "))
	}

	q := out.URL.Query()
	if q.Has(TicketParam) {
		q.Del(TicketParam)
		out.URL.RawQuery = q.Encode()
	}
}

// isolate adjusts the headers of an application's response. It adds only
// what cannot break an application: no MIME sniffing, and no Referer, so
// that the address of a box does not travel to other sites. It drops
// cookies that would reach beyond this host.
func isolate(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")

	lines := h.Values("Set-Cookie")
	if len(lines) == 0 {
		return
	}

	h.Del("Set-Cookie")

	for _, line := range lines {
		c, err := http.ParseSetCookie(line)
		if err != nil || c.Domain != "" || strings.EqualFold(c.Name, CookieName) {
			continue
		}

		h.Add("Set-Cookie", line)
	}
}

// deny answers with the status of a core error and its caller-safe message.
func deny(w http.ResponseWriter, err error) {
	e := core.AsError(err)

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")

	if e.Code == core.CodeUnauthenticated {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}

	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(e.RetryAfter.Seconds()+0.5)))
	}

	http.Error(w, e.Message, e.HTTPStatus())
}

// redact is the text of an upstream error without the address it names: a
// *url.Error carries the full URL, query included.
func redact(err error) string {
	if err == nil {
		return ""
	}

	var uerr *url.Error
	if errors.As(err, &uerr) {
		return uerr.Op + ": " + uerr.Err.Error()
	}

	return err.Error()
}

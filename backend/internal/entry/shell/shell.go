// Package shell is the WebSocket entrance to the interactive shell of a box:
// GET /v1/boxes/{box_id}/shell (docs/architecture.zh.md §6.1, §7.1, §8.1).
//
// # Authentication
//
// The handler accepts one of two credentials and never reads identity from
// anything else:
//
//   - A verified principal already in the request context. The integrator
//     wraps the handler with the identity middleware in "optional" mode, so a
//     client that sent "Authorization: Bearer <access token>" arrives with
//     its principal.
//   - Otherwise a one-time ticket in the query (?ticket=...), for clients
//     that cannot set a header on a WebSocket handshake (browsers). The
//     ticket is redeemed through TicketRedeemer and stands for the principal
//     it was issued to.
//
// Either way the shell is opened through box.API.Shell, which authorizes the
// principal again (ownership, scope, policy) on every connection.
//
// # Protocol
//
// Binary frames carry terminal bytes in both directions. A text frame is a
// control message; the only one is {"type":"resize","cols":N,"rows":N}. The
// initial size may be given as ?cols=N&rows=N. The connection is closed with
// status 1000 when the shell exits and 1008 when its maximum lifetime is
// reached.
//
// The ticket travels in the query string, so the handler never logs a URL
// and the integrator's access log must drop the query of this path.
package shell

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

const (
	// PurposeShell is the purpose a shell ticket is issued for. It equals
	// box.TicketShell.
	PurposeShell = "shell"
	// TicketParam is the query parameter that carries a ticket.
	TicketParam = "ticket"

	defaultMaxLifetime = time.Hour
	readLimit          = 1 << 20
	outputChunk        = 32 * 1024
)

// TicketRedeemer consumes a one-time ticket. It returns the principal the
// ticket was issued to, only if the ticket was issued for purpose, for the
// box boxID and (for a port ticket) for port; a ticket that is unknown,
// used, expired or bound to anything else is an Unauthenticated error,
// without saying which. Of any number of concurrent redemptions exactly one
// succeeds.
//
// The integrator adapts box.RedeemTicket:
//
//	type redeemer struct{ store core.Store }
//
//	func (r redeemer) Redeem(ctx context.Context, ticket, purpose, boxID string, port int) (*core.Principal, error) {
//		b, err := box.RedeemTicket(ctx, r.store, ticket, purpose)
//		if err != nil {
//			return nil, err
//		}
//		if b.BoxID != boxID || b.Port != port {
//			return nil, core.Unauthenticated("invalid or expired ticket")
//		}
//		return b.Principal(), nil
//	}
type TicketRedeemer interface {
	Redeem(ctx context.Context, ticket, purpose, boxID string, port int) (*core.Principal, error)
}

// Option configures the handler.
type Option func(*handler)

// WithAllowedOrigins lists the web origins, besides the handler's own host,
// whose pages may open a shell: host patterns as in path.Match, for example
// "console.example.com" or "*.example.com". A handshake without an Origin
// header (not a browser) is always let through to authentication.
func WithAllowedOrigins(hosts ...string) Option {
	return func(h *handler) { h.origins = append(h.origins, hosts...) }
}

// WithMaxLifetime sets the longest one connection may last. Default one
// hour. A connection is not cut when the access token it was opened with
// expires; it ends at this limit, when the shell exits, or when the box
// stops.
func WithMaxLifetime(d time.Duration) Option {
	return func(h *handler) {
		if d > 0 {
			h.maxLifetime = d
		}
	}
}

// WithLogger sets the logger. Nothing logged contains a URL or a ticket.
func WithLogger(l *slog.Logger) Option {
	return func(h *handler) {
		if l != nil {
			h.log = l
		}
	}
}

type handler struct {
	api         box.API
	redeem      TicketRedeemer
	origins     []string
	maxLifetime time.Duration
	log         *slog.Logger
}

// NewHandler returns the handler of GET /v1/boxes/{box_id}/shell. Mount it
// on that path, behind the identity middleware in optional mode. redeem may
// be nil, which turns tickets off.
func NewHandler(api box.API, redeem TicketRedeemer, opts ...Option) http.Handler {
	h := &handler{api: api, redeem: redeem, maxLifetime: defaultMaxLifetime, log: slog.Default()}

	for _, opt := range opts {
		opt(h)
	}

	return h
}

var (
	pathPattern = regexp.MustCompile(`^/v1/boxes/([^/]+)/shell$`)
	boxIDFormat = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	m := pathPattern.FindStringSubmatch(r.URL.Path)
	if m == nil || !boxIDFormat.MatchString(m[1]) {
		fail(w, core.NotFound("box"))

		return
	}

	boxID := m[1]

	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)

		return
	}

	// Before anything else: a page of another origin must not be able to
	// spend a ticket or ride on a browser's credentials.
	if !h.originAllowed(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)

		return
	}

	ctx := r.Context()

	if _, ok := core.PrincipalFrom(ctx); !ok {
		ticket := r.URL.Query().Get(TicketParam)
		if ticket == "" || h.redeem == nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			fail(w, core.Unauthenticated("an access token or a ticket is required"))

			return
		}

		p, err := h.redeem.Redeem(ctx, ticket, PurposeShell, boxID, 0)
		if err != nil || p == nil {
			if err == nil {
				err = core.Unauthenticated("invalid or expired ticket")
			}

			fail(w, err)

			return
		}

		ctx = core.WithPrincipal(ctx, p)
	}

	q := r.URL.Query()
	size := box.TermSize{Cols: dimension(q.Get("cols")), Rows: dimension(q.Get("rows"))}

	// Open the shell before upgrading, so that a refusal is an HTTP status.
	// The shell outlives the handshake's deadline but not the request.
	sh, err := h.api.Shell(ctx, boxID, size)
	if err != nil {
		fail(w, err)

		return
	}

	defer func() { _ = sh.Close() }()

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: h.origins})
	if err != nil {
		return // Accept has answered
	}

	defer func() { _ = conn.CloseNow() }()

	conn.SetReadLimit(readLimit)

	reason := h.pump(ctx, conn, sh)

	h.log.DebugContext(ctx, "shell: connection ended", "box_id", boxID, "reason", reason)
}

// pump copies bytes both ways until the shell exits, the client leaves, the
// request is cancelled or the maximum lifetime passes. It returns why.
func (h *handler) pump(ctx context.Context, conn *websocket.Conn, sh box.ShellConn) string {
	// Reads and writes use their own context: cancelling the context of a
	// WebSocket read tears the connection down without a close frame.
	ioCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()

	type ending struct {
		status websocket.StatusCode
		reason string
		gone   bool // the client is no longer there to be told
	}

	ended := make(chan ending, 2)

	var wg sync.WaitGroup

	// Shell to client.
	wg.Go(func() {
		buf := make([]byte, outputChunk)

		for {
			n, rerr := sh.Read(buf)
			if n > 0 {
				werr := conn.Write(ioCtx, websocket.MessageBinary, buf[:n])
				if werr != nil {
					ended <- ending{websocket.StatusGoingAway, "client gone", true}

					return
				}
			}

			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					ended <- ending{websocket.StatusNormalClosure, "the shell exited", false}
				} else {
					ended <- ending{websocket.StatusInternalError, "the shell connection ended", false}
				}

				return
			}
		}
	})

	// Client to shell.
	wg.Go(func() {
		for {
			typ, data, rerr := conn.Read(ioCtx)
			if rerr != nil {
				ended <- ending{websocket.StatusGoingAway, "client gone", true}

				return
			}

			if typ == websocket.MessageBinary {
				_, werr := sh.Write(data)
				if werr != nil {
					ended <- ending{websocket.StatusInternalError, "the shell connection ended", false}

					return
				}

				continue
			}

			var c struct {
				Type string `json:"type"`
				Cols int    `json:"cols"`
				Rows int    `json:"rows"`
			}

			if json.Unmarshal(data, &c) == nil && c.Type == "resize" {
				_ = sh.Resize(box.TermSize{Cols: clamp(c.Cols), Rows: clamp(c.Rows)})
			}
		}
	})

	lifetime := time.NewTimer(h.maxLifetime)
	defer lifetime.Stop()

	var end ending

	select {
	case end = <-ended:
	case <-lifetime.C:
		end = ending{websocket.StatusPolicyViolation, "maximum connection lifetime reached", false}
	case <-ctx.Done():
		end = ending{websocket.StatusGoingAway, "request cancelled", false}
	}

	// Closing both ends unblocks the two copies.
	_ = sh.Close()

	if end.gone {
		_ = conn.CloseNow()
	} else {
		_ = conn.Close(end.status, end.reason)
	}

	cancel()
	wg.Wait()

	return end.reason
}

// matchHost matches a host against a pattern, case insensitively.
func matchHost(pattern, host string) (bool, error) {
	return path.Match(strings.ToLower(pattern), strings.ToLower(host)) //nolint:wrapcheck // a bad pattern never matches
}

// originAllowed checks the Origin of a browser handshake: the handler's own
// host or one of the configured patterns.
func (h *handler) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}

	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}

	if strings.EqualFold(u.Host, r.Host) {
		return true
	}

	for _, pattern := range h.origins {
		if ok, _ := matchHost(pattern, u.Host); ok {
			return true
		}
	}

	return false
}

func dimension(s string) int {
	n, _ := strconv.Atoi(s)

	return clamp(n)
}

// clamp keeps a terminal dimension sane; 0 means the backend's default.
func clamp(n int) int {
	if n < 0 || n > 1000 {
		return 0
	}

	return n
}

// fail answers with the status of a core error and its caller-safe message.
func fail(w http.ResponseWriter, err error) {
	e := core.AsError(err)

	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(e.RetryAfter.Seconds()+0.5)))
	}

	http.Error(w, e.Message, e.HTTPStatus())
}

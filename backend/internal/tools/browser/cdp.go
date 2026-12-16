package browser

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/core"
)

// Direction of a CDP message through the proxy.
type Direction int

const (
	// ClientToBrowser is a command from the CDP client.
	ClientToBrowser Direction = iota
	// BrowserToClient is a result or an event from the browser.
	BrowserToClient
)

// FrameFilter is the seam for filtering CDP traffic (for example refusing
// Network.getAllCookies). None is installed by default: every message is
// forwarded unchanged.
type FrameFilter interface {
	// Filter is called with each complete message before it is forwarded.
	// It returns the bytes to forward; forward false drops the message, an
	// error closes the connection. p is the principal the connection was
	// authorized for.
	Filter(ctx context.Context, p *core.Principal, dir Direction, text bool, data []byte) (out []byte, forward bool, err error)
}

// dialTimeout bounds the upgrade to the AWS automation stream.
const dialTimeout = 20 * time.Second

// closeGrace is how long a peer gets to answer a close frame.
const closeGrace = 2 * time.Second

// touchInterval is how often traffic on a connection resets the idle clock.
const touchInterval = 30 * time.Second

// proxyConn is one CDP connection through the proxy. end is called by
// whichever side decides first that the connection is over.
type proxyConn struct {
	once   sync.Once
	done   chan struct{}
	reason string
	code   websocket.StatusCode
	// active is set by traffic and cleared when the idle clock is reset.
	active atomic.Bool
}

func (pc *proxyConn) end(reason string, code websocket.StatusCode) {
	pc.once.Do(func() {
		pc.reason, pc.code = reason, code
		close(pc.done)
	})
}

// CDPHandler serves GET /v1/browsers/{browser_id}/cdp: the WebSocket proxy
// to the automation stream of a browser (docs/architecture.zh.md §6.2).
//
// The integrator wraps it with the token middleware in optional mode. When
// the upgrade carries a valid access token the principal is in the request
// context; otherwise the handler redeems the one-time ticket in the query
// string. Either way the owner, the scope and browser:automate are checked
// again for that principal, here, on every connection.
//
// Access logs and traces of this route must not record the query string: it
// may hold a ticket. This handler logs nothing itself.
func (s *Service) CDPHandler() http.Handler {
	return http.HandlerFunc(s.serveCDP)
}

func (s *Service) serveCDP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, &core.Error{Code: core.CodeInvalid, Message: "use GET with a WebSocket upgrade"})

		return
	}

	id, ok := browserIDFromPath(r)
	if !ok {
		writeError(w, core.NotFound("browser"))

		return
	}

	// A web page of another origin must not be able to open the proxy with
	// a ticket it got hold of. Native CDP clients send no Origin.
	if !s.originAllowed(r) {
		writeError(w, core.Forbidden())

		return
	}

	ctx := r.Context()
	via := "token"

	p, ok := core.PrincipalFrom(ctx)
	if !ok {
		secret := r.URL.Query().Get("ticket")
		if secret == "" {
			writeError(w, core.Unauthenticated("an access token or a ticket is required"))

			return
		}

		var err error

		p, err = s.redeemTicket(ctx, id, secret)
		if err != nil {
			writeError(w, err)

			return
		}

		via = "ticket"
	}

	// Counted from here, under the lock Close closes under: a connection is
	// either refused because the process is shutting down, or Close waits
	// for it and for its lease to go.
	if !s.beginServing() {
		writeError(w, core.Unavailable("the server is shutting down; reconnect", time.Second, nil))

		return
	}

	defer func() {
		s.mu.Lock()
		s.serving--
		s.mu.Unlock()
	}()

	rec, holder, err := s.admit(ctx, p, id)
	if err != nil {
		writeError(w, err)

		return
	}

	release := func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		_ = s.store.ReleaseLease(rctx, leaseKey(rec.ID), holder)
	}

	// Control came back from a person who left: the stream is still paused
	// at AWS, and this connection's own session resumes it.
	if rec.Meta[metaResume] != "" {
		resumed, rerr := s.resumeAutomation(ctx, p, rec)
		if rerr != nil {
			release()
			writeError(w, rerr)

			return
		}

		rec = resumed
	}

	upstream, err := s.dialAutomation(ctx, p, rec)
	if err != nil {
		release()
		s.audit(ctx, p, core.ActionBrowserAutomate, rec, core.OutcomeError, "cdp_upstream_failed")

		// AWS may have ended the session behind the record.
		if core.IsCode(err, core.CodeUnavailable) && s.sessionGone(ctx, p, rec) {
			err = core.Unsupported("the browser has ended")
		}
		writeError(w, err)

		return
	}

	// The origin was checked above against the configured list, which is
	// stricter than the library's same-host rule behind a gateway.
	client, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		_ = upstream.CloseNow()

		release()

		return
	}

	s.proxy(ctx, p, rec, holder, via, client, upstream)
	release()
}

// admit decides whether p may open a CDP connection to its browser now, and
// takes the browser's connection lease. AWS allows one automation stream per
// session (a second upgrade is answered 429 and the first stays connected;
// measured 2026-12-16, architecture §12 item 7), so all replicas share one
// lease per browser; each connection is its own holder, so two upgrades on
// one replica exclude each other too.
func (s *Service) admit(ctx context.Context, p *core.Principal, id string) (*core.Record, string, error) {
	rec, err := s.record(ctx, p, id, core.ScopeBrowserCDP)
	if err != nil {
		return nil, "", err
	}

	err = s.authz.Check(ctx, p, core.ActionBrowserAutomate, core.Environment(rec.Environment, rec.ID))
	if err != nil {
		return nil, "", err
	}

	err = s.requireAutomatable(rec)
	if err != nil {
		return nil, "", err
	}

	revoked, err := s.store.Revoked(ctx, revocationKey(rec))
	if err != nil {
		return nil, "", err
	}

	if revoked || rec.Downstream[dsSessionID] == "" {
		return nil, "", core.Unsupported("the browser does not accept automation right now")
	}

	holder := core.NewID()

	got, err := s.store.AcquireLease(ctx, leaseKey(rec.ID), holder, s.leaseTTL)
	if err != nil {
		return nil, "", err
	}

	if !got {
		return nil, "", core.Conflict("another CDP client is connected to this browser")
	}

	return rec, holder, nil
}

// dialAutomation opens the AWS automation stream of the browser with SigV4
// headers signed by the tagged session of p.
func (s *Service) dialAutomation(ctx context.Context, p *core.Principal, rec *core.Record) (*websocket.Conn, error) {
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

	wsURL, headers, err := signAutomation(ctx, creds, s.aws.Region(),
		s.streamURL(rec.Downstream[dsBrowser], rec.Downstream[dsSessionID], "automation"), s.now())
	if err != nil {
		return nil, core.Internal(err)
	}

	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()

	conn, resp, err := websocket.Dial(dctx, wsURL, &websocket.DialOptions{HTTPHeader: headers, HTTPClient: s.dialer})
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}

		// The cause is kept for the server side only, and without the
		// library's text: that could repeat the AWS address.
		return nil, core.Unavailable("the browser's automation stream could not be reached; retry",
			2*time.Second, fmt.Errorf("automation stream upgrade failed (http status %d)", status))
	}

	return conn, nil
}

// proxy pumps messages both ways until one side closes, the lease is lost,
// the browser or the principal is revoked, or the connection reaches its
// maximum age. The connection is deliberately not tied to the expiry of the
// access token that opened it (§6.2, step 4): what bounds it is the lease,
// revocation and the maximum age.
func (s *Service) proxy(
	ctx context.Context, p *core.Principal, rec *core.Record, holder, via string, client, upstream *websocket.Conn,
) {
	pc := &proxyConn{done: make(chan struct{})}

	client.SetReadLimit(s.messageLimit)
	upstream.SetReadLimit(s.messageLimit)

	s.register(rec.ID, pc)
	defer s.unregister(rec.ID, pc)

	s.touch(ctx, rec)
	s.auditor.Record(ctx, core.AuditEvent{
		Time:           s.now(),
		RequestID:      core.RequestID(ctx),
		Principal:      p,
		Action:         core.ActionBrowserAutomate,
		Resource:       core.Environment(rec.Environment, rec.ID),
		Outcome:        core.OutcomeOK,
		Reason:         "cdp_connected_" + via,
		AWSTarget:      s.cfg.AWS.DataPlaneRoleARN,
		SourceIdentity: s.aws.SourceIdentity(p),
	})

	maxAge := time.NewTimer(s.maxConnectionAge(rec))
	defer maxAge.Stop()

	// The pumps run on their own context, cancelled only after the close
	// frames were sent, so that a peer sees why the connection ended.
	pumpCtx, stopPumps := context.WithCancel(context.WithoutCancel(ctx))

	var wg sync.WaitGroup

	wg.Go(func() { s.pump(pumpCtx, pc, p, ClientToBrowser, client, upstream) })
	wg.Go(func() { s.pump(pumpCtx, pc, p, BrowserToClient, upstream, client) })
	wg.Go(func() { s.watch(pumpCtx, pc, p, rec, holder) })

	select {
	case <-pc.done:
	case <-maxAge.C:
		pc.end("max_age", websocket.StatusGoingAway)
	case <-ctx.Done():
		pc.end("server_closing", websocket.StatusGoingAway)
	case <-s.closing:
		pc.end("server_closing", websocket.StatusGoingAway)
	}

	var closing sync.WaitGroup

	closing.Go(func() { _ = client.Close(pc.code, closeText(pc.reason)) })
	closing.Go(func() { _ = upstream.Close(websocket.StatusNormalClosure, "") })

	// Close sends the close frame and then waits for the peer's. A peer that
	// does not answer is not waited for: cancelling the pumps tears the
	// connection down.
	closed := make(chan struct{})

	go func() {
		closing.Wait()
		close(closed)
	}()

	grace := time.NewTimer(closeGrace)
	defer grace.Stop()

	select {
	case <-closed:
	case <-grace.C:
	}

	stopPumps()
	wg.Wait()
	<-closed

	_ = client.CloseNow()
	_ = upstream.CloseNow()

	s.audit(context.WithoutCancel(ctx), p, core.ActionBrowserAutomate, rec, core.OutcomeOK, "cdp_disconnected_"+pc.reason)
}

// maxConnectionAge is the environment's max_connection, and never longer
// than what is left of the browser session.
func (s *Service) maxConnectionAge(rec *core.Record) time.Duration {
	age := rec.ExpiresAt.Sub(s.now())

	if env, ok := s.environment(rec.Environment); ok && env.Browser.MaxConnection.D() > 0 {
		age = min(age, env.Browser.MaxConnection.D())
	}

	return max(age, 0)
}

// pump forwards messages from src to dst one at a time. A message is read
// whole (bounded by the message limit) and the next one is not read until it
// has been written, so a slow receiver slows the sender instead of growing a
// queue; a receiver that does not take a message within the write timeout
// ends the connection.
func (s *Service) pump(ctx context.Context, pc *proxyConn, p *core.Principal, dir Direction, src, dst *websocket.Conn) {
	from, to := "client", "upstream"
	if dir == BrowserToClient {
		from, to = to, from
	}

	for {
		typ, data, err := src.Read(ctx)
		if err != nil {
			switch {
			case errors.Is(err, websocket.ErrMessageTooBig):
				pc.end("message_too_big", websocket.StatusMessageTooBig)
			case from == "client":
				pc.end("client_closed", websocket.StatusNormalClosure)
			default:
				pc.end("upstream_closed", websocket.StatusGoingAway)
			}

			return
		}

		// Only what the client sends is activity. A page keeps producing
		// events for as long as it is open, and those must not keep a
		// browser alive that nobody drives any more.
		if dir == ClientToBrowser {
			pc.active.Store(true)
		}

		if s.filter != nil {
			out, forward, ferr := s.filter.Filter(ctx, p, dir, typ == websocket.MessageText, data)
			if ferr != nil {
				pc.end("filtered", websocket.StatusPolicyViolation)

				return
			}

			if !forward {
				continue
			}

			data = out
		}

		wctx, cancel := context.WithTimeout(ctx, s.writeTimeout)
		err = dst.Write(wctx, typ, data)
		timedOut := wctx.Err() != nil && ctx.Err() == nil

		cancel()

		if err != nil {
			switch {
			case timedOut:
				pc.end(to+"_too_slow", websocket.StatusPolicyViolation)
			case to == "client":
				pc.end("client_closed", websocket.StatusNormalClosure)
			default:
				pc.end("upstream_closed", websocket.StatusGoingAway)
			}

			return
		}
	}
}

// watch keeps the lease and checks the revocation list. The lease is renewed
// every third of its lifetime; when a renewal says the lease is gone, the
// connection closes at once. When the store cannot be reached the connection
// survives only as long as its last renewal still covers it, then closes:
// without the store, neither the lease nor a revocation can be seen.
func (s *Service) watch(ctx context.Context, pc *proxyConn, p *core.Principal, rec *core.Record, holder string) {
	renewEvery := s.leaseTTL / 3
	interval := min(s.watchInterval, renewEvery)
	grace := s.leaseTTL - renewEvery

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	lastRenew, lastOK, lastTouch := time.Now(), time.Now(), time.Now()
	revKey := revocationKey(rec)

	for {
		// The first check runs at once: a stop or a takeover may have
		// happened between admission and here.
		healthy := true

		revoked, err := s.store.Revoked(ctx, revKey)
		if err != nil {
			healthy = false
		} else if revoked {
			pc.end("revoked", websocket.StatusPolicyViolation)

			return
		}

		revoked, err = s.revoked(ctx, p)
		if err != nil {
			healthy = false
		} else if revoked {
			pc.end("principal_revoked", websocket.StatusPolicyViolation)

			return
		}

		if time.Since(lastRenew) >= renewEvery {
			held, rerr := s.store.RenewLease(ctx, leaseKey(rec.ID), holder, s.leaseTTL)

			switch {
			case rerr != nil:
				healthy = false
			case !held:
				pc.end("lease_lost", websocket.StatusPolicyViolation)

				return
			default:
				lastRenew = time.Now()
			}
		}

		if healthy {
			lastOK = time.Now()
		} else if time.Since(lastOK) >= grace || time.Since(lastRenew) >= grace {
			pc.end("store_unavailable", websocket.StatusTryAgainLater)

			return
		}

		if time.Since(lastTouch) >= s.touchEvery && pc.active.Swap(false) {
			s.touch(ctx, rec)

			lastTouch = time.Now()
		}

		select {
		case <-pc.done:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// dropConnections ends the CDP connections of a browser on every replica:
// it puts the browser's current connection epoch on the revocation list,
// which each connection checks, and closes the ones on this replica now.
func (s *Service) dropConnections(ctx context.Context, rec *core.Record, reason string) error {
	ttl := max(rec.ExpiresAt.Sub(s.now()), 0) + time.Minute

	err := s.store.Revoke(context.WithoutCancel(ctx), revocationKey(rec), ttl)

	s.mu.Lock()
	conns := make([]*proxyConn, 0, len(s.conns[rec.ID]))

	for pc := range s.conns[rec.ID] {
		conns = append(conns, pc)
	}
	s.mu.Unlock()

	for _, pc := range conns {
		pc.end(reason, websocket.StatusPolicyViolation)
	}

	return err
}

// Close ends the CDP connections of this replica when the process shuts
// down: each client gets a close frame ("going away") and the lease of its
// browser is released, so that the client can reconnect through another
// replica at once instead of waiting for the lease to expire. Browsers are
// not stopped: they belong to their owners, not to this replica. It returns
// when the connections have ended or ctx is done.
func (s *Service) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		close(s.closing)
		s.mu.Unlock()
	})

	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()

	for {
		s.mu.Lock()
		serving := s.serving
		s.mu.Unlock()

		if serving == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// beginServing counts a CDP upgrade that is being served, unless the process
// is shutting down.
func (s *Service) beginServing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	select {
	case <-s.closing:
		return false
	default:
	}

	s.serving++

	return true
}

func (s *Service) register(id string, pc *proxyConn) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.conns[id] == nil {
		s.conns[id] = map[*proxyConn]struct{}{}
	}

	s.conns[id][pc] = struct{}{}
}

func (s *Service) unregister(id string, pc *proxyConn) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.conns[id], pc)

	if len(s.conns[id]) == 0 {
		delete(s.conns, id)
	}
}

// originAllowed applies the Origin check of the proxy.
func (s *Service) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}

	for _, allowed := range s.origins {
		if strings.EqualFold(origin, strings.TrimRight(allowed, "/")) {
			return true
		}
	}

	return false
}

// browserIDFromPath returns the {browser_id} of /v1/browsers/{browser_id}/cdp,
// whether or not the route was registered with a pattern.
func browserIDFromPath(r *http.Request) (string, bool) {
	id := r.PathValue("browser_id")
	if id == "" {
		rest, ok := strings.CutPrefix(r.URL.Path, "/v1/browsers/")
		if !ok {
			return "", false
		}

		id, ok = strings.CutSuffix(rest, "/cdp")
		if !ok {
			return "", false
		}
	}

	return id, validID(id)
}

// closeText is the close reason a CDP client sees.
func closeText(reason string) string {
	switch reason {
	case "human_control":
		return "a person took control of the browser"
	case "stopped":
		return "the browser was stopped"
	case "revoked", "principal_revoked":
		return "access was revoked"
	case "lease_lost":
		return "the connection lease was lost"
	case "max_age":
		return "the connection reached its maximum age"
	case "message_too_big":
		return "message too big"
	}

	return ""
}

// writeError answers a refused upgrade. The body is the fixed public message
// of the error; it never contains a ticket, an address or a cause.
func writeError(w http.ResponseWriter, err error) {
	e := core.AsError(err)

	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")

	if e.Code == core.CodeUnauthenticated {
		h.Set("WWW-Authenticate", "Bearer")
	}

	if e.RetryAfter > 0 {
		h.Set("Retry-After", fmt.Sprintf("%d", int(e.RetryAfter.Seconds()+0.999)))
	}

	status := e.HTTPStatus()
	if w.Header().Get("Allow") != "" {
		status = http.StatusMethodNotAllowed
	}

	w.WriteHeader(status)
	_, _ = w.Write([]byte(e.Message + "\n"))
}

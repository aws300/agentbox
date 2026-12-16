package toolset

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

// forwardedRequestHeaders are the only request headers a gateway receives
// from the caller: the MCP streamable HTTP transport headers. Authorization,
// Cookie, X-Amzn-*, X-Forwarded-* and everything else stay behind, so the
// caller can neither present its own credential to the gateway nor set a
// header the gateway gives a meaning to (the policy session id among them).
var forwardedRequestHeaders = []string{
	"Content-Type",
	"Accept",
	"Mcp-Protocol-Version",
	"Mcp-Session-Id",
	"Last-Event-Id",
}

// returnedResponseHeaders are the only gateway response headers passed back.
// WWW-Authenticate, Location, Set-Cookie and the X-Amzn-* headers are not.
var returnedResponseHeaders = []string{
	"Content-Type",
	"Mcp-Session-Id",
}

// passedStatuses are the client-error statuses an MCP client must see as
// they are to react correctly (404 for an expired MCP session, 400 for a
// malformed request).
var passedStatuses = map[int]bool{
	http.StatusBadRequest:            true,
	http.StatusNotFound:              true,
	http.StatusNotAcceptable:         true,
	http.StatusConflict:              true,
	http.StatusRequestEntityTooLarge: true,
	http.StatusUnsupportedMediaType:  true,
	http.StatusUnprocessableEntity:   true,
}

const (
	maxErrorBody = 64 << 10
	maxRefLength = 160

	// JSON-RPC error codes used in the bodies agentbox writes itself.
	rpcParseError  = -32700
	rpcServerError = -32000

	// rpcPolicySessionEnded is the gateway's JSON-RPC error for a call in a
	// policy session it has ended (see sessionEnded).
	rpcPolicySessionEnded = -32005
	sessionEndedPeek      = 1 << 10
)

// Handler serves POST /mcp/toolsets/{name}: the MCP streamable HTTP transport
// of one toolset. Mount it on that pattern (or on the "/mcp/toolsets/"
// subtree) behind the token middleware; it expects the verified principal in
// the request context.
//
// It is a stateless proxy. POST carries every MCP request and its answer,
// as JSON or as an event stream, which is all a client needs to list and call
// tools. GET (a standing stream for server-initiated messages) and DELETE
// (ending an MCP session) are answered 405, which the transport defines as
// "not offered": agentbox holds no stream open on a caller's behalf, and an
// MCP session of the gateway ends by its own timeout.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(PathPrefix+"{name}", s.serve)

	return mux
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, rpcServerError, "method not allowed", 0)

		return
	}

	ctx := r.Context()

	p, err := core.MustPrincipal(ctx)
	if err != nil {
		writeCoreError(w, err)

		return
	}

	t, ok := s.targets[r.PathValue("name")]
	if !ok {
		writeCoreError(w, core.NotFound("toolset"))

		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxRequest))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, rpcServerError, "request body too large", 0)

			return
		}

		writeError(w, http.StatusBadRequest, rpcParseError, "request body could not be read", 0)

		return
	}

	ref, ok := describe(body)
	if !ok {
		writeError(w, http.StatusBadRequest, rpcParseError, "request body is not a JSON-RPC message", 0)

		return
	}

	// Every call is decided, whatever a list showed before.
	err = s.authz.Check(ctx, p, core.ActionToolsetCall, resource(t.name, ref))
	if err != nil {
		writeCoreError(w, err)

		return
	}

	s.forward(ctx, w, r, p, t, ref, body)
}

// forward sends the request to the gateway and relays the answer.
func (s *Service) forward(
	ctx context.Context, w http.ResponseWriter, r *http.Request, p *core.Principal, t *target, ref string, body []byte,
) {
	var sessionID string

	if t.policySession {
		id, err := s.policySessionID(ctx, p, t)
		if err != nil {
			s.audit(ctx, p, t, ref, core.OutcomeError, "policy_session", "")
			writeCoreError(w, err)

			return
		}

		sessionID = id
	}

	token, _, err := s.relay.Token(ctx, p, core.Hop{
		Audience:   t.audience,
		Scopes:     []string{string(core.ActionToolsetCall)},
		Attributes: t.attributes,
	})
	if err != nil {
		s.audit(ctx, p, t, ref, core.OutcomeError, "relay_token", "")
		writeCoreError(w, err)

		return
	}

	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	resp, answer, head, err := s.send(ctx, r, t, token, sessionID, body)
	if err == nil && sessionEnded(head) {
		// The gateway has ended the policy session (its policies changed after
		// the session started) and refuses every call that names it. Nothing
		// was executed, so the call is sent again, once, in a new session.
		_ = resp.Body.Close()

		s.log.InfoContext(ctx, "toolset: the gateway ended the policy session; starting a new one", "toolset", t.name)

		sessionID, err = s.renewPolicySession(ctx, p, t, sessionID)
		if err != nil {
			s.audit(ctx, p, t, ref, core.OutcomeError, "policy_session", "")
			writeCoreError(w, err)

			return
		}

		resp, answer, _, err = s.send(ctx, r, t, token, sessionID, body)
	}

	if err != nil {
		reason := "unreachable"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			reason = "timeout"
		}

		// A *url.Error carries the address in its text; keep only its cause.
		s.log.WarnContext(ctx, "toolset: the gateway call failed", "toolset", t.name, "reason", reason, "error", withoutURL(err))
		s.audit(ctx, p, t, ref, core.OutcomeError, reason, "")
		writeError(w, http.StatusBadGateway, rpcServerError, "the toolset is unavailable", 0)

		return
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		s.upstreamError(ctx, w, p, t, ref, resp)

		return
	}

	for _, name := range returnedResponseHeaders {
		if v := resp.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}

	// A proxy in front of agentbox must not buffer or store the stream.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)

	reason := s.relayBody(w, answer)

	outcome := core.OutcomeOK
	if reason != "" {
		outcome = core.OutcomeError

		s.log.WarnContext(ctx, "toolset: the response was cut short", "toolset", t.name, "reason", reason)
	}

	s.audit(ctx, p, t, ref, outcome, reason, gatewayRequestID(resp))
}

// send posts body to the gateway. On success it returns the response, a
// reader of its body, and, for a JSON answer to a call in a policy session,
// the start of that body, which the reader replays.
func (s *Service) send(
	ctx context.Context, r *http.Request, t *target, token, sessionID string, body []byte,
) (*http.Response, io.Reader, []byte, error) {
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url.String(), bytes.NewReader(body))
	if err != nil {
		return nil, nil, nil, errors.New("toolset: building the gateway request failed")
	}

	for _, name := range forwardedRequestHeaders {
		if v := r.Header.Get(name); v != "" {
			out.Header.Set(name, v)
		}
	}

	if out.Header.Get("Content-Type") == "" {
		out.Header.Set("Content-Type", "application/json")
	}

	if out.Header.Get("Accept") == "" {
		out.Header.Set("Accept", "application/json, text/event-stream")
	}

	out.Header.Set("Authorization", "Bearer "+token)

	if sessionID != "" {
		out.Header.Set(PolicySessionHeader, sessionID)
	}

	resp, err := s.client.Do(out)
	if err != nil {
		return nil, nil, nil, err
	}

	if sessionID == "" || resp.StatusCode != http.StatusOK ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return resp, resp.Body, nil, nil
	}

	// Enough to hold a JSON-RPC error; a longer answer is not one.
	head := make([]byte, sessionEndedPeek)

	n, _ := io.ReadFull(resp.Body, head)
	head = head[:n]

	return resp, io.MultiReader(bytes.NewReader(head), resp.Body), head, nil
}

// sessionEnded reports whether head, the start of a gateway answer, is the
// refusal of a call whose policy session is over. Measured on 2026-12-16:
// after a policy of the engine is created or deleted, every tools/call that
// names a session started before answers HTTP 200 with the JSON-RPC error
// -32005 ("Policies were updated after the session started. Start a new
// session and retry."), until the caller sends another session id.
func sessionEnded(head []byte) bool {
	var msg struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}

	return len(head) > 0 && len(head) < sessionEndedPeek &&
		json.Unmarshal(head, &msg) == nil && msg.Error != nil && msg.Error.Code == rpcPolicySessionEnded
}

// relayBody copies the gateway's answer to the caller as it arrives, flushing
// after every read so that an event stream is not held back, and stops at the
// response limit. It returns "" or the reason the copy ended early.
func (s *Service) relayBody(w http.ResponseWriter, body io.Reader) string {
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	var (
		buf  = make([]byte, 32<<10)
		sent int64
	)

	for {
		n, err := body.Read(buf)
		if n > 0 {
			if sent+int64(n) > s.maxResponse {
				return "response_too_large"
			}

			sent += int64(n)

			_, werr := w.Write(buf[:n])
			if werr != nil {
				return "client_gone"
			}

			_ = rc.Flush()
		}

		if errors.Is(err, io.EOF) {
			return ""
		}

		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return "timeout"
			}

			return "upstream_closed"
		}
	}
}

// upstreamError answers for a gateway response that is not a success. The
// gateway's own challenge and error page never reach the caller: a rejected
// relay token is a deployment fault (502), a refusal is a plain 403.
func (s *Service) upstreamError(
	ctx context.Context, w http.ResponseWriter, p *core.Principal, t *target, ref string, resp *http.Response,
) {
	reason := "upstream_" + strconv.Itoa(resp.StatusCode)
	s.audit(ctx, p, t, ref, core.OutcomeError, reason, gatewayRequestID(resp))
	s.log.WarnContext(ctx, "toolset: the gateway refused the call", "toolset", t.name, "status", resp.StatusCode)

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		writeError(w, http.StatusBadGateway, rpcServerError, "the toolset is unavailable", 0)
	case resp.StatusCode == http.StatusForbidden:
		writeCoreError(w, core.Forbidden())
	case resp.StatusCode == http.StatusTooManyRequests:
		writeError(w, http.StatusTooManyRequests, rpcServerError, "the toolset is busy; retry later", retryAfter(resp))
	case passedStatuses[resp.StatusCode]:
		// The body of a client error tells an MCP client what to fix. It is
		// passed on only when it is small JSON that does not name the gateway.
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody+1))
		if err == nil && len(raw) <= maxErrorBody && json.Valid(raw) && !t.mentioned(string(raw)) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(raw)

			return
		}

		writeError(w, resp.StatusCode, rpcServerError, "the toolset rejected the request", 0)
	default:
		// Redirects end here too: they are never followed.
		writeError(w, http.StatusBadGateway, rpcServerError, "the toolset is unavailable", 0)
	}
}

// gatewayRequestID is the AWS request id of a gateway answer, for the audit
// record: it is what AWS support and the gateway's own logs are searched by.
// It is the gateway's text, so anything that is not a short token is dropped.
func gatewayRequestID(resp *http.Response) string {
	id := resp.Header.Get("X-Amzn-Requestid")
	if id == "" || len(id) > 64 || sanitizeRef(id) != id {
		return ""
	}

	return id
}

func retryAfter(resp *http.Response) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After")))
	if err != nil || secs <= 0 || secs > 3600 {
		return time.Second
	}

	return time.Duration(secs) * time.Second
}

func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}

	return err
}

// describe names the MCP request for the audit record: its method, and the
// tool for a tools/call. It reports false when the body is not a JSON-RPC
// message or batch.
func describe(body []byte) (string, bool) {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return "", false
	}

	if trimmed[0] == '[' {
		return "batch", true
	}

	if trimmed[0] != '{' {
		return "", false
	}

	var msg struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}

	// A response to a server request has no method; params of another shape
	// simply leave the tool name empty.
	_ = json.Unmarshal(trimmed, &msg)

	ref := msg.Method
	if ref == "" {
		ref = "response"
	}

	if msg.Method == "tools/call" && msg.Params.Name != "" {
		ref += ":" + msg.Params.Name
	}

	return sanitizeRef(ref), true
}

// sanitizeRef keeps an audit reference short and free of control characters:
// it is caller-supplied text.
func sanitizeRef(ref string) string {
	var b strings.Builder

	for _, c := range ref {
		if b.Len() >= maxRefLength {
			break
		}

		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '_', c == '-', c == '.', c == '/', c == ':':
			b.WriteRune(c)
		default:
			b.WriteByte('?')
		}
	}

	return b.String()
}

// writeCoreError answers with the status of a core error and its safe message.
func writeCoreError(w http.ResponseWriter, err error) {
	e := core.AsError(err)
	writeError(w, e.HTTPStatus(), rpcServerError, e.Message, e.RetryAfter)
}

// writeError writes a JSON-RPC error object with an HTTP status. The id is
// null: the failure is of the HTTP request, not of one message in it.
func writeError(w http.ResponseWriter, status, code int, message string, retry time.Duration) {
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      nil,
		"error":   map[string]any{"code": code, "message": message},
	})

	if retry > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((retry+time.Second-1)/time.Second)))
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// Package a2a is the A2A (Agent2Agent) entrance to managed agents
// (docs/architecture.zh.md §6.5, §7.1). AgentCore Harness has no A2A
// endpoint of its own (reference/notes/02-agentcore-components.zh.md §7), so
// this server is agentbox's: every method ends in agent.Service, which
// authorizes, meters and audits exactly as the other entrances do.
//
// # Protocol
//
// A2A 0.3.0 with the JSON-RPC 2.0 binding, per agent, at /a2a/agents/{name}:
//
//	GET  /a2a/agents/{name}                              the agent card
//	GET  /a2a/agents/{name}/.well-known/agent-card.json  the agent card
//	POST /a2a/agents/{name}                              JSON-RPC: message/send, message/stream, tasks/get, tasks/cancel
//
// What could be checked offline is the card layout, message/send and text
// parts (reference/sources/aws-agentcore-devguide/runtime-a2a-protocol-contract.md).
// The task, status-update and artifact-update objects follow the A2A 0.3.0
// data model, which is not among the saved pages. Anything else of
// the protocol (tasks/resubscribe, push notifications, file and data parts)
// is not implemented and answers "method not found" or "invalid
// params".
//
// # The agent card is public
//
// The card is served without a token: an A2A client reads it first to learn
// where to get one. It holds only what the administrator configured (name,
// description, skills, the endpoint, the registered authorization servers)
// and is the same for every caller, so it says that an agent is configured
// and nothing about who may use it. Everything else needs a verified
// principal and passes agent:invoke.
//
// # Tasks
//
// Every message starts a task. The run is detached from the HTTP request, so
// a client that disconnects can come back with tasks/get. message/send waits
// for the answer for up to 15 minutes and then returns the task as it is
// ("working"); a run ends after 60 minutes at the latest.
//
// Task state is kept in core.Store under a digest of (owner key, agent, task
// id), so any replica answers tasks/get and a task of another principal is
// "task not found". The run itself lives in the replica that started it; if
// that replica stops, the task is reported failed once its deadline passes.
//
// # Cancelling
//
// tasks/cancel ends a running task of the caller: the run's context is
// cancelled, which stops the harness call, and the task ends in the state
// "canceled", on tasks/get and as the final frame of an open message/stream.
// A task of another principal is "task not found", like a missing one. A
// task that already ended (completed, failed, canceled, or abandoned past its
// deadline) answers "task not cancelable" (-32002).
//
// The run lives in one replica and tasks/cancel may arrive at another. That
// replica records the request in the store (under a digest that includes the
// owner key) and every run looks for its own request every two seconds, so a
// cancel takes effect within that interval wherever it arrives. The call
// waits up to ten seconds for the run to end and then answers with the task
// as it is, possibly still "working"; a client reads the outcome with
// tasks/get. If the replica that ran the task is gone, nothing can be
// cancelled and the task is reported failed once its deadline passes.
//
// tasks/cancel, its params ({"id"}), the state "canceled" and the error
// -32002 are not covered by any page saved under reference/. They were checked
// on 2026-12-16 with the official Python client (a2a-sdk 1.4.1, which talks
// to a 0.3.0 card through its JSON-RPC compatibility transport) against this
// handler with a stand-in harness: the card, message/send, message/stream,
// tasks/get and tasks/cancel were accepted as they are, and -32001 and -32002
// surfaced as the client's TaskNotFoundError and TaskNotCancelableError.
//
// The A2A contextId is the conversation handle of agent.Service: a random id
// issued by agentbox. A contextId agentbox did not issue to the caller is
// not found; a client cannot choose one.
//
// # Ending
//
// A2A has a way to end a task (tasks/cancel) and none to end a context.
// tasks/cancel stops the running turn and leaves the context usable: the next
// message/send with the same contextId continues the conversation. To end the
// context itself, so that its handle is dead and the agent's session is
// stopped, an A2A client calls AgentService.EndConversation (REST: POST
// /v1/agents/{name}/conversations/{contextId}:end) with the contextId; a task
// still running on it then ends as failed. A context that is never ended
// expires: the session at the harness's idle timeout, the handle 24 hours
// after its last use. Task records are kept for 24 hours after their last
// change, whatever happens to the context; they hold the answer text and no
// downstream resource.
package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/agent"
)

const (
	// PathPrefix is where the A2A endpoints live: PathPrefix + agent name.
	PathPrefix = "/a2a/agents/"
	// CardSuffix is the well-known location of the card under an agent.
	CardSuffix = "/.well-known/agent-card.json"

	// ProtocolVersion is the A2A version this server speaks.
	ProtocolVersion = "0.3.0"

	// cardVersion is the required "version" of an agent card. A harness has
	// no version agentbox could report, so it is the version of this card
	// layout.
	cardVersion = "1.0.0"

	maxRequestBytes = 2 << 20

	// JSON-RPC and A2A error codes.
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeServerError    = -32000
	codeTaskNotFound   = -32001
	// codeTaskNotCancelable answers tasks/cancel for a task in a final
	// state. Checked with a real client: see the package comment, "Cancelling".
	codeTaskNotCancelable = -32002
)

// Agents is what the A2A entrance needs of the managed agent capability.
// *agent.Service implements it.
type Agents interface {
	// Authorize decides whether the principal in ctx may invoke the agent.
	Authorize(ctx context.Context, name string) error
	// Invoke runs one turn and streams its events.
	Invoke(ctx context.Context, name, message, conversation string, emit func(agent.Event)) error
}

// Option configures a Handler.
type Option func(*Handler)

// WithLogger sets the logger. Default: slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(h *Handler) { h.log = l }
}

// WithTimeouts sets how long message/send waits for the answer before it
// returns a working task, and how long a run and a stream may last. A zero
// value keeps the default (agent.SyncTimeout, agent.StreamTimeout).
func WithTimeouts(sendWait, run time.Duration) Option {
	return func(h *Handler) {
		if sendWait > 0 {
			h.sendWait = sendWait
		}

		if run > 0 {
			h.runTimeout = run
		}
	}
}

// WithCancel sets how often a run looks for a cancellation requested through
// another replica, and how long tasks/cancel waits for the run to end. A zero
// value keeps the default (two seconds, ten seconds).
func WithCancel(poll, wait time.Duration) Option {
	return func(h *Handler) {
		if poll > 0 {
			h.cancelPoll = poll
		}

		if wait > 0 {
			h.cancelWait = wait
		}
	}
}

// Handler serves the A2A endpoints of every configured agent.
type Handler struct {
	agents Agents
	store  core.Store
	cards  map[string][]byte
	mux    *http.ServeMux

	log        *slog.Logger
	now        func() time.Time
	sendWait   time.Duration
	runTimeout time.Duration
	cancelPoll time.Duration
	cancelWait time.Duration

	// base ends every run when the handler is closed.
	base   context.Context //nolint:containedctx // the lifetime of the handler's background runs
	cancel context.CancelFunc

	mu   sync.Mutex
	runs map[string]*run
}

// NewHandler returns the A2A entrance for the agents of cfg. Mount it on the
// "/a2a/agents/" subtree. The token middleware in front of it must let a GET
// through without a token (IsCard reports those requests) and put the
// verified principal in the context of every POST.
func NewHandler(agents Agents, cfg *config.Config, store core.Store, opts ...Option) *Handler {
	base, cancel := context.WithCancel(context.Background())

	h := &Handler{
		agents:     agents,
		store:      store,
		cards:      map[string][]byte{},
		mux:        http.NewServeMux(),
		log:        slog.Default(),
		now:        time.Now,
		sendWait:   agent.SyncTimeout,
		runTimeout: agent.StreamTimeout,
		cancelPoll: defaultCancelPoll,
		cancelWait: defaultCancelWait,
		base:       base,
		cancel:     cancel,
		runs:       map[string]*run{},
	}

	for _, opt := range opts {
		opt(h)
	}

	for i := range cfg.Agents {
		a := &cfg.Agents[i]

		raw, err := json.MarshalIndent(card(cfg, a), "", "  ")
		if err != nil {
			h.log.Error("a2a: the agent card could not be built", "agent", a.Name, "error", err)

			continue
		}

		h.cards[a.Name] = raw
	}

	h.mux.HandleFunc("GET "+PathPrefix+"{name}", h.serveCard)
	h.mux.HandleFunc("GET "+PathPrefix+"{name}"+CardSuffix, h.serveCard)
	h.mux.HandleFunc("POST "+PathPrefix+"{name}", h.serveRPC)

	return h
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

// Close cancels the runs still in progress. Their tasks end as failed.
func (h *Handler) Close() {
	h.cancel()
}

// IsCard reports whether r asks for an agent card, the one kind of request
// of this entrance that is served without a token.
func IsCard(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}

	rest, ok := strings.CutPrefix(r.URL.Path, PathPrefix)
	if !ok || rest == "" {
		return false
	}

	name, suffix, _ := strings.Cut(rest, "/")

	return name != "" && (suffix == "" || "/"+suffix == CardSuffix)
}

func (h *Handler) serveCard(w http.ResponseWriter, r *http.Request) {
	raw, ok := h.cards[r.PathValue("name")]
	if !ok {
		http.Error(w, "agent not found", http.StatusNotFound)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(raw)
}

// card builds the agent card: public metadata from the configuration only.
func card(cfg *config.Config, a *config.Agent) map[string]any {
	skills := make([]any, 0, len(a.Skills))

	for _, s := range a.Skills {
		tags := s.Tags
		if tags == nil {
			tags = []string{}
		}

		skills = append(skills, map[string]any{
			"id":          s.ID,
			"name":        s.Name,
			"description": s.Description,
			"tags":        tags,
		})
	}

	out := map[string]any{
		"name":               a.Name,
		"description":        a.Description,
		"version":            cardVersion,
		"url":                strings.TrimSuffix(cfg.Server.PublicURL, "/") + PathPrefix + a.Name,
		"protocolVersion":    ProtocolVersion,
		"preferredTransport": "JSONRPC",
		"capabilities":       map[string]any{"streaming": true},
		"defaultInputModes":  []string{"text"},
		"defaultOutputModes": []string{"text"},
		"skills":             skills,
	}

	// securitySchemes and security are OpenAPI 3 Security Scheme objects, one
	// per registered authorization server; any one of them satisfies the
	// requirement. The openIdConnect form was parsed by a2a-sdk 1.4.1
	// (2026-12-16); the http bearer form was not exercised. Clients that
	// follow RFC 9728 find the same servers at
	// /.well-known/oauth-protected-resource.
	schemes := map[string]any{}
	security := make([]any, 0, len(cfg.Issuers))

	for i := range cfg.Issuers {
		iss := &cfg.Issuers[i]
		if iss.Name == "" {
			continue
		}

		if strings.HasSuffix(iss.Discovery, "/.well-known/openid-configuration") {
			schemes[iss.Name] = map[string]any{"type": "openIdConnect", "openIdConnectUrl": iss.Discovery}
		} else {
			schemes[iss.Name] = map[string]any{
				"type": "http", "scheme": "bearer", "bearerFormat": "JWT",
				"description": "Access token issued by " + iss.Issuer,
			}
		}

		security = append(security, map[string]any{iss.Name: []string{}})
	}

	if len(schemes) > 0 {
		out["securitySchemes"] = schemes
		out["security"] = security
	}

	return out
}

// rpcRequest is a JSON-RPC 2.0 request.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// sendParams are the params of message/send and message/stream.
type sendParams struct {
	Message struct {
		Role  string `json:"role"`
		Parts []struct {
			Kind string `json:"kind"`
			Text string `json:"text"`
		} `json:"parts"`
		ContextID string `json:"contextId"`
		TaskID    string `json:"taskId"`
	} `json:"message"`
	Configuration struct {
		// UNVERIFIED: "blocking" is taken from the A2A 0.3.0 data model;
		// false returns the task at once.
		Blocking *bool `json:"blocking"`
	} `json:"configuration"`
}

func (h *Handler) serveRPC(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	p, err := core.MustPrincipal(ctx)
	if err != nil {
		writeCoreError(w, nil, err)

		return
	}

	name := r.PathValue("name")

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		writeRPCError(w, http.StatusBadRequest, nil, codeParseError, "the request body could not be read or is too large", 0)

		return
	}

	var req rpcRequest

	err = json.Unmarshal(raw, &req)
	if err != nil {
		writeRPCError(w, http.StatusOK, nil, codeParseError, "the request body is not JSON", 0)

		return
	}

	if req.JSONRPC != "2.0" || req.Method == "" {
		writeRPCError(w, http.StatusOK, req.ID, codeInvalidRequest, "not a JSON-RPC 2.0 request", 0)

		return
	}

	switch req.Method {
	case "message/send":
		h.send(ctx, w, p, name, &req, false)
	case "message/stream":
		h.send(ctx, w, p, name, &req, true)
	case "tasks/get":
		h.getTask(ctx, w, p, name, &req)
	case "tasks/cancel":
		h.cancelTask(ctx, w, p, name, &req)
	default:
		writeRPCError(w, http.StatusOK, req.ID, codeMethodNotFound, "method not found", 0)
	}
}

// send serves message/send and message/stream.
func (h *Handler) send(
	ctx context.Context, w http.ResponseWriter, p *core.Principal, name string, req *rpcRequest, stream bool,
) {
	var params sendParams

	err := json.Unmarshal(req.Params, &params)
	if err != nil {
		writeRPCError(w, http.StatusOK, req.ID, codeInvalidParams, "params are not a message", 0)

		return
	}

	var text strings.Builder

	for _, part := range params.Message.Parts {
		if part.Kind != "text" && part.Kind != "" {
			writeRPCError(w, http.StatusOK, req.ID, codeInvalidParams, "only text parts are supported", 0)

			return
		}

		text.WriteString(part.Text)
	}

	if params.Message.Role != "" && params.Message.Role != "user" {
		writeRPCError(w, http.StatusOK, req.ID, codeInvalidParams, "the message role must be user", 0)

		return
	}

	contextID := params.Message.ContextID

	if contextID == "" && params.Message.TaskID != "" {
		// A follow-up that names only the task continues that task's context.
		err = h.agents.Authorize(ctx, name)
		if err != nil {
			writeCoreError(w, req.ID, err)

			return
		}

		rec, terr := h.loadTask(ctx, p, name, params.Message.TaskID)
		if terr != nil {
			writeTaskError(w, req.ID, terr)

			return
		}

		contextID = rec.ContextID
	}

	// Authorization, the rate limit and the conversation handle are checked
	// by the agent service before the run is accepted.
	run, err := h.start(ctx, p, name, text.String(), contextID)
	if err != nil {
		writeCoreError(w, req.ID, err)

		return
	}

	if stream {
		h.stream(ctx, w, req.ID, run)

		return
	}

	if params.Configuration.Blocking == nil || *params.Configuration.Blocking {
		timer := time.NewTimer(h.sendWait)
		defer timer.Stop()

		select {
		case <-run.done:
		case <-timer.C:
		case <-ctx.Done():
			// The client is gone; the run goes on and tasks/get finds it.
			return
		}
	}

	rec, _ := run.snapshot()
	writeResult(w, req.ID, h.present(rec))
}

// stream writes the SSE binding of message/stream: every frame is a whole
// JSON-RPC response in one data line. The task comes first, then an
// artifact-update for every piece of text, then the final status-update.
func (h *Handler) stream(ctx context.Context, w http.ResponseWriter, id json.RawMessage, run *run) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)

	frame := func(result any) bool {
		raw, err := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: idOrNull(id), Result: result})
		if err != nil {
			return false
		}

		_, err = w.Write([]byte("data: " + string(raw) + "\n\n"))
		if err != nil {
			return false
		}

		return rc.Flush() == nil
	}

	rec, changed := run.snapshot()

	first := rec
	first.State = stateWorking
	first.Text = ""
	first.Error = ""

	if !frame(h.present(first)) {
		return
	}

	limit := time.NewTimer(h.runTimeout)
	defer limit.Stop()

	sent := 0

	for {
		if len(rec.Text) > sent {
			ok := frame(map[string]any{
				"kind":      "artifact-update",
				"taskId":    rec.ID,
				"contextId": rec.ContextID,
				"artifact":  artifact(rec.Text[sent:]),
				"append":    sent > 0,
				"lastChunk": false,
			})
			if !ok {
				return
			}

			sent = len(rec.Text)
		}

		if rec.terminal() {
			frame(map[string]any{
				"kind":      "status-update",
				"taskId":    rec.ID,
				"contextId": rec.ContextID,
				"status":    h.status(rec),
				"final":     true,
			})

			return
		}

		select {
		case <-changed:
		case <-ctx.Done():
			return
		case <-limit.C:
			return
		}

		rec, changed = run.snapshot()
	}
}

// getTask serves tasks/get.
func (h *Handler) getTask(ctx context.Context, w http.ResponseWriter, p *core.Principal, name string, req *rpcRequest) {
	var params struct {
		ID string `json:"id"`
	}

	err := json.Unmarshal(req.Params, &params)
	if err != nil || params.ID == "" {
		writeRPCError(w, http.StatusOK, req.ID, codeInvalidParams, "params.id is required", 0)

		return
	}

	// Reading a task is decided like starting one.
	err = h.agents.Authorize(ctx, name)
	if err != nil {
		writeCoreError(w, req.ID, err)

		return
	}

	rec, err := h.loadTask(ctx, p, name, params.ID)
	if err != nil {
		writeTaskError(w, req.ID, err)

		return
	}

	writeResult(w, req.ID, h.present(rec))
}

// cancelTask serves tasks/cancel.
func (h *Handler) cancelTask(
	ctx context.Context, w http.ResponseWriter, p *core.Principal, name string, req *rpcRequest,
) {
	var params struct {
		ID string `json:"id"`
	}

	err := json.Unmarshal(req.Params, &params)
	if err != nil || params.ID == "" {
		writeRPCError(w, http.StatusOK, req.ID, codeInvalidParams, "params.id is required", 0)

		return
	}

	// Cancelling a task is decided like starting one.
	err = h.agents.Authorize(ctx, name)
	if err != nil {
		writeCoreError(w, req.ID, err)

		return
	}

	rec, cancelable, err := h.cancelRun(ctx, p, name, params.ID)
	if err != nil {
		writeTaskError(w, req.ID, err)

		return
	}

	if !cancelable {
		writeRPCError(w, http.StatusOK, req.ID, codeTaskNotCancelable, "task cannot be canceled", 0)

		return
	}

	writeResult(w, req.ID, h.present(rec))
}

// present renders a task record as an A2A Task.
func (h *Handler) present(rec taskRecord) map[string]any {
	// A run whose replica stopped never reaches a final state by itself.
	if !rec.terminal() && h.now().After(rec.Deadline) {
		rec.State = stateFailed
		rec.Error = "the task was interrupted"
	}

	out := map[string]any{
		"kind":      "task",
		"id":        rec.ID,
		"contextId": rec.ContextID,
		"status":    h.status(rec),
	}

	if rec.Text != "" {
		out["artifacts"] = []any{artifact(rec.Text)}
	}

	return out
}

func (h *Handler) status(rec taskRecord) map[string]any {
	st := map[string]any{
		"state":     rec.State,
		"timestamp": rec.UpdatedAt.UTC().Format(time.RFC3339),
	}

	if rec.Error != "" {
		st["message"] = map[string]any{
			"kind":      "message",
			"role":      "agent",
			"messageId": core.NewID(),
			"parts":     []any{map[string]any{"kind": "text", "text": rec.Error}},
		}
	}

	return st
}

func artifact(text string) map[string]any {
	return map[string]any{
		"artifactId": "response",
		"name":       "response",
		"parts":      []any{map[string]any{"kind": "text", "text": text}},
	}
}

// rpcResponse is a JSON-RPC 2.0 response.
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func idOrNull(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}

	return id
}

func writeResult(w http.ResponseWriter, id json.RawMessage, result any) {
	raw, err := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: idOrNull(id), Result: result})
	if err != nil {
		writeRPCError(w, http.StatusInternalServerError, id, codeServerError, "internal error", 0)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}

func writeRPCError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string, retry time.Duration) {
	raw, _ := json.Marshal(rpcResponse{
		JSONRPC: "2.0", ID: idOrNull(id), Error: &rpcError{Code: code, Message: message},
	})

	if retry > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((retry+time.Second-1)/time.Second)))
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// writeCoreError answers for a refusal of the agent service. Authentication,
// policy, quota and availability keep their HTTP status
// (docs/architecture.zh.md §7.4); a malformed message is a JSON-RPC "invalid
// params" on a 200, as the binding has it.
func writeCoreError(w http.ResponseWriter, id json.RawMessage, err error) {
	e := core.AsError(err)

	if e.Code == core.CodeInvalid {
		writeRPCError(w, http.StatusOK, id, codeInvalidParams, e.Message, 0)

		return
	}

	writeRPCError(w, e.HTTPStatus(), id, codeServerError, e.Message, e.RetryAfter)
}

// writeTaskError answers for a task lookup: a task that does not exist for
// this principal is the A2A "task not found".
func writeTaskError(w http.ResponseWriter, id json.RawMessage, err error) {
	if core.IsCode(err, core.CodeNotFound) {
		writeRPCError(w, http.StatusOK, id, codeTaskNotFound, "task not found", 0)

		return
	}

	writeCoreError(w, id, err)
}

var errNotStarted = errors.New("a2a: the run ended before it started")

package e2b

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// Option configures NewHandler.
type Option func(*handler)

// WithStore sets the state store. It holds the data plane token digests
// and the E2B-only fields of a sandbox (template id, metadata). Required
// when the layer is enabled.
func WithStore(s core.Store) Option { return func(h *handler) { h.store = s } }

// WithAuthorizer sets the authorizer. The layer checks box:exec and
// box:files before it hands out an envd access token, and box:port before a
// traffic access token, because those tokens are used without a JWT
// afterwards. Required when the layer is enabled.
func WithAuthorizer(a core.Authorizer) Option { return func(h *handler) { h.authz = a } }

// WithClock sets the clock, for tests.
func WithClock(now func() time.Time) Option { return func(h *handler) { h.now = now } }

// handler serves the E2B control plane subset.
type handler struct {
	cfg    *config.Config
	api    box.API
	store  core.Store
	authz  core.Authorizer
	tokens *Tokens
	now    func() time.Time
	mux    *http.ServeMux
}

// NewHandler returns the E2B control plane, served on the host
// api.<server.sandbox_domain>; the caller routes that host to it, behind
// BearerFromE2BHeaders and the identity middleware, in that order.
//
// The routes it implements and the 501 answer for every other one are the
// rows of Routes. When e2b.enabled is false every request is 404. A request
// without a verified principal is 401; a principal of an issuer outside
// e2b.issuers is 403. It panics when the layer is enabled without
// WithStore and WithAuthorizer: that is a wiring error.
func NewHandler(cfg *config.Config, api box.API, opts ...Option) http.Handler {
	h := &handler{cfg: cfg, api: api, now: time.Now}
	for _, o := range opts {
		o(h)
	}

	if cfg.E2B.Enabled && (h.store == nil || h.authz == nil || api == nil) {
		panic("e2b.NewHandler: the enabled layer needs a box API, WithStore and WithAuthorizer")
	}

	if h.store != nil {
		h.tokens = &Tokens{cfg: cfg, store: h.store, now: h.now}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/sandboxes", h.create(true))
	mux.HandleFunc("POST /sandboxes", h.create(false))
	mux.HandleFunc("GET /v2/sandboxes", h.listV2)
	mux.HandleFunc("GET /sandboxes", h.listV1)
	mux.HandleFunc("GET /sandboxes/{sandboxID}", h.get)
	// Not a sandbox id: GET /sandboxes/metrics is its own route, outside.
	mux.HandleFunc("GET /sandboxes/metrics", notImplemented)
	mux.HandleFunc("DELETE /sandboxes/{sandboxID}", h.kill)
	mux.HandleFunc("POST /v2/sandboxes/{sandboxID}/connect", h.connect(true))
	mux.HandleFunc("POST /sandboxes/{sandboxID}/connect", h.connect(false))
	mux.HandleFunc("POST /sandboxes/{sandboxID}/timeout", h.setTimeout)
	mux.HandleFunc("POST /sandboxes/{sandboxID}/refreshes", h.refresh)
	mux.HandleFunc("/", notImplemented)
	h.mux = mux

	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.E2B.Enabled {
		writeJSONError(w, http.StatusNotFound, "not found")

		return
	}

	p, err := core.MustPrincipal(r.Context())
	if err != nil {
		writeError(w, err)

		return
	}

	if !h.cfg.E2B.IssuerAllowed(p.IssuerName) {
		writeError(w, core.Forbidden())

		return
	}

	h.mux.ServeHTTP(w, r)
}

// notImplemented answers every route outside the subset.
func notImplemented(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if len(path) > 200 {
		path = path[:200] + "..."
	}

	writeJSONError(w, http.StatusNotImplemented, r.Method+" "+path+" is outside the agentbox E2B subset")
}

// outside is the 501 of a request field outside the subset.
func outside(what string) *core.Error {
	return &core.Error{Code: core.CodeNotImplemented, Message: what + " is outside the agentbox E2B subset"}
}

// apiError is the E2B error body (reference/sources/e2b/spec/openapi.yml,
// components.schemas.Error): code is the HTTP status.
type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiError{Code: status, Message: msg})
}

// writeError translates err. A message is shown only for an *core.Error;
// anything else is a 500 with a fixed text.
func writeError(w http.ResponseWriter, err error) {
	e := core.AsError(err)
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((e.RetryAfter+time.Second-1)/time.Second)))
	}

	status := e.HTTPStatus()
	writeJSONError(w, status, e.Message)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// maxBody bounds a request body.
const maxBody = 1 << 20

// readFields decodes a JSON object body into its fields. An empty body is
// an empty object when optional is true.
func readFields(r *http.Request, optional bool) (map[string]json.RawMessage, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxBody))
	if err != nil {
		return nil, core.Invalid("request body too large or unreadable")
	}

	if len(raw) == 0 {
		if optional {
			return map[string]json.RawMessage{}, nil
		}

		return nil, core.Invalid("a JSON request body is required")
	}

	var fields map[string]json.RawMessage

	err = json.Unmarshal(raw, &fields)
	if err != nil || fields == nil {
		return nil, core.Invalid("the request body must be a JSON object")
	}

	return fields, nil
}

// checkFields enforces the subset on a request object: supported fields
// pass, ignored fields are dropped, and any other field that is set to
// something other than its zero value answers 501. A field the SDK leaves
// unset is absent or null, so an SDK newer than the saved OpenAPI document
// still works as long as the caller does not ask for something new.
func checkFields(fields map[string]json.RawMessage, supported, ignored []string) error {
	names := make([]string, 0, len(fields))
	for k := range fields {
		names = append(names, k)
	}

	slices.Sort(names)

	for _, k := range names {
		if slices.Contains(supported, k) || slices.Contains(ignored, k) {
			continue
		}

		if !zeroJSON(fields[k]) {
			return outside("the field " + strconv.Quote(k))
		}
	}

	return nil
}

// zeroJSON reports whether raw is null, false, 0, "", or an array or object
// of only zero values.
func zeroJSON(raw json.RawMessage) bool {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}

	return zeroValue(v)
}

func zeroValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case float64:
		return x == 0
	case string:
		return x == ""
	case []any:
		for _, e := range x {
			if !zeroValue(e) {
				return false
			}
		}

		return true
	case map[string]any:
		for _, e := range x {
			if !zeroValue(e) {
				return false
			}
		}

		return true
	}

	return false
}

// intField decodes an optional integer field; absent or null is ok=false.
func intField(fields map[string]json.RawMessage, name string) (n int64, ok bool, err error) {
	raw, found := fields[name]
	if !found || string(raw) == "null" {
		return 0, false, nil
	}

	err = json.Unmarshal(raw, &n)
	if err != nil {
		return 0, false, core.Invalid("%s must be an integer", name)
	}

	return n, true, nil
}

package e2b

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// Response shapes, field for field from reference/sources/e2b/spec/openapi.yml
// (components.schemas.Sandbox, SandboxDetail, ListedSandbox). Fields of
// capabilities agentbox does not have (network, lifecycle, volumeMounts,
// alias, allowInternetAccess) are left out; they are optional in the schema.

// clientID fills the deprecated, still required clientID.
const clientID = "agentbox"

// stateRunning is the only SandboxState agentbox reports: nothing is ever
// paused.
const stateRunning = "running"

// sandboxJSON is components.schemas.Sandbox: the answer to create and
// connect, which tells the SDK where the data plane is.
type sandboxJSON struct {
	TemplateID      string `json:"templateID"`
	SandboxID       string `json:"sandboxID"`
	ClientID        string `json:"clientID"`
	EnvdVersion     string `json:"envdVersion"`
	EnvdAccessToken string `json:"envdAccessToken,omitempty"`
	// TrafficAccessToken is set only for environments that declare ports
	// the principal may reach.
	TrafficAccessToken string `json:"trafficAccessToken,omitempty"`
	// Domain is the sandbox domain; the SDK addresses envd at
	// https://49983-<sandboxID>.<domain>
	// (reference/sources/e2b/js-sdk/sandbox_sandboxApi.ts, toSandboxCreateResponse).
	Domain   string `json:"domain,omitempty"`
	CPUCount int    `json:"cpuCount"`
	MemoryMB int    `json:"memoryMB"`
}

// detailJSON is components.schemas.SandboxDetail.
type detailJSON struct {
	TemplateID  string            `json:"templateID"`
	SandboxID   string            `json:"sandboxID"`
	ClientID    string            `json:"clientID"`
	StartedAt   time.Time         `json:"startedAt"`
	EndAt       time.Time         `json:"endAt"`
	EnvdVersion string            `json:"envdVersion"`
	Domain      string            `json:"domain,omitempty"`
	CPUCount    int               `json:"cpuCount"`
	MemoryMB    int               `json:"memoryMB"`
	DiskSizeMB  int               `json:"diskSizeMB"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	State       string            `json:"state"`
	// PausedRetentionSeconds and ExpiresAt are required and nullable; they
	// are always null because nothing is ever paused.
	PausedRetentionSeconds *int64     `json:"pausedRetentionSeconds"`
	ExpiresAt              *time.Time `json:"expiresAt"`
}

// listedJSON is components.schemas.ListedSandbox.
type listedJSON struct {
	TemplateID             string            `json:"templateID"`
	SandboxID              string            `json:"sandboxID"`
	ClientID               string            `json:"clientID"`
	StartedAt              time.Time         `json:"startedAt"`
	EndAt                  time.Time         `json:"endAt"`
	CPUCount               int               `json:"cpuCount"`
	MemoryMB               int               `json:"memoryMB"`
	DiskSizeMB             int               `json:"diskSizeMB"`
	Metadata               map[string]string `json:"metadata,omitempty"`
	State                  string            `json:"state"`
	EnvdVersion            string            `json:"envdVersion"`
	PausedRetentionSeconds *int64            `json:"pausedRetentionSeconds"`
	ExpiresAt              *time.Time        `json:"expiresAt"`
}

// sideRecord is what the E2B layer keeps about a sandbox beyond the box:
// the template it was created from and its metadata. Neither is identity.
type sideRecord struct {
	Template string            `json:"template"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// sandbox is an E2B view of a box.
type sandbox struct {
	box      *box.Box
	template string
	metadata map[string]string
}

func sideKey(ownerKey, boxID string) string {
	sum := sha256.Sum256([]byte("agentbox/e2b/sandbox\x00" + ownerKey + "\x00" + boxID))

	return "e2b:sandbox:" + hex.EncodeToString(sum[:])
}

// defaultSideTTL keeps a side record when the box reports no end.
const defaultSideTTL = 9 * time.Hour

// Limits of metadata, which agentbox stores.
const (
	maxMetadataPairs = 64
	maxMetadataKey   = 256
	maxMetadataValue = 2048
)

// Create fields (components.schemas.NewSandboxV2, NewSandbox).
var (
	createSupported = []string{"templateID", "timeout", "metadata", "envVars"}
	// createIgnored: "secure" is deprecated and ignored by E2B itself;
	// "autoPauseMemory" only qualifies autoPause, which is refused when set.
	createIgnored = []string{"secure", "autoPauseMemory"}
)

// idempotencyKey is the pattern of the Idempotency-Key header
// (paths./v2/sandboxes.post.parameters).
var idempotencyKey = regexp.MustCompile(`^[a-z0-9-]{1,255}$`)

// Default timeouts of a creation without one, in seconds:
// NewSandboxV2.timeout and NewSandbox.timeout.
const (
	defaultTimeoutV2 = 300
	defaultTimeoutV1 = 15
)

func (h *handler) create(v2 bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		p, _ := core.PrincipalFrom(ctx)

		req, side, err := h.createRequest(r, v2)
		if err != nil {
			writeError(w, err)

			return
		}

		// The tokens returned below are used without a JWT, so the
		// actions they stand for are checked now, before anything exists.
		for _, a := range []core.Action{core.ActionBoxExec, core.ActionBoxFiles} {
			err = h.authz.Check(ctx, p, a, core.Environment(req.Environment, ""))
			if err != nil {
				writeError(w, err)

				return
			}
		}

		b, err := h.api.Create(ctx, req)
		if err != nil {
			writeError(w, err)

			return
		}

		resp, err := h.created(ctx, p, b, side)
		if err != nil {
			// An unnamed box nobody can reach is stopped; a named one is
			// left for the retry with the same Idempotency-Key.
			if req.Name == "" {
				_, _ = h.api.Stop(context.WithoutCancel(ctx), b.ID)
			}

			writeError(w, err)

			return
		}

		writeJSON(w, http.StatusCreated, resp)
	}
}

// createRequest turns a create body into a box creation request.
func (h *handler) createRequest(r *http.Request, v2 bool) (box.CreateRequest, sideRecord, error) {
	var req box.CreateRequest

	fields, err := readFields(r, false)
	if err != nil {
		return req, sideRecord{}, err
	}

	err = checkFields(fields, createSupported, createIgnored)
	if err != nil {
		return req, sideRecord{}, err
	}

	// envVars become the environment of every process in the box
	// (components.schemas.EnvVars: a map of strings). The box capability
	// validates names and sizes.
	var envVars map[string]string

	if raw, ok := fields["envVars"]; ok && string(raw) != "null" {
		err = json.Unmarshal(raw, &envVars)
		if err != nil {
			return req, sideRecord{}, core.Invalid("envVars must be an object of strings")
		}
	}

	var template string

	err = json.Unmarshal(fields["templateID"], &template)
	if err != nil || template == "" {
		return req, sideRecord{}, core.Invalid("templateID is required")
	}

	env, ok := h.environment(template)
	if !ok {
		return req, sideRecord{}, core.NotFound("template " + strconv.Quote(template))
	}

	timeout, set, err := intField(fields, "timeout")
	if err != nil {
		return req, sideRecord{}, err
	}

	switch {
	case !set && v2:
		timeout = defaultTimeoutV2
	case !set:
		timeout = defaultTimeoutV1
	case timeout < 0 || (v2 && timeout < 1) || timeout > 1<<31-1:
		return req, sideRecord{}, core.Invalid("timeout is out of range")
	}

	meta, err := metadataField(fields)
	if err != nil {
		return req, sideRecord{}, err
	}

	req = box.CreateRequest{Environment: env, IdleTimeout: time.Duration(timeout) * time.Second}
	if len(envVars) > 0 {
		req.Env = envVars
	}

	if key := r.Header.Get("Idempotency-Key"); key != "" {
		if !idempotencyKey.MatchString(key) {
			return req, sideRecord{}, core.Invalid("Idempotency-Key must be 1 to 255 of a-z, 0-9 and -")
		}

		// A named creation is retried by agentbox exactly as E2B retries
		// an idempotent one: same name, same parameters, same box; other
		// parameters are a 409.
		req.Name = "e2b-" + key
	}

	return req, sideRecord{Template: template, Metadata: meta}, nil
}

func metadataField(fields map[string]json.RawMessage) (map[string]string, error) {
	raw, ok := fields["metadata"]
	if !ok || string(raw) == "null" {
		return nil, nil
	}

	var meta map[string]string

	err := json.Unmarshal(raw, &meta)
	if err != nil {
		return nil, core.Invalid("metadata must be an object of strings")
	}

	if len(meta) > maxMetadataPairs {
		return nil, core.Invalid("metadata has more than %d entries", maxMetadataPairs)
	}

	for k, v := range meta {
		if k == "" || len(k) > maxMetadataKey || len(v) > maxMetadataValue {
			return nil, core.Invalid("metadata keys are 1 to %d bytes, values at most %d", maxMetadataKey, maxMetadataValue)
		}
	}

	return meta, nil
}

// created stores the side record and issues the data plane tokens.
func (h *handler) created(ctx context.Context, p *core.Principal, b *box.Box, side sideRecord) (*sandboxJSON, error) {
	raw, err := json.Marshal(side)
	if err != nil {
		return nil, core.Internal(err)
	}

	ttl := defaultSideTTL
	if !b.ExpiresAt.IsZero() {
		ttl = b.ExpiresAt.Sub(h.now()) + time.Hour
	}

	err = h.store.PutOnce(ctx, sideKey(p.OwnerKey, b.ID), raw, ttl)
	if err != nil {
		return nil, fmt.Errorf("e2b: store sandbox: %w", err)
	}

	return h.connected(ctx, p, &sandbox{box: b, template: side.Template, metadata: side.Metadata})
}

// connected issues new data plane tokens for a sandbox and builds the
// Sandbox answer.
func (h *handler) connected(ctx context.Context, p *core.Principal, s *sandbox) (*sandboxJSON, error) {
	envd, err := h.tokens.issue(ctx, p, PurposeEnvd, s.box.ID, s.box.ExpiresAt)
	if err != nil {
		return nil, err
	}

	resp := &sandboxJSON{
		TemplateID:      s.template,
		SandboxID:       s.box.ID,
		ClientID:        clientID,
		EnvdVersion:     h.cfg.E2B.EnvdVersion,
		EnvdAccessToken: envd,
		Domain:          h.cfg.Server.SandboxDomain,
		CPUCount:        h.cfg.E2B.ReportedCPUCount(),
		MemoryMB:        h.cfg.E2B.ReportedMemoryMB(),
	}

	// Traffic to the environment's ports needs its own token (§7.2: port
	// traffic requires a token by default). Without permission to reach
	// ports there is simply none.
	if len(s.box.Capabilities.Ports) > 0 &&
		h.authz.Check(ctx, p, core.ActionBoxPort, core.Environment(s.box.Environment, s.box.ID)) == nil {
		resp.TrafficAccessToken, err = h.tokens.issue(ctx, p, PurposeTraffic, s.box.ID, s.box.ExpiresAt)
		if err != nil {
			return nil, err
		}
	}

	return resp, nil
}

// environment resolves a template id to its environment. A template that
// is not listed, or whose environment cannot serve envd, does not exist.
func (h *handler) environment(template string) (string, bool) {
	name, ok := h.cfg.E2B.Templates[template]
	if !ok {
		return "", false
	}

	env, ok := h.cfg.Environment(name)
	if !ok || !config.E2BTarget(env) {
		return "", false
	}

	return name, true
}

// templateOf returns a template id for an environment: the one recorded at
// creation, else the first listed template that maps to it. ok is false for
// a box whose environment is no E2B template target; such a box does not
// exist for this layer.
func (h *handler) templateOf(envName, recorded string) (string, bool) {
	if recorded != "" {
		if env, ok := h.environment(recorded); ok && env == envName {
			return recorded, true
		}
	}

	ids := slices.Sorted(maps.Keys(h.cfg.E2B.Templates))
	for _, id := range ids {
		if env, ok := h.environment(id); ok && env == envName {
			return id, true
		}
	}

	return "", false
}

// running reports whether a box counts as a running sandbox.
func running(b *box.Box) bool {
	return b.State == core.StateReady || b.State == core.StateCreating
}

// view turns a box into a sandbox, or returns false when the box is not an
// E2B sandbox (its environment is no template target) or not running.
func (h *handler) view(ctx context.Context, p *core.Principal, b *box.Box) (*sandbox, bool, error) {
	if !running(b) {
		return nil, false, nil
	}

	var side sideRecord

	raw, err := h.store.PeekOnce(ctx, sideKey(p.OwnerKey, b.ID))

	switch {
	case err == nil:
		_ = json.Unmarshal(raw, &side)
	case !core.IsCode(err, core.CodeNotFound):
		return nil, false, fmt.Errorf("e2b: read sandbox: %w", err)
	}

	template, ok := h.templateOf(b.Environment, side.Template)
	if !ok {
		return nil, false, nil
	}

	return &sandbox{box: b, template: template, metadata: side.Metadata}, true, nil
}

// lookup returns the principal's running sandbox of the path, or NotFound.
func (h *handler) lookup(r *http.Request) (*core.Principal, *sandbox, error) {
	ctx := r.Context()
	p, _ := core.PrincipalFrom(ctx)
	notFound := core.NotFound("sandbox")

	b, err := h.api.Get(ctx, r.PathValue("sandboxID"))
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // an *core.Error for the caller
	}

	s, ok, err := h.view(ctx, p, b)
	if err != nil {
		return nil, nil, err
	}

	if !ok {
		return nil, nil, notFound
	}

	return p, s, nil
}

func (h *handler) detail(s *sandbox) detailJSON {
	return detailJSON{
		TemplateID:  s.template,
		SandboxID:   s.box.ID,
		ClientID:    clientID,
		StartedAt:   s.box.CreatedAt.UTC(),
		EndAt:       s.box.ExpiresAt.UTC(),
		EnvdVersion: h.cfg.E2B.EnvdVersion,
		Domain:      h.cfg.Server.SandboxDomain,
		CPUCount:    h.cfg.E2B.ReportedCPUCount(),
		MemoryMB:    h.cfg.E2B.ReportedMemoryMB(),
		DiskSizeMB:  h.cfg.E2B.DiskSizeMB,
		Metadata:    s.metadata,
		State:       stateRunning,
	}
}

func (h *handler) listed(s *sandbox) listedJSON {
	d := h.detail(s)

	return listedJSON{
		TemplateID:  d.TemplateID,
		SandboxID:   d.SandboxID,
		ClientID:    d.ClientID,
		StartedAt:   d.StartedAt,
		EndAt:       d.EndAt,
		CPUCount:    d.CPUCount,
		MemoryMB:    d.MemoryMB,
		DiskSizeMB:  d.DiskSizeMB,
		Metadata:    d.Metadata,
		State:       d.State,
		EnvdVersion: d.EnvdVersion,
	}
}

func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	_, s, err := h.lookup(r)
	if err != nil {
		writeError(w, err)

		return
	}

	// No envdAccessToken here: tokens are issued by create and connect
	// only, so reading details never mints a credential.
	writeJSON(w, http.StatusOK, h.detail(s))
}

func (h *handler) kill(w http.ResponseWriter, r *http.Request) {
	p, s, err := h.lookup(r)
	if err != nil {
		writeError(w, err)

		return
	}

	_, err = h.api.Stop(r.Context(), s.box.ID)
	if err != nil {
		writeError(w, err)

		return
	}

	// The tokens die with the box (Tokens.Verify reads its state); the
	// side record is dropped now rather than at its expiry.
	_, _ = h.store.TakeOnce(r.Context(), sideKey(p.OwnerKey, s.box.ID))

	w.WriteHeader(http.StatusNoContent)
}

// Connect fields (components.schemas.ConnectSandboxV2, ConnectSandbox). The
// resume options only apply to a paused sandbox and are ignored for a
// running one, which is the only kind agentbox has.
var (
	connectSupported = []string{"timeout"}
	connectIgnored   = []string{"memory", "memoryMB", "cpuCount"}
)

func (h *handler) connect(v2 bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		fields, err := readFields(r, v2)
		if err != nil {
			writeError(w, err)

			return
		}

		err = checkFields(fields, connectSupported, connectIgnored)
		if err != nil {
			writeError(w, err)

			return
		}

		timeout, set, err := intField(fields, "timeout")

		switch {
		case err != nil:
		case !set && v2:
			timeout = defaultTimeoutV2
		case !set:
			err = core.Invalid("timeout is required")
		case timeout < 0 || (v2 && timeout < 1):
			err = core.Invalid("timeout is out of range")
		}

		if err != nil {
			writeError(w, err)

			return
		}

		p, s, err := h.lookup(r)
		if err != nil {
			writeError(w, err)

			return
		}

		for _, a := range []core.Action{core.ActionBoxExec, core.ActionBoxFiles} {
			err = h.authz.Check(ctx, p, a, core.Environment(s.box.Environment, s.box.ID))
			if err != nil {
				writeError(w, err)

				return
			}
		}

		// "TTL is only extended" (paths./v2/sandboxes/{sandboxID}/connect).
		err = h.extend(ctx, p, s, time.Duration(timeout)*time.Second, false)
		if err != nil {
			writeError(w, err)

			return
		}

		resp, err := h.connected(ctx, p, s)
		if err != nil {
			writeError(w, err)

			return
		}

		// 200: the sandbox was already running. 201 (resumed) never
		// happens.
		writeJSON(w, http.StatusOK, resp)
	}
}

// extend records activity and makes the box live at least d from now. With
// exact, a d shorter than the current idle limit is set as well (set
// timeout); otherwise the limit only grows (connect, refresh).
func (h *handler) extend(ctx context.Context, p *core.Principal, s *sandbox, d time.Duration, exact bool) error {
	err := h.store.Touch(ctx, p.OwnerKey, core.RecordBox, s.box.ID, h.now())
	if err != nil {
		return fmt.Errorf("e2b: touch sandbox: %w", err)
	}

	cur := s.box.IdleTimeout
	if d <= 0 || d == cur || (!exact && d <= cur) {
		return nil
	}

	// The box capability caps d by the environment's maximum, as it does
	// at creation.
	b, err := h.api.SetIdleTimeout(ctx, s.box.ID, d)
	if err != nil {
		return err //nolint:wrapcheck // an *core.Error for the caller
	}

	s.box = b

	return nil
}

func (h *handler) setTimeout(w http.ResponseWriter, r *http.Request) {
	fields, err := readFields(r, false)
	if err == nil {
		err = checkFields(fields, []string{"timeout"}, nil)
	}

	var timeout int64

	if err == nil {
		var set bool

		timeout, set, err = intField(fields, "timeout")
		if err == nil && (!set || timeout < 1) {
			err = core.Invalid("timeout must be at least 1 second")
		}
	}

	if err != nil {
		writeError(w, err)

		return
	}

	h.extendAndAnswer(w, r, time.Duration(timeout)*time.Second, true)
}

// maxRefresh is the largest refresh duration
// (components.schemas.SandboxRefreshRequest.duration).
const maxRefresh = 3600

func (h *handler) refresh(w http.ResponseWriter, r *http.Request) {
	fields, err := readFields(r, true)
	if err == nil {
		err = checkFields(fields, []string{"duration"}, nil)
	}

	var d int64

	if err == nil {
		d, _, err = intField(fields, "duration")
		if err == nil && (d < 0 || d > maxRefresh) {
			err = core.Invalid("duration must be 0 to %d seconds", maxRefresh)
		}
	}

	if err != nil {
		writeError(w, err)

		return
	}

	h.extendAndAnswer(w, r, time.Duration(d)*time.Second, false)
}

func (h *handler) extendAndAnswer(w http.ResponseWriter, r *http.Request, d time.Duration, exact bool) {
	p, s, err := h.lookup(r)
	if err == nil {
		err = h.extend(r.Context(), p, s, d, exact)
	}

	if err != nil {
		writeError(w, err)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// Listing.

// maxLimit is paginationLimit's default and maximum.
const maxLimit = 100

// listFilter is the query of GET /v2/sandboxes.
type listFilter struct {
	metadata     map[string]string
	wantRunning  bool
	template     string
	startedAfter time.Time
	asc          bool
	limit        int
	after        *cursor
}

func (h *handler) listV1(w http.ResponseWriter, r *http.Request) {
	meta, err := parseMetadataQuery(r.URL.Query().Get("metadata"))
	if err != nil {
		writeError(w, err)

		return
	}

	items, _, _, err := h.list(r, listFilter{metadata: meta, wantRunning: true})
	if err != nil {
		writeError(w, err)

		return
	}

	writeJSON(w, http.StatusOK, items)
}

func (h *handler) listV2(w http.ResponseWriter, r *http.Request) {
	f, err := parseListQuery(r.URL.Query())
	if err != nil {
		writeError(w, err)

		return
	}

	items, total, next, err := h.list(r, f)
	if err != nil {
		writeError(w, err)

		return
	}

	// Headers of paths./v2/sandboxes.get.responses.200.
	if next != "" {
		w.Header().Set("X-Next-Token", next)
	}

	if f.wantRunning {
		w.Header().Set("X-Total-Running", strconv.Itoa(total))
	}

	writeJSON(w, http.StatusOK, items)
}

func parseListQuery(q url.Values) (listFilter, error) {
	f := listFilter{wantRunning: true, limit: maxLimit}

	var err error

	f.metadata, err = parseMetadataQuery(q.Get("metadata"))
	if err != nil {
		return f, err
	}

	if s := q.Get("state"); s != "" {
		f.wantRunning = false

		for v := range strings.SplitSeq(s, ",") {
			switch v {
			case stateRunning:
				f.wantRunning = true
			case "paused":
			default:
				return f, core.Invalid("state must be running or paused")
			}
		}
	}

	switch q.Get("order") {
	case "", "desc":
	case "asc":
		f.asc = true
	default:
		return f, core.Invalid("order must be asc or desc")
	}

	if s := q.Get("startedAfter"); s != "" {
		f.startedAfter, err = time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return f, core.Invalid("startedAfter must be an RFC 3339 date-time")
		}
	}

	f.template = q.Get("template")

	if s := q.Get("limit"); s != "" {
		f.limit, err = strconv.Atoi(s)
		if err != nil || f.limit < 1 || f.limit > maxLimit {
			return f, core.Invalid("limit must be 1 to %d", maxLimit)
		}
	}

	if s := q.Get("nextToken"); s != "" {
		f.after, err = parseCursor(s)
		if err != nil {
			return f, err
		}
	}

	return f, nil
}

// parseMetadataQuery decodes the metadata filter "k=v&k2=v2" in which each
// key and value is URL-encoded once more
// (paths./v2/sandboxes.get.parameters.metadata; the SDK encodes each part
// with encodeURIComponent before building the query string:
// reference/sources/e2b/js-sdk/sandbox_sandboxApi.ts, SandboxPaginator).
func parseMetadataQuery(s string) (map[string]string, error) {
	if s == "" {
		return nil, nil
	}

	q, err := url.ParseQuery(s)
	if err != nil {
		return nil, core.Invalid("metadata must be a query string such as user=abc&app=prod")
	}

	out := make(map[string]string, len(q))

	for k, vs := range q {
		key, err1 := url.PathUnescape(k)
		val, err2 := url.PathUnescape(vs[len(vs)-1])

		if err1 != nil || err2 != nil {
			return nil, core.Invalid("metadata keys and values must be URL-encoded")
		}

		out[key] = val
	}

	return out, nil
}

// cursor is the position after which the next page starts.
type cursor struct {
	started time.Time
	id      string
}

func (c cursor) String() string {
	return base64.RawURLEncoding.EncodeToString(
		[]byte(strconv.FormatInt(c.started.UnixNano(), 10) + ":" + c.id))
}

func parseCursor(s string) (*cursor, error) {
	bad := core.Invalid("nextToken is not valid")

	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, bad
	}

	ns, id, ok := strings.Cut(string(raw), ":")

	n, err := strconv.ParseInt(ns, 10, 64)
	if !ok || err != nil || id == "" {
		return nil, bad
	}

	return &cursor{started: time.Unix(0, n), id: id}, nil
}

// before reports whether a comes before b in the listing order.
func before(a, b cursor, asc bool) bool {
	if !a.started.Equal(b.started) {
		return a.started.Before(b.started) == asc
	}

	if a.id == b.id {
		return false
	}

	return (a.id < b.id) == asc
}

// list returns one page of the principal's sandboxes, the number that
// matched before paging, and the token of the next page.
func (h *handler) list(r *http.Request, f listFilter) ([]listedJSON, int, string, error) {
	ctx := r.Context()
	p, _ := core.PrincipalFrom(ctx)

	items := []listedJSON{}

	if !f.wantRunning {
		// Nothing is ever paused.
		return items, 0, "", nil
	}

	boxes, err := h.api.List(ctx)
	if err != nil {
		return nil, 0, "", err //nolint:wrapcheck // an *core.Error for the caller
	}

	var matched []*sandbox

	for _, b := range boxes {
		s, ok, err := h.view(ctx, p, b)
		if err != nil {
			return nil, 0, "", err
		}

		if ok && f.matches(s) {
			matched = append(matched, s)
		}
	}

	slices.SortFunc(matched, func(a, b *sandbox) int {
		ca, cb := cursorOf(a), cursorOf(b)
		switch {
		case before(ca, cb, f.asc):
			return -1
		case before(cb, ca, f.asc):
			return 1
		}

		return 0
	})

	page := matched
	if f.after != nil {
		i := slices.IndexFunc(page, func(s *sandbox) bool { return before(*f.after, cursorOf(s), f.asc) })
		if i < 0 {
			i = len(page)
		}

		page = page[i:]
	}

	next := ""

	if f.limit > 0 && len(page) > f.limit {
		page = page[:f.limit]
		next = cursorOf(page[len(page)-1]).String()
	}

	for _, s := range page {
		items = append(items, h.listed(s))
	}

	return items, len(matched), next, nil
}

func cursorOf(s *sandbox) cursor { return cursor{started: s.box.CreatedAt, id: s.box.ID} }

func (f *listFilter) matches(s *sandbox) bool {
	if f.template != "" && f.template != s.template {
		return false
	}

	if !f.startedAfter.IsZero() && s.box.CreatedAt.Before(f.startedAfter) {
		return false
	}

	for k, v := range f.metadata {
		if got, ok := s.metadata[k]; !ok || got != v {
			return false
		}
	}

	return true
}

package e2b

import (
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

// DataPlane serves the sandbox hosts for clients of the E2B SDKs, which
// authenticate with the per-sandbox tokens of create and connect instead of
// a JWT per request:
//
//   - Envd: https://49983-<sandbox id>.<sandbox domain>, envd's interface,
//     with the envd access token in X-Access-Token.
//   - Traffic: a port the environment declares, with the traffic access
//     token in e2b-traffic-access-token.
//
// Either way the request then runs as the principal that obtained the token
// (Grant), through the same box.API calls and so the same authorization,
// ownership and audit as a request with that principal's JWT. A token gives
// nothing its principal does not have:
//
//   - The envd token reaches the daemon only through box.API.Daemon. That
//     lets through the process service (box:exec) and the filesystem service
//     and /files (box:files), each authorized per request, and /health. The
//     daemon's interactive shell (/shell) and its initialisation (/init) are
//     not forwarded; a process on a terminal needs box:shell as well.
//   - The daemon confines file paths to the workspace of the box, exactly as
//     for agentbox's own file operations, plus what the image names as extra
//     file roots (read and remove a regular file; images/base/README.md);
//     commands see the whole box, as box:exec always does.
//   - A command started here runs on when its caller disconnects, as with
//     envd (the daemon target marks the request; boxd 0.4.0). It still ends
//     at its timeout, by a signal, or with the box.
//   - The daemon port is reachable in no other way: not as a port of
//     box.API.Port, not with a traffic token, not with a ticket or a JWT.
//   - Neither token travels to the box, and neither is logged.
type DataPlane struct {
	cfg    *config.Config
	api    box.API
	tokens *Tokens
	hosts  config.HostPattern
	log    *slog.Logger
}

// NewDataPlane returns the data plane over the box API and the store that
// holds the token digests (the same store as NewHandler's).
func NewDataPlane(cfg *config.Config, api box.API, store core.Store) *DataPlane {
	return &DataPlane{
		cfg:    cfg,
		api:    api,
		tokens: NewTokens(cfg, store),
		hosts:  config.DomainHosts(cfg.Server.SandboxDomain),
		log:    slog.Default(),
	}
}

// IsEnvd reports whether a request is addressed to envd of some sandbox:
// its host is <EnvdPort>-<sandbox id>.<sandbox domain>. Such a request
// belongs to Envd and to nothing else. EnvdPort can never be a declared port
// of an environment: AgentCore only exposes ports 8000 to 12000
// (images/base/README.md, allowedPorts).
func (d *DataPlane) IsEnvd(r *http.Request) bool {
	port, _, ok := d.hosts.Parse(r.Host)

	return ok && port == EnvdPort
}

// HasTrafficToken reports whether a request presents a traffic access
// token, and so belongs to Traffic.
func HasTrafficToken(r *http.Request) bool {
	return len(r.Header.Values(HeaderTrafficToken)) > 0
}

// oneHeader returns the single value of a header, or "" when the header is
// absent or repeated.
func oneHeader(r *http.Request, name string) string {
	v := r.Header.Values(name)
	if len(v) != 1 {
		return ""
	}

	return v[0]
}

// sandboxGone is the answer for a sandbox that has ended. The SDKs take a
// 502 whose message says the sandbox "was not found" as "not running"
// (python-sdk e2b/exceptions.py, SANDBOX_NOT_FOUND_MESSAGE; js-sdk likewise);
// E2B's own proxy answers so.
func sandboxGone(sandboxID string) (int, string) {
	return http.StatusBadGateway, "The sandbox " + sandboxID + " was not found"
}

// connectPath reports whether a path is a Connect procedure (/pkg.Service/Method).
func connectPath(path string) bool {
	service, method, ok := strings.Cut(strings.TrimPrefix(path, "/"), "/")

	return ok && strings.Contains(service, ".") && method != "" && !strings.Contains(method, "/")
}

// connectCode is the Connect error code of an HTTP status the data plane
// answers itself.
func connectCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_argument"
	case http.StatusUnauthorized:
		return "unauthenticated"
	case http.StatusForbidden:
		return "permission_denied"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusTooManyRequests:
		return "resource_exhausted"
	case http.StatusNotImplemented:
		return "unimplemented"
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "unavailable"
	}

	return "internal"
}

// writeEnvdError answers in the form the SDK expects on the path: a Connect
// error ({"code": "<name>", "message"}) for a procedure, envd's API error
// ({"code": <status>, "message"}) for everything else.
func writeEnvdError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	if connectPath(r.URL.Path) {
		writeJSON(w, status, map[string]string{"code": connectCode(status), "message": msg})

		return
	}

	writeJSONError(w, status, msg)
}

// fail answers a core error on the envd host.
func (d *DataPlane) fail(w http.ResponseWriter, r *http.Request, sandboxID string, err error) {
	e := core.AsError(err)

	switch e.Code { //nolint:exhaustive // the other codes keep their status
	case core.CodeNotFound:
		// From Tokens.Verify with a good token, or from the box API for the
		// token's own principal: the sandbox ended.
		status, msg := sandboxGone(sandboxID)
		writeEnvdError(w, r, status, msg)

		return
	case core.CodeUnauthenticated:
		w.Header().Set("WWW-Authenticate", `X-Access-Token realm="sandbox"`)
	}

	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((e.RetryAfter+time.Second-1)/time.Second)))
	}

	writeEnvdError(w, r, e.HTTPStatus(), e.Message)
}

// Envd returns the handler of the envd hosts. Route to it every request for
// which IsEnvd is true, and no other.
func (d *DataPlane) Envd() http.Handler {
	return http.HandlerFunc(d.serveEnvd)
}

func (d *DataPlane) serveEnvd(w http.ResponseWriter, r *http.Request) {
	port, sandboxID, ok := d.hosts.Parse(r.Host)
	if !ok || port != EnvdPort || !d.cfg.E2B.Enabled {
		writeJSONError(w, http.StatusNotFound, "not found")

		return
	}

	ctx := r.Context()

	token := oneHeader(r, HeaderAccessToken)
	if token == "" {
		if r.URL.Query().Has("signature") {
			writeEnvdError(w, r, http.StatusNotImplemented, "signed file URLs are outside the agentbox E2B subset")

			return
		}

		d.fail(w, r, sandboxID, core.Unauthenticated("a sandbox access token is required"))

		return
	}

	grant, err := d.tokens.Verify(ctx, PurposeEnvd, sandboxID, token)
	if err != nil {
		d.fail(w, r, sandboxID, err)

		return
	}

	action, ok := box.DaemonAction(r.URL.Path)
	if !ok {
		path := r.URL.Path
		if len(path) > 200 {
			path = path[:200] + "..."
		}

		writeEnvdError(w, r, http.StatusNotImplemented, r.Method+" "+path+" is outside the agentbox E2B subset")

		return
	}

	if action == "" {
		// The health check: any daemon target carries it. The token was
		// issued to a principal allowed box:exec.
		action = core.ActionBoxExec
	}

	ctx = core.WithPrincipal(ctx, grant.Principal)

	target, err := d.api.Daemon(ctx, sandboxID, action)
	if err != nil {
		d.fail(w, r, sandboxID, d.orGone(r, grant.Principal, sandboxID, err))

		return
	}

	base, err := url.Parse(target.BaseURL)
	if err != nil || base.Host == "" {
		d.log.ErrorContext(ctx, "e2b: invalid daemon target", "box_id", sandboxID)
		d.fail(w, r, sandboxID, core.Internal(err))

		return
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(base)
			stripSandboxCredentials(pr.Out.Header)
		},
		Transport:     target.Transport,
		FlushInterval: -1, // process output passes as it is produced
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, perr error) {
			var ce *core.Error
			if errors.As(perr, &ce) && ce.Code == core.CodeUnsupported {
				// The box ended while the request was on its way.
				status, msg := sandboxGone(sandboxID)
				writeEnvdError(w, r, status, msg)

				return
			}

			d.log.WarnContext(ctx, "e2b: daemon did not answer", "box_id", sandboxID, "error", redactURL(perr))
			writeEnvdError(w, r, http.StatusBadGateway, "the sandbox did not answer")
		},
	}

	proxy.ServeHTTP(w, r.WithContext(ctx))
}

// orGone turns an error of the box API into NotFound when the sandbox is no
// longer running, so that the SDK is told what happened rather than that an
// operation is unsupported.
func (d *DataPlane) orGone(r *http.Request, p *core.Principal, sandboxID string, err error) error {
	if core.IsCode(err, core.CodeUnavailable) || core.IsCode(err, core.CodeForbidden) {
		return err
	}

	b, gerr := d.api.Get(core.WithPrincipal(r.Context(), p), sandboxID)
	if core.IsCode(gerr, core.CodeNotFound) || (gerr == nil && b.State != core.StateReady) {
		return core.NotFound("sandbox")
	}

	return err
}

// stripSandboxCredentials removes from a request on its way to a box what
// authenticated or addressed it at agentbox: both sandbox tokens, the
// Authorization header (the SDK puts the envd user there; the daemon has one
// user) and the SDK's routing headers.
func stripSandboxCredentials(h http.Header) {
	for _, name := range []string{
		HeaderAccessToken, HeaderTrafficToken, "Authorization", "Proxy-Authorization",
		"E2b-Sandbox-Id", "E2b-Sandbox-Port",
	} {
		h.Del(name)
	}
}

// redactURL is the text of an upstream error without the address it names.
func redactURL(err error) string {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return uerr.Op + ": " + uerr.Err.Error()
	}

	if err == nil {
		return ""
	}

	return err.Error()
}

// Traffic returns the handler of a request that presents a traffic access
// token (HasTrafficToken). It checks the token for the sandbox and the port
// of the host, then hands the request to ports, the handler of the sandbox
// hosts without any other authentication in front of it, as the token's
// principal: ports authorizes it through box.API.Port like a request with
// that principal's JWT. A bad token is refused, never ignored.
func (d *DataPlane) Traffic(ports http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		port, sandboxID, ok := d.hosts.Parse(r.Host)
		if !ok || port == EnvdPort || !d.cfg.E2B.Enabled {
			writeJSONError(w, http.StatusNotFound, "not found")

			return
		}

		grant, err := d.tokens.Verify(r.Context(), PurposeTraffic, sandboxID, oneHeader(r, HeaderTrafficToken))
		if err != nil {
			e := core.AsError(err)
			if e.Code == core.CodeNotFound {
				status, msg := sandboxGone(sandboxID)
				writeJSONError(w, status, msg)

				return
			}

			writeError(w, err)

			return
		}

		out := r.Clone(core.WithPrincipal(r.Context(), grant.Principal))
		stripSandboxCredentials(out.Header)

		ports.ServeHTTP(w, out)
	})
}

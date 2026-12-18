package e2b

import (
	"fmt"
	"net/http"
	"strings"
)

// Route is one row of the declared subset: a method and a path of the E2B
// control plane, and what agentbox answers. The list below is the single
// source of the subset: the handler serves exactly its implemented rows, the
// tests check it against every route of the saved OpenAPI document, and
// docs/e2b-subset.md is rendered from it.
type Route struct {
	// Method is an HTTP method, or "*" for every method.
	Method string
	// Path is an OpenAPI path template. A trailing "/**" matches the prefix
	// and everything below it.
	Path string
	// Status is the success status of an implemented route, or 501.
	Status int
	// Note says what the route does in agentbox, or why it is outside.
	Note string
}

// Implemented reports whether agentbox serves the route.
func (r Route) Implemented() bool { return r.Status != http.StatusNotImplemented }

// Matches reports whether the row covers method and the OpenAPI path
// template path.
func (r Route) Matches(method, path string) bool {
	if r.Method != "*" && r.Method != method {
		return false
	}

	if prefix, ok := strings.CutSuffix(r.Path, "/**"); ok {
		return path == prefix || strings.HasPrefix(path, prefix+"/")
	}

	return r.Path == path
}

// Routes is the declared subset. Paths, methods and success statuses are
// those of reference/sources/e2b/spec/openapi.yml; the routes the SDK calls
// are in reference/sources/e2b/js-sdk/sandbox_sandboxApi.ts.
var Routes = []Route{
	// Implemented: the lifecycle rows of docs/e2b-compat-evaluation.zh.md
	// §4.3 marked as possible.
	{http.MethodPost, "/v2/sandboxes", http.StatusCreated,
		"Create. `templateID` selects an environment through `e2b.templates`; `timeout` is the idle limit " +
			"(activity extends it); `envVars` are the environment of every process in the sandbox (names " +
			"`[A-Za-z_][A-Za-z0-9_]*`, at most 64 and 32 KiB in all); `metadata` is kept; `Idempotency-Key` " +
			"becomes the box name. Any other field that is set answers 501, including `cpuCount`, `memoryMB`, " +
			"`network`, `autoPause`."},
	{http.MethodPost, "/sandboxes", http.StatusCreated, "Create (deprecated form), as `POST /v2/sandboxes`."},
	{http.MethodGet, "/v2/sandboxes", http.StatusOK,
		"List the caller's running sandboxes. Filters `metadata`, `state`, `template`, `startedAfter`; " +
			"`order`, `limit`, `nextToken`."},
	{http.MethodGet, "/sandboxes", http.StatusOK, "List (deprecated form), filter `metadata`."},
	{http.MethodGet, "/sandboxes/{sandboxID}", http.StatusOK,
		"Details. Another principal's sandbox is 404. No access token is returned."},
	{http.MethodDelete, "/sandboxes/{sandboxID}", http.StatusNoContent, "Kill: stops the box."},
	{http.MethodPost, "/v2/sandboxes/{sandboxID}/connect", http.StatusOK,
		"Connect to a running sandbox: issues new data-plane tokens; `timeout` only extends. " +
			"Never 201: nothing is ever paused."},
	{http.MethodPost, "/sandboxes/{sandboxID}/connect", http.StatusOK, "Connect (deprecated form)."},
	{http.MethodPost, "/sandboxes/{sandboxID}/timeout", http.StatusNoContent,
		"Set the idle limit to `timeout` seconds from now, shorter or longer. A value above the environment's " +
			"maximum is lowered to it; the absolute lifetime of the sandbox does not change."},
	{http.MethodPost, "/sandboxes/{sandboxID}/refreshes", http.StatusNoContent,
		"Keep alive: records activity, and extends the idle limit to `duration` when that is longer."},

	// Outside the subset (docs/e2b-compat-evaluation.zh.md §4.3, §6.3).
	{http.MethodPost, "/sandboxes/{sandboxID}/pause", http.StatusNotImplemented, "No pause: Runtime keeps no memory."},
	{http.MethodPost, "/sandboxes/{sandboxID}/resume", http.StatusNotImplemented, "No pause, so no resume."},
	{http.MethodPost, "/sandboxes/{sandboxID}/fork", http.StatusNotImplemented, "No fork."},
	{http.MethodPost, "/sandboxes/{sandboxID}/snapshots", http.StatusNotImplemented, "No snapshots."},
	{http.MethodGet, "/snapshots", http.StatusNotImplemented, "No snapshots."},
	{http.MethodPut, "/sandboxes/{sandboxID}/paused-retention", http.StatusNotImplemented, "No pause."},
	{http.MethodPut, "/sandboxes/{sandboxID}/network", http.StatusNotImplemented,
		"The network is a property of the environment."},
	{http.MethodGet, "/sandboxes/{sandboxID}/metrics", http.StatusNotImplemented, "No metrics."},
	{http.MethodGet, "/sandboxes/metrics", http.StatusNotImplemented, "No metrics."},
	{http.MethodGet, "/sandboxes/{sandboxID}/logs", http.StatusNotImplemented, "No sandbox logs."},
	{http.MethodGet, "/v2/sandboxes/{sandboxID}/logs", http.StatusNotImplemented, "No sandbox logs."},
	{"*", "/templates/**", http.StatusNotImplemented,
		"Templates are admin-defined environments; no template API or build."},
	{"*", "/v2/templates/**", http.StatusNotImplemented, "As `/templates`."},
	{"*", "/v3/templates/**", http.StatusNotImplemented, "As `/templates`."},
	{"*", "/default-templates/**", http.StatusNotImplemented, "As `/templates`."},
	{"*", "/volumes/**", http.StatusNotImplemented, "No volumes."},
	{"*", "/secrets/**", http.StatusNotImplemented, "No secrets."},
	{"*", "/api-keys/**", http.StatusNotImplemented, "agentbox issues no API keys; identity is a JWT."},
	{"*", "/events/**", http.StatusNotImplemented, "No events or webhooks."},
	{"*", "/teams/**", http.StatusNotImplemented, "No teams; ownership comes from the token."},
	{"*", "/health/**", http.StatusNotImplemented, "Not served on the E2B host; use agentbox's own health checks."},
	{"*", "/unstable/**", http.StatusNotImplemented, "Unstable E2B APIs are not followed."},
	{"*", "/admin/**", http.StatusNotImplemented, "E2B operator API."},
	{"*", "/nodes/**", http.StatusNotImplemented, "E2B operator API."},
	{"*", "/clusters/**", http.StatusNotImplemented, "E2B operator API."},
	{"*", "/**", http.StatusNotImplemented, "Anything else, including routes newer than the saved OpenAPI document."},
}

// DataPlaneRoute is one row of the data plane part of the subset.
type DataPlaneRoute struct {
	// Request is a method and a path, or a description of several.
	Request     string
	Implemented bool
	Note        string
}

// DataPlaneRoutes is what the data plane host answers. The handler serves
// the paths box.DaemonAction knows and answers 501 for every other one; the
// daemon decides within its services
// (images/base/README.md, "The box protocol").
var DataPlaneRoutes = []DataPlaneRoute{
	{"GET /health", true, "204 while the sandbox runs."},
	{"POST /process.Process/Start", true,
		"Run a command and stream its output (`commands.run`, also in the background). Needs `box:exec`. " +
			"With `pty` it runs on a terminal, which also needs `box:shell`."},
	{"POST /process.Process/{List,SendInput,SendSignal,CloseStdin,Update}", true,
		"`commands.list`, `send_stdin`, `kill`, `close_stdin`, terminal resize. Needs `box:exec`."},
	{"POST /process.Process/{Connect,StreamInput}", false,
		"Answered by the daemon as Connect `unimplemented`: a command cannot be re-attached to (see below " +
			"for how long it runs)."},
	{"GET /files, POST /files", true,
		"`files.read`, `files.write` (octet-stream and multipart). Needs `box:files`. Not with `signature`: " +
			"signed file URLs are 501, because agentbox keeps no token to check one against."},
	{"POST /filesystem.Filesystem/{Stat,ListDir,MakeDir,Move,Remove}", true,
		"`files.exists`, `get_info`, `list`, `make_dir`, `rename`, `remove`. Needs `box:files`."},
	{"POST /filesystem.Filesystem/{WatchDir,CreateWatcher,GetWatcherEvents,RemoveWatcher}", false,
		"Answered by the daemon as Connect `unimplemented`: no directory watchers."},
	{"POST /init, GET /envs, GET /metrics, anything else", false,
		"envd's `/init` is the orchestrator's call in E2B and agentbox's own here; it is never forwarded."},
}

// RouteFor returns the first row that covers method and path template.
func RouteFor(method, path string) Route {
	for _, r := range Routes {
		if r.Matches(method, path) {
			return r
		}
	}

	// Unreachable: the last row covers everything.
	return Route{Method: "*", Path: "/**", Status: http.StatusNotImplemented}
}

// SubsetMarkdown renders Routes as docs/e2b-subset.md.
func SubsetMarkdown() string {
	var b strings.Builder

	b.WriteString("# agentbox E2B subset\n\n")
	b.WriteString("Generated from `backend/internal/entry/e2b/routes.go` by its tests " +
		"(`AGENTBOX_UPDATE_DOCS=1 go test ./internal/entry/e2b/`); do not edit by hand.\n\n")
	b.WriteString("The E2B compatibility layer is a declared subset of the E2B control plane " +
		"(`https://api.<sandbox domain>`), off by default (`e2b.enabled`). It is not agentbox's primary " +
		"protocol. Every route not implemented below answers `501` with " +
		"`{\"code\": 501, \"message\": \"... is outside the agentbox E2B subset\"}`. " +
		"Design: `docs/e2b-compat-evaluation.zh.md`. Paths are those of the E2B OpenAPI document " +
		"saved in `reference/sources/e2b/spec/openapi.yml`.\n\n")
	b.WriteString("Authentication is an agentbox access token (a JWT) in `Authorization: Bearer`, " +
		"set through the SDK's API headers. A JWT placed in the SDK's API key (`X-API-Key`) is accepted " +
		"and verified the same way; an E2B API key is not. Sandboxes are agentbox boxes: " +
		"another principal's sandbox is `404`.\n\n")
	b.WriteString("| Route | Status | Note |\n|---|---|---|\n")

	for _, r := range Routes {
		status := fmt.Sprintf("%d", r.Status)
		if r.Implemented() {
			status += " (implemented)"
		}

		fmt.Fprintf(&b, "| `%s %s` | %s | %s |\n", r.Method, r.Path, status, r.Note)
	}

	b.WriteString("\n## Data plane\n\n")
	b.WriteString("The data plane is envd's interface at `https://49983-<sandbox id>.<sandbox domain>`, served by " +
		"agentbox and forwarded to the daemon (`boxd`) of the sandbox's box. Create and connect return the " +
		"`envdAccessToken` the SDK sends in `X-Access-Token` and, for environments that declare ports, a " +
		"`trafficAccessToken` for the header `e2b-traffic-access-token` on " +
		"`https://<port>-<sandbox id>.<sandbox domain>`. Both are bearer capabilities bound to one sandbox, " +
		"valid until the sandbox ends or the access token that obtained them expires, whichever is first; " +
		"reconnect for new ones. A request for a sandbox that has ended answers `502` with the message " +
		"`The sandbox ... was not found`, which the SDKs read as \"not running\".\n\n")
	b.WriteString("| Request | Status | Note |\n|---|---|---|\n")

	for _, r := range DataPlaneRoutes {
		status := "implemented"
		if !r.Implemented {
			status = "not implemented"
		}

		fmt.Fprintf(&b, "| `%s` | %s | %s |\n", r.Request, status, r.Note)
	}

	b.WriteString("\nFile paths are confined to the workspace of the box (`/workspace` in the base image): a " +
		"relative path is taken from it, an absolute path outside it is refused. An image may name extra " +
		"directories (`BOXD_EXTRA_FILE_ROOTS`; the desktop image names `/tmp`) in which a regular file can be " +
		"read and removed, and nothing else. Every process runs as the one " +
		"user of the image; the SDK's `user` option is ignored. Set `e2b.envd_version` to `0.5.7` for images " +
		"built from `images/base` 0.3.0 or later: the SDKs then use what the daemon serves (the `stdin` flag, " +
		"closing stdin, octet-stream uploads) and nothing newer.\n\n" +
		"A command started through this entrance has envd's lifetime (boxd 0.4.0 and later): it runs on when " +
		"the SDK disconnects from it (a background command), without its output, and ends at the command's " +
		"`timeout`, by `kill`, or with the sandbox. It cannot be re-attached to. A command on a terminal, and " +
		"every command with an older image, ends when its call does.\n")

	return b.String()
}

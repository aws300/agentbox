// Package boxd is the in-box daemon of agentbox's base image for Amazon
// Bedrock AgentCore Runtime v2.
//
// It serves two listeners:
//
//   - The Runtime container contract (default port 8080): GET /ping and
//     POST /invocations. /ping answers HealthyBusy while a process or a shell
//     is running, which keeps the runtime session from being reaped as idle.
//     /invocations is a repeatable initialisation. POST /warmup is the
//     optional build warmup hook of platform version V2.
//   - The box protocol (default port 8000, which must be one of the runtime's
//     allowedPorts): a subset of E2B's envd interface (the process and
//     filesystem Connect services and /files, from spec/envd), GET /health,
//     POST /init (envd's initialisation, reduced to the environment
//     variables of the box), and GET /shell, an interactive terminal over
//     WebSocket.
//
// boxd authenticates nothing itself: the box protocol is only reachable
// through the runtime's session endpoint, where AgentCore requires SigV4 or a
// JWT on every request. The file interfaces are confined to the workspace
// root; a path that leaves it, directly or through a symbolic link, is
// refused. An image may name extra roots (Config.ExtraRoots) in which a
// regular file can be read and removed, and nothing more.
package boxd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/aws300/agentbox/images/base/gen/filesystem/filesystemconnect"
	"github.com/aws300/agentbox/images/base/gen/process/processconnect"
	"github.com/aws300/agentbox/images/base/internal/initwire"
)

// IdentityHeader is the request header in which agentbox may hand the box a
// short-lived token describing the caller, when the environment turns
// pass_identity on. boxd exposes it to the process it starts as the
// environment variable IdentityEnv and keeps no copy.
const (
	IdentityHeader = "X-Amzn-Bedrock-AgentCore-Runtime-Custom-Agentbox-Identity"
	IdentityEnv    = "AGENTBOX_IDENTITY_TOKEN"
)

// Version is reported by /health and /invocations.
const Version = "0.8.0"

// SessionHeader carries, on a request of the box protocol, the session the
// caller believes it is talking to: the value it gave in the initialisation
// ({"action":"init","session":"..."} to /invocations). A request whose value
// is not the one this daemon was initialised with is answered 410 with
// ErrorHeader set to ErrorSessionMismatch.
//
// AgentCore starts a new, empty session under the address of one that has
// ended (an idle timeout, a replaced microVM), and a daemon restored from the
// runtime's snapshot has never been initialised. Without this check the
// caller would silently continue in an empty box. A request without the
// header is not checked.
const (
	SessionHeader        = "X-Boxd-Session"
	ErrorHeader          = "X-Boxd-Error"
	ErrorSessionMismatch = "session-mismatch"
	// ErrorFlushed is the value of ErrorHeader, with status 410, on every
	// request of the box protocol once the box was told to write its
	// workspace out (the action "workspace-flush"): the box has ended.
	ErrorFlushed = "workspace-flushed"
)

// NoTerminalHeader, when a request of the box protocol carries it, forbids
// that request to start anything on a terminal: process.Process/Start with a
// pty and GET /shell answer "permission denied". agentbox sets it for a
// caller its policy allows to run commands but not to open a shell; boxd
// itself knows no callers.
const NoTerminalHeader = "X-Boxd-No-Terminal"

// DetachHeader, when a process.Process/Start request carries it, gives the
// process envd's lifetime: it runs on when the caller disconnects and ends
// at the request's deadline, by a signal, or with the daemon (see Start).
// agentbox sets it for requests of its E2B entrance, whose SDKs start a
// background command and disconnect from it; boxd itself knows no callers.
// It has no effect on a process on a terminal.
const DetachHeader = "X-Boxd-Detach"

// ExtraRootsEnv names the environment variable of Config.ExtraRoots.
const ExtraRootsEnv = "BOXD_EXTRA_FILE_ROOTS"

// Config configures a Daemon.
type Config struct {
	// Root is the workspace: the default working directory and the only
	// directory the file interfaces reach. Default "/workspace".
	Root string
	// ExtraRoots are directories outside the workspace in which the file
	// interfaces may read a regular file (GET /files) and remove one
	// (Filesystem/Remove), and nothing else. Default: none. See openExtraRoots
	// for what may be named.
	ExtraRoots []string
	// Shell is the interactive shell. Default: $SHELL, /bin/bash, /bin/sh.
	Shell string
	// Warmup is a shell command that the build warmup hook runs once, while
	// AgentCore prepares the runtime: it should do what a session does
	// first, so that the files a session reads are fast from its start (see
	// handleWarmup). Empty: the hook does nothing.
	Warmup string
	// Init is the connection to boxd-init, process 1 of the image, which
	// mounts a workspace for the box (workspace.go). Nil: boxd runs without
	// it, and an initialisation that asks for a workspace is refused.
	Init InitClient
	// Logf logs a line. Default: discard.
	Logf func(format string, args ...any)
	// CodeOutputLimit is how many bytes of output of one cell of POST /code
	// are passed on. Default DefaultCodeOutputLimit.
	CodeOutputLimit int
}

// Daemon is the state of boxd: the workspace root and the running processes.
type Daemon struct {
	rootPath string
	// root is the open workspace. It is replaced once, when a workspace is
	// mounted over the directory (remount); read it with ws.
	root   atomic.Pointer[os.Root]
	init   InitClient
	initMu sync.Mutex
	extra  []extraRoot
	shell  string
	warmup string
	logf   func(format string, args ...any)

	busy       atomic.Int64
	mu         sync.Mutex
	procs      map[uint32]*proc
	lastStatus string
	lastChange time.Time
	// ended is set when a flush of the workspace was accepted: the box
	// takes no more work (flush.go).
	ended atomic.Bool
	// session is what the initialisation named; "" until then.
	session string
	// env are the environment variables of the box, set by POST /init.
	env map[string]string

	// code are the interpreter sessions (code.go).
	code            codeSessions
	codeOutputLimit int
}

// New opens the workspace root, creating it if needed.
func New(cfg Config) (*Daemon, error) {
	if cfg.Root == "" {
		cfg.Root = "/workspace"
	}

	abs, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("workspace root: %w", err)
	}

	err = os.MkdirAll(abs, 0o755)
	if err != nil {
		return nil, fmt.Errorf("workspace root: %w", err)
	}

	// The root itself may be a symbolic link (a mounted session storage);
	// everything below is confined to what it resolves to.
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("workspace root: %w", err)
	}

	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("workspace root: %w", err)
	}

	extra, err := openExtraRoots(cfg.ExtraRoots, abs)
	if err != nil {
		_ = root.Close()

		return nil, err
	}

	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}

	d := &Daemon{
		rootPath:   abs,
		init:       cfg.Init,
		extra:      extra,
		shell:      pickShell(cfg.Shell),
		warmup:     cfg.Warmup,
		logf:       cfg.Logf,
		procs:      map[uint32]*proc{},
		lastStatus: statusHealthy,
		lastChange: time.Now(),
		code:       codeSessions{turn: make(chan struct{}, 1), kernels: map[string]*kernel{}},

		codeOutputLimit: DefaultCodeOutputLimit,
	}

	if cfg.CodeOutputLimit > 0 {
		d.codeOutputLimit = cfg.CodeOutputLimit
	}
	d.root.Store(root)

	return d, nil
}

// ws is the open workspace root.
func (d *Daemon) ws() *os.Root { return d.root.Load() }

// Close ends the processes boxd started that still run and releases the
// roots.
func (d *Daemon) Close() error {
	d.killAll()

	for _, e := range d.extra {
		_ = e.root.Close()
	}

	err := d.ws().Close()
	if err != nil && !d.ended.Load() {
		return fmt.Errorf("close workspace root: %w", err)
	}

	return nil
}

func pickShell(configured string) string {
	for _, s := range []string{configured, os.Getenv("SHELL"), "/bin/bash", "/bin/sh"} {
		if s == "" {
			continue
		}

		if st, err := os.Stat(s); err == nil && !st.IsDir() {
			return s
		}
	}

	return "/bin/sh"
}

const (
	statusHealthy     = "Healthy"
	statusHealthyBusy = "HealthyBusy"
)

// ContractHandler serves the Runtime HTTP container contract: GET /ping and
// POST /invocations, and POST /warmup for the optional build warmup hook.
func (d *Daemon) ContractHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ping", d.handlePing)
	mux.HandleFunc("POST /invocations", d.handleInvocations)
	mux.HandleFunc("POST "+WarmupPath, d.handleWarmup)

	return mux
}

// BoxHandler serves the box protocol.
func (d *Daemon) BoxHandler() http.Handler {
	mux := http.NewServeMux()

	server := connect.NewServer()
	processconnect.RegisterProcessHandler(server, &processService{d: d})
	filesystemconnect.RegisterFilesystemHandler(server, &filesystemService{d: d})
	connecthttp.Mount(mux, server)

	mux.HandleFunc("GET /health", d.handleHealth)
	mux.HandleFunc("POST /init", d.handleInit)
	mux.HandleFunc("GET /files", d.handleDownload)
	mux.HandleFunc("POST /files", d.handleUpload)
	mux.HandleFunc("GET /shell", d.handleShell)
	mux.HandleFunc("POST /code", d.handleCode)

	return d.sameSession(mux)
}

// sameSession refuses a request that names another session than the one
// this daemon was initialised with (see SessionHeader).
func (d *Daemon) sameSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.ended.Load() {
			w.Header().Set(ErrorHeader, ErrorFlushed)
			writeJSON(w, http.StatusGone, map[string]any{
				"code": "failed_precondition", "message": "the box has ended: its workspace was written out",
			})

			return
		}

		if want := r.Header.Get(SessionHeader); want != "" {
			d.mu.Lock()
			have := d.session
			d.mu.Unlock()

			if want != have {
				w.Header().Set(ErrorHeader, ErrorSessionMismatch)
				writeJSON(w, http.StatusGone, map[string]any{
					"code": "failed_precondition", "message": "this is not the session the request was sent to",
				})

				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

// handlePing reports HealthyBusy while work is running. The time of the last
// update only moves when the status changes: a timestamp that advanced on
// every ping would keep an idle session alive until its maximum lifetime.
func (d *Daemon) handlePing(w http.ResponseWriter, _ *http.Request) {
	status := statusHealthy
	if d.busy.Load() > 0 {
		status = statusHealthyBusy
	}

	d.mu.Lock()
	if status != d.lastStatus {
		d.lastStatus = status
		d.lastChange = time.Now()
	}

	changed := d.lastChange
	d.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"status":              status,
		"time_of_last_update": changed.Unix(),
	})
}

// handleInvocations is the initialisation agentbox calls when it creates a
// box, and again on every retry: it must stay repeatable. A body
// {"action":"init","session":"<id>"} names the session (see SessionHeader).
// With a "workspace" member it also asks for the mount of the box's
// workspace, and with the action "workspace-refresh" it replaces the
// credentials of that mount (workspace.go), and with "workspace-flush" it
// ends the box and writes the mounted workspace out (flush.go). Anything else
// in the body is ignored.
func (d *Daemon) handleInvocations(w http.ResponseWriter, r *http.Request) {
	err := os.MkdirAll(d.rootPath, 0o755)
	if err != nil {
		d.logf("init: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"status": "error"})

		return
	}

	// The body is optional and need not be JSON. It may hold credentials:
	// it is overwritten before this returns.
	body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, maxInvocation))
	defer initwire.Wipe(body)

	var init struct {
		Action    string          `json:"action"`
		Session   string          `json:"session"`
		Workspace json.RawMessage `json:"workspace"`
		// TimeoutSeconds bounds a flush.
		TimeoutSeconds json.RawMessage `json:"timeoutSeconds"`
	}

	_ = json.Unmarshal(body, &init)
	defer initwire.Wipe(init.Workspace)

	if init.Action == actionFlush {
		d.handleFlush(w, r, init.Session, init.Workspace, init.TimeoutSeconds)

		return
	}

	state, werr := d.workspace(r.Context(), init.Action, init.Session, init.Workspace)
	if werr != nil {
		// Not initialised: the session is not recorded, so every request
		// of the box protocol that names it is refused (sameSession).
		//
		// The status is 200 all the same. AgentCore passes on the body of a
		// 200 only: any other status reaches the caller of
		// InvokeAgentRuntime as "424 RuntimeClientError: Received error
		// (<status>) from runtime", without the body and so without the
		// code (measured 2026-12-18).
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "error", "daemon": "boxd", "version": Version, "code": werr.Code, "message": werr.Message,
		})

		return
	}

	if init.Session != "" && init.Action != actionRefresh {
		d.mu.Lock()
		other := d.session != "" && d.session != init.Session
		d.session = init.Session
		d.mu.Unlock()

		// Another session is another box: nothing of the old one runs on.
		if other {
			d.killAll()
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":    "ready",
		"daemon":    "boxd",
		"version":   Version,
		"workdir":   d.rootPath,
		"workspace": state,
	})
}

// The build warmup hook of Runtime platform version V2. A runtime created
// with hooksConfiguration.build.warmup.action.httpPost.path = WarmupPath has
// it called twice while it is being prepared: with the type "memory" before
// the snapshot every session starts from, and with "disk" after it.
const (
	WarmupPath       = "/warmup"
	warmupTypeHeader = "X-Amzn-Bedrock-AgentCore-Runtime-Warmup-Type"
	// warmupLimit ends the warmup command before the 120 seconds the two
	// calls share run out, which would fail the creation of the runtime.
	warmupLimit = 100 * time.Second
)

// handleWarmup runs the configured warmup command on the "disk" call:
// sessions restore a snapshot whose files are slow on their first read, and
// AgentCore uses what is read during this call to make those files fast for
// new sessions. Nothing is kept in memory for sessions, so the "memory" call
// does nothing. A warmup that fails or runs out of time is logged and does
// not fail the runtime: it is an optimisation.
func (d *Daemon) handleWarmup(w http.ResponseWriter, r *http.Request) {
	kind := r.Header.Get(warmupTypeHeader)

	if kind == "disk" {
		d.warmupMount()
	}

	if kind == "disk" && d.warmup != "" {
		ctx, cancel := context.WithTimeout(r.Context(), warmupLimit)
		defer cancel()

		begin := time.Now()

		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", d.warmup)
		cmd.Dir = d.rootPath
		cmd.WaitDelay = 2 * time.Second

		var buf bytes.Buffer

		cmd.Stdout, cmd.Stderr = &buf, &buf

		err := startChild(cmd, cmd.Start)
		if err == nil {
			err = waitChild(cmd)
		}

		out := buf.Bytes()
		if len(out) > 2000 {
			out = out[len(out)-2000:]
		}

		d.logf("warmup: %q finished in %s: err=%v: %s", d.warmup, time.Since(begin).Round(time.Millisecond), err, out)
	} else {
		d.logf("warmup: %q: nothing to do", kind)
	}

	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "type": kind})
}

// handleHealth answers 204, as envd does.
func (d *Daemon) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("X-Boxd-Version", Version)
	w.WriteHeader(http.StatusNoContent)
}

// work marks the daemon busy until the returned function is called.
func (d *Daemon) work() (done func()) {
	d.busy.Add(1)

	var once sync.Once

	return func() { once.Do(func() { d.busy.Add(-1) }) }
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	_ = json.NewEncoder(w).Encode(v)
}

// errOutside is a path that is not inside the workspace root.
var errOutside = errors.New("path is outside the workspace")

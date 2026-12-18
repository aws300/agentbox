// Package box is the box capability: isolated sessions that run code, commands
// and files, on AgentCore Code Interpreter (environment "code") or on AgentCore
// Runtime v2 (custom environments). docs/architecture.zh.md §6.1.
//
// This file is the contract of the package: API is what the entrances (RPC,
// MCP, the shell and port proxies, the E2B layer) call, Backend is what a
// backend (codeinterpreter/, runtime/) implements. Service implements API.
package box

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// API is the box capability as Go calls. The caller is always the principal
// in ctx; every method authorizes with it and only ever reaches that
// principal's boxes. A box of another principal is NotFound.
type API interface {
	Create(ctx context.Context, req CreateRequest) (*Box, error)
	Get(ctx context.Context, boxID string) (*Box, error)
	List(ctx context.Context) ([]*Box, error)
	Stop(ctx context.Context, boxID string) (*Box, error)

	// ExecuteCode and ExecuteCommand call emit for each output event; the
	// last one has Exit set. An execution whose result is unknown returns an
	// error and is never replayed.
	ExecuteCode(ctx context.Context, boxID string, req CodeRequest, emit func(Event)) error
	ExecuteCommand(ctx context.Context, boxID string, req CommandRequest, emit func(Event)) error

	WriteFiles(ctx context.Context, boxID string, files []File) error
	ReadFiles(ctx context.Context, boxID string, paths []string) ([]File, error)
	ListFiles(ctx context.Context, boxID, path string) ([]FileInfo, error)
	RemoveFiles(ctx context.Context, boxID string, paths []string) error

	// Shell opens the interactive shell of the box (action box:shell).
	// Environments without one answer Unsupported.
	Shell(ctx context.Context, boxID string, size TermSize) (ShellConn, error)
	// Port returns a round tripper to a port inside the box and the base URL
	// to send requests to (action box:port). Only ports the environment
	// declares; others are NotFound.
	Port(ctx context.Context, boxID string, port int) (*PortTarget, error)

	// SetIdleTimeout sets the idle limit of a running box to d, counted
	// from now, and returns the box. d is capped by the environment's
	// maximum, as at creation. Action box:exec: whoever may run a command
	// can already keep the box alive for as long as the environment allows
	// by using it, so a longer idle limit gives them nothing they do not
	// have; box:create would refuse a principal that policy lets use a box
	// somebody else's automation created for it.
	SetIdleTimeout(ctx context.Context, boxID string, d time.Duration) (*Box, error)
	// Daemon returns a round tripper to the in-box daemon of the box, for
	// the E2B data plane, which speaks the daemon's own protocol (envd's)
	// to it. action is box:exec or box:files and is authorized like any
	// other operation; the transport then only carries the requests of
	// that action (DaemonAction) and refuses everything else the daemon
	// serves: its interactive shell, its initialisation. Without box:shell
	// the caller cannot start a process on a terminal either. Environments
	// without a daemon answer Unsupported. The daemon's port is never a
	// port of Port.
	Daemon(ctx context.Context, boxID string, action core.Action) (*PortTarget, error)
}

// Box is the public view of a box. It has no owner and no downstream id.
type Box struct {
	ID           string
	Name         string
	Environment  string
	State        core.State
	CreatedAt    time.Time
	ExpiresAt    time.Time
	IdleTimeout  time.Duration
	Capabilities Capabilities
	// Workspace is set only for a ready box whose /workspace is a mounted
	// access point. It never says which one.
	Workspace *Workspace
}

// Workspace says that a directory of the box is a mounted file system.
type Workspace struct {
	Type      string
	MountPath string
	Mode      string
}

// Capabilities says what the box's environment supports.
type Capabilities struct {
	ExecuteCode    bool
	ExecuteCommand bool
	Files          bool
	BinaryFiles    bool
	Shell          bool
	Ports          []int
	// Stdin: a running command can be fed standard input
	// (CommandRequest.Input).
	Stdin bool
}

// CreateRequest selects an environment by name. Nothing else about the box
// can be chosen by a caller; the one thing a signed grant adds is the access
// point the box mounts.
type CreateRequest struct {
	Environment string
	Name        string
	// IdleTimeout zero means the environment's default.
	IdleTimeout time.Duration
	// Env are environment variables of every process in the box. Names are
	// [A-Za-z_][A-Za-z0-9_]*; at most MaxEnvVars of them and MaxEnvBytes in
	// all. Only environments whose backend can set them (EnvBackend) take
	// any; the others answer Unsupported. They are part of the creation
	// parameters: a named creation with other variables is a conflict.
	// agentbox keeps them only until the box is ready and never returns
	// them.
	Env map[string]string
	// WorkspaceGrant is the signed grant of the RPC entrance
	// (CreateBoxRequest.workspace_grant). No other entrance sets it: a box
	// created over MCP or the E2B layer never has a mounted workspace. It is
	// verified, used and dropped; it is never stored or logged.
	WorkspaceGrant string
}

// Limits of CreateRequest.Env.
const (
	MaxEnvVars  = 64
	MaxEnvBytes = 32 << 10
)

// Languages of ExecuteCode.
const (
	LangPython     = "python"
	LangJavaScript = "javascript"
	LangTypeScript = "typescript"
)

// CodeRequest is code for the stateful interpreter.
type CodeRequest struct {
	Language     string
	Code         string
	ClearContext bool
}

// CommandRequest is a shell command.
type CommandRequest struct {
	Command string
	// Timeout zero means the backend's default.
	Timeout time.Duration
	// Input, when not nil, feeds the running command: see CommandInput.
	// Only environments with Capabilities.Stdin take one; the others answer
	// Unsupported, with the word stdin_not_supported.
	Input <-chan CommandInput
}

// Event is one event of an execution. Exactly one field is set.
type Event struct {
	Stdout string
	Stderr string
	Exit   *Exit
}

// Exit ends an execution.
type Exit struct {
	Code     int
	Error    string
	Duration time.Duration
}

// File is a path and its content. Data is used when Binary is true.
type File struct {
	Path   string
	Text   string
	Data   []byte
	Binary bool
}

// FileInfo is a directory entry.
type FileInfo struct {
	Path      string
	Directory bool
	Size      int64
}

// TermSize is the size of a terminal.
type TermSize struct {
	Cols int
	Rows int
}

// ShellConn is an open interactive shell.
type ShellConn interface {
	// Read returns output; Write sends input.
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Resize(size TermSize) error
	Close() error
}

// PortTarget is how to reach a port inside a box. Requests through Transport
// are authenticated to AWS by agentbox; the caller's credentials are not sent.
type PortTarget struct {
	BaseURL   string
	Transport http.RoundTripper
}

// Session is what a backend needs to act on one box: the principal's AWS
// session, the box's environment and its record. A backend reads downstream
// identifiers from Record.Downstream and from nowhere else.
type Session struct {
	AWS    aws.Config
	Env    *config.Environment
	Record *core.Record
	// Principal is nil for a background step (the reaper).
	Principal *core.Principal
	// Vars are the environment variables the box was created with
	// (CreateRequest.Env). Set for Start only.
	Vars map[string]string
	// Workspace is the mount of a box with a workspace, with credentials
	// for Start and RefreshWorkspace and without for FlushWorkspace. Nil for
	// every other call and for a box without one.
	Workspace *Mount
}

// Mount is what a backend hands to a box so that it mounts its workspace.
// The credentials open the one access point and nothing else; they and the
// refresh key are secrets: a backend sends them to the box and nowhere else.
type Mount struct {
	Type          string
	FileSystemID  string
	AccessPointID string
	Region        string
	// RefreshKey is the box's own secret: what it asks of whoever replaces
	// its credentials or flushes it.
	RefreshKey  string
	Credentials aws.Credentials
}

// WorkspaceBackend is implemented by backends whose boxes can mount a
// workspace. Start then delivers Session.Workspace and fails with a
// *MountError when the box did not mount.
type WorkspaceBackend interface {
	SupportsWorkspace(env *config.Environment) bool
	// RefreshWorkspace replaces the credentials of the mount. ErrWorkspaceGone
	// means the session that was mounted has ended.
	RefreshWorkspace(ctx context.Context, s Session) error
	// FlushWorkspace ends the work in the box, waits at most wait for its
	// writes to reach the file system and unmounts. The box takes no work
	// afterwards. It is safe to repeat. An error means the result is not
	// known.
	FlushWorkspace(ctx context.Context, s Session, wait time.Duration) (FlushResult, error)
}

// MountError is a box that did not do what its workspace needed. Code is the
// image's own word (workspace_access_denied, workspace_mount_timeout, …);
// it holds nothing of the request.
type MountError struct {
	Code string
	// Stopped says that the session was ended by the backend.
	Stopped bool
}

func (e *MountError) Error() string { return "the box did not mount its workspace: " + e.Code }

// ErrWorkspaceGone: the box does not know the workspace it was asked about.
var ErrWorkspaceGone = errors.New("box: the mounted session has ended")

// Outcomes of a flush.
const (
	// FlushDone: every write had reached the file system when the box
	// unmounted.
	FlushDone = "flushed"
	// FlushTimeout: the wait ended first.
	FlushTimeout = core.WorkspaceFlushTimeout
	// FlushGone: the mounted session had ended already.
	FlushGone = "session_gone"
	// FlushUnsupported: the image is older than the flush.
	FlushUnsupported = "workspace_flush_unsupported"
	// FlushFailed: the box said the flush failed.
	FlushFailed = "workspace_flush_failed"
)

// FlushResult is what a flush came to.
type FlushResult struct {
	Outcome string
	// Code is the image's word of a FlushFailed.
	Code string
	// Took is how long the box says the flush took.
	Took time.Duration
}

// Backend runs boxes on one AgentCore component. Implementations hold no
// per-box state: everything is in the record.
type Backend interface {
	// Capabilities of boxes of env.
	Capabilities(env *config.Environment) Capabilities

	// Prepare generates the downstream identifiers a creation needs (a
	// client token, a session name, a runtime session id) into
	// rec.Downstream, before the record is reserved. It makes no call.
	Prepare(env *config.Environment, rec *core.Record)
	// Start creates the downstream session for s.Record and stores what AWS
	// returned in s.Record.Downstream. It must be safe to call again with
	// the same record: the identifiers from Prepare make it idempotent. An
	// error wrapped as core.Unavailable means the result is unknown; any
	// other error means no session was created.
	Start(ctx context.Context, s Session) error
	// Stop ends the downstream session. A session that is already gone is
	// not an error.
	Stop(ctx context.Context, s Session) error
	// Probe reports whether the downstream session exists, for
	// reconciliation after an unknown result.
	Probe(ctx context.Context, s Session) (exists bool, err error)

	ExecuteCode(ctx context.Context, s Session, req CodeRequest, emit func(Event)) error
	ExecuteCommand(ctx context.Context, s Session, req CommandRequest, emit func(Event)) error
	WriteFiles(ctx context.Context, s Session, files []File) error
	ReadFiles(ctx context.Context, s Session, paths []string) ([]File, error)
	ListFiles(ctx context.Context, s Session, path string) ([]FileInfo, error)
	RemoveFiles(ctx context.Context, s Session, paths []string) error
}

// ShellBackend is implemented by backends with an interactive shell.
type ShellBackend interface {
	Shell(ctx context.Context, s Session, size TermSize) (ShellConn, error)
}

// PortBackend is implemented by backends that expose ports inside a box.
type PortBackend interface {
	Port(ctx context.Context, s Session, port int) (*PortTarget, error)
}

// EnvBackend is implemented by backends that can give a box environment
// variables at creation. Start then delivers Session.Vars.
type EnvBackend interface {
	SupportsEnv(env *config.Environment) bool
}

// DaemonOptions restrict what a daemon target may be used for.
type DaemonOptions struct {
	// NoTerminal forbids starting a process on a terminal.
	NoTerminal bool
}

// DaemonBackend is implemented by backends whose boxes run a daemon that
// speaks envd's interface. The target's transport authenticates each request
// for that hop, names the box's session to the daemon, drops what the caller
// sent to steer the daemon, and reports a session that has ended as
// ErrSessionGone.
type DaemonBackend interface {
	Daemon(ctx context.Context, s Session, opts DaemonOptions) (*PortTarget, error)
}

// Package initwire is what boxd and boxd-init say to each other.
//
// boxd-init is process 1 of the image and runs as root; boxd runs as the box
// user and holds one end of a socket pair that boxd-init made before it
// started boxd. Each request is one datagram of JSON and gets one datagram
// back. Nothing else can reach boxd-init: the socket has no name, and boxd
// keeps its end closed-on-exec, so no command of the box inherits it.
//
// boxd-init does not trust what arrives: every field is validated here, an
// unknown field is refused, and what a request can cause is fixed in
// boxd-init (one mount, one target, fixed options). See cmd/boxd-init.
package initwire

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// FDEnv names the environment variable in which boxd-init tells boxd the
// number of its end of the socket pair.
const FDEnv = "BOXD_INIT_FD"

// MaxMessage bounds one datagram in either direction.
const MaxMessage = 32 << 10

// The operations of a Request.
const (
	// OpInit is the initialisation of a session. The first one decides, for
	// the life of the box, whether a workspace is mounted and which one.
	OpInit = "init"
	// OpRefresh replaces the credentials of the mounted workspace.
	OpRefresh = "refresh"
	// OpWarmup runs the mount helper's programs once, while the runtime is
	// prepared, so that their files are fast in a new session.
	OpWarmup = "warmup"
	// OpFlushBegin announces the end of the box: boxd-init checks the
	// refresh key and from then on refuses every initialisation and refresh.
	// boxd sends it before it lets go of the workspace itself, so that a
	// request without the key stops nothing.
	OpFlushBegin = "flush-begin"
	// OpFlush ends the box: the processes of the box user are stopped, the
	// workspace is written out and unmounted. It needs the refresh key.
	OpFlush = "flush"
)

// The limits of Request.TimeoutSeconds (OpFlush).
const (
	DefaultFlushSeconds = 120
	MaxFlushSeconds     = 300
)

// TypeEFS is the only workspace type.
const TypeEFS = "efs"

// The workspace states of a Reply.
const (
	// StateLocal: no mount was asked for; /workspace is a directory of the
	// box's own disk, as in an image without boxd-init.
	StateLocal = "local"
	// StateMounted: the access point is mounted at /workspace.
	StateMounted = "mounted"
)

// The error codes of a Reply. They are part of the contract with agentbox:
// handleInvocations passes them on unchanged.
const (
	// CodeInvalid: the request is malformed, or carries a field or a value
	// that is not allowed. Nothing was done.
	CodeInvalid = "workspace_invalid"
	// CodeRefused: the request is well formed and not allowed now: the box
	// was initialised before without a workspace, with another one, or for
	// another session; or a refresh did not carry the box's refresh key.
	// Nothing was done.
	CodeRefused = "workspace_refused"
	// CodeAccessDenied: the file system refused the credentials for this
	// access point. Nothing is mounted.
	CodeAccessDenied = "workspace_access_denied"
	// CodeTimeout: the mount did not finish in time. Nothing is mounted.
	CodeTimeout = "workspace_mount_timeout"
	// CodeMountFailed: the mount failed for another reason. Nothing is
	// mounted.
	CodeMountFailed = "workspace_mount_failed"
	// CodeUnsupported: this image, or this start of it, cannot mount (boxd
	// runs without boxd-init, or boxd-init is not root).
	CodeUnsupported = "workspace_unsupported"
	// CodeFlushTimeout: the workspace was not written out and unmounted in
	// the time the request gave. The write-out goes on; the request may be
	// repeated and then waits for the same write-out.
	CodeFlushTimeout = "workspace_flush_timeout"
	// CodeFlushFailed: the write-out or the unmount failed. The request may
	// be repeated.
	CodeFlushFailed = "workspace_flush_failed"
)

// Request is one message from boxd to boxd-init.
type Request struct {
	Op string `json:"op"`
	// Session is the runtime session the initialisation names.
	Session string `json:"session,omitempty"`
	// Workspace asks for the mount (OpInit) or carries new credentials
	// (OpRefresh). Absent on OpInit: the box keeps its local /workspace.
	Workspace *Workspace `json:"workspace,omitempty"`
	// TimeoutSeconds bounds an OpFlush: 1 to MaxFlushSeconds; 0 means
	// DefaultFlushSeconds.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// Workspace names one access point and the credentials that open it. There
// is no field for a target, for options or for a command: the target is
// /workspace and the options are fixed in boxd-init.
//
// A flush (OpFlushBegin, OpFlush) carries the refresh key and nothing else.
type Workspace struct {
	Type        string `json:"type,omitempty"`
	FileSystem  string `json:"fileSystem,omitempty"`
	AccessPoint string `json:"accessPoint,omitempty"`
	Region      string `json:"region,omitempty"`
	// RefreshKey, when the first initialisation carries it, is what a later
	// OpRefresh must present. Without it the box accepts no refresh.
	RefreshKey  string       `json:"refreshKey,omitempty"`
	Credentials *Credentials `json:"credentials,omitempty"`
}

// Credentials are temporary AWS credentials. They are only ever written to
// a file that root alone can read.
type Credentials struct {
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	SessionToken    string `json:"sessionToken"`
	// Expiration is informative (RFC 3339); boxd-init logs it.
	Expiration string `json:"expiration,omitempty"`
}

// Reply is boxd-init's answer.
type Reply struct {
	OK bool `json:"ok"`
	// Workspace is StateLocal or StateMounted when OK.
	Workspace string `json:"workspace,omitempty"`
	// Code is one of the Code constants when not OK; Message is a short
	// text without any value of the request.
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	// MountMillis is how long the mount took, when this request made it.
	MountMillis int64 `json:"mountMillis,omitempty"`
	// Flushed: the workspace is written out and unmounted (OpFlush).
	// FlushMillis is how long that took, when this request did it.
	Flushed     bool  `json:"flushed,omitempty"`
	FlushMillis int64 `json:"flushMillis,omitempty"`
}

// Error is a refusal or a failure with one of the Code constants.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Errorf makes an *Error.
func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// AsError returns err as an *Error; an error of another kind becomes
// CodeMountFailed with a fixed text, so that nothing unexpected is passed on.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}

	return &Error{Code: CodeMountFailed, Message: "internal error"}
}

// The forms of the values a request may carry. They are what AWS documents
// for each identifier, and none of them admits a character that means
// something to a shell, to a mount option list (",", "=") or to an INI file
// (newline, "[", "#", ";").
var (
	fileSystemID  = regexp.MustCompile(`^fs-[0-9a-f]{8,40}$`)
	accessPointID = regexp.MustCompile(`^fsap-[0-9a-f]{8,40}$`)
	regionName    = regexp.MustCompile(`^[a-z]{2}(-[a-z]{2,12}){1,3}-[0-9]{1,2}$`)
	sessionID     = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,256}$`)
	accessKeyID   = regexp.MustCompile(`^[A-Z0-9]{16,128}$`)
	secretKey     = regexp.MustCompile(`^[A-Za-z0-9/+=]{16,256}$`)
	sessionToken  = regexp.MustCompile(`^[A-Za-z0-9/+=]+$`)
	refreshKey    = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)
)

// Decode parses and validates one request. An unknown field anywhere in it
// is an error: a request cannot name a target, an option or a command.
func Decode(raw []byte) (*Request, error) {
	if len(raw) == 0 || len(raw) > MaxMessage {
		return nil, Errorf(CodeInvalid, "message size")
	}

	var req Request

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	err := dec.Decode(&req)
	if err != nil {
		return nil, Errorf(CodeInvalid, "not a request")
	}

	if dec.More() {
		return nil, Errorf(CodeInvalid, "trailing data")
	}

	err = req.Validate()
	if err != nil {
		return nil, err
	}

	return &req, nil
}

// Validate checks every field of the request for its operation.
func (r *Request) Validate() error {
	if r.TimeoutSeconds != 0 && (r.Op != OpFlush || r.TimeoutSeconds < 1 || r.TimeoutSeconds > MaxFlushSeconds) {
		return Errorf(CodeInvalid, "timeout")
	}

	switch r.Op {
	case OpFlushBegin, OpFlush:
		if !sessionID.MatchString(r.Session) {
			return Errorf(CodeInvalid, "session")
		}

		if r.Workspace == nil {
			return Errorf(CodeInvalid, "flush without a refresh key")
		}

		return r.Workspace.validateFlush()
	case OpWarmup:
		if r.Session != "" || r.Workspace != nil {
			return Errorf(CodeInvalid, "warmup takes no arguments")
		}

		return nil
	case OpInit:
		if !sessionID.MatchString(r.Session) {
			return Errorf(CodeInvalid, "session")
		}

		if r.Workspace == nil {
			return nil
		}

		return r.Workspace.validate(false)
	case OpRefresh:
		if !sessionID.MatchString(r.Session) {
			return Errorf(CodeInvalid, "session")
		}

		if r.Workspace == nil {
			return Errorf(CodeInvalid, "refresh without a workspace")
		}

		return r.Workspace.validate(true)
	default:
		return Errorf(CodeInvalid, "operation")
	}
}

func (w *Workspace) validate(refresh bool) error {
	switch {
	case w.Type != TypeEFS:
		return Errorf(CodeInvalid, "workspace type")
	case !fileSystemID.MatchString(w.FileSystem):
		return Errorf(CodeInvalid, "file system id")
	case !accessPointID.MatchString(w.AccessPoint):
		return Errorf(CodeInvalid, "access point id")
	case !regionName.MatchString(w.Region):
		return Errorf(CodeInvalid, "region")
	case refresh && !refreshKey.MatchString(w.RefreshKey):
		return Errorf(CodeInvalid, "refresh key")
	case !refresh && w.RefreshKey != "" && !refreshKey.MatchString(w.RefreshKey):
		return Errorf(CodeInvalid, "refresh key")
	case w.Credentials == nil:
		return Errorf(CodeInvalid, "credentials")
	}

	c := w.Credentials

	switch {
	case !accessKeyID.MatchString(c.AccessKeyID):
		return Errorf(CodeInvalid, "access key id")
	case !secretKey.MatchString(c.SecretAccessKey):
		return Errorf(CodeInvalid, "secret access key")
	case len(c.SessionToken) < 16 || len(c.SessionToken) > 8192 || !sessionToken.MatchString(c.SessionToken):
		// Long-term keys have no token; a box never gets those.
		return Errorf(CodeInvalid, "session token")
	}

	if c.Expiration != "" {
		_, err := time.Parse(time.RFC3339, c.Expiration)
		if err != nil {
			return Errorf(CodeInvalid, "expiration")
		}
	}

	return nil
}

// validateFlush: a flush names nothing but the refresh key.
func (w *Workspace) validateFlush() error {
	switch {
	case w.Type != "" || w.FileSystem != "" || w.AccessPoint != "" || w.Region != "" || w.Credentials != nil:
		return Errorf(CodeInvalid, "a flush carries the refresh key only")
	case !refreshKey.MatchString(w.RefreshKey):
		return Errorf(CodeInvalid, "refresh key")
	}

	return nil
}

// RegionOK reports whether the region has the form of one.
func (w *Workspace) RegionOK() error {
	if !regionName.MatchString(w.Region) {
		return Errorf(CodeInvalid, "region")
	}

	return nil
}

// Same reports whether two workspaces name the same mount.
func (w *Workspace) Same(o *Workspace) bool {
	if w == nil || o == nil {
		return w == nil && o == nil
	}

	return w.Type == o.Type && w.FileSystem == o.FileSystem && w.AccessPoint == o.AccessPoint && w.Region == o.Region
}

// Wipe overwrites b. Used for buffers that held a request with credentials.
func Wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

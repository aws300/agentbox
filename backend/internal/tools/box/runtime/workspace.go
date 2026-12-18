package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// This file is the shared workspace of a box with the boxd daemon: what the
// initialisation, the replacement of the credentials and the flush say to
// the image (images/base, boxd and boxd-init), and what they read back.
//
// All three are invocations of the runtime (InvokeAgentRuntime), which the
// image receives on its contract port. The image answers every one of them
// with HTTP 200 and says what happened in the body: AgentCore passes on the
// body of a 200 only.
//
//	{"action":"init","session":"<id>","workspace":{"type":"efs","fileSystem":…,"accessPoint":…,
//	   "region":…,"refreshKey":…,"credentials":{…}}}
//	    → {"status":"ready",…,"workspace":"mounted"}       anything else is a failed mount
//	{"action":"workspace-refresh","session":"<id>","workspace":{… as above, new credentials}}
//	    → {"status":"ready",…}
//	{"action":"workspace-flush","session":"<id>","workspace":{"refreshKey":…},"timeoutSeconds":n}
//	    → {"status":"flushed","seconds":…}
//
// A daemon older than 0.6.0 does not know the workspace member and answers
// "ready" without saying "mounted"; one older than 0.7.0 does not know the
// flush and answers "ready". Both are read as what they are: not mounted,
// not flushed.
//
// The payloads of the first two hold credentials. They are built here, sent
// and overwritten; nothing logs them, and an error never quotes one.

var _ box.WorkspaceBackend = (*Backend)(nil)

var errNoWorkspace = errors.New("runtime: the session carries no workspace")

// The statuses and the codes of the image's answers this file tells apart.
const (
	statusReady   = "ready"
	statusFlushed = "flushed"
	stateMounted  = "mounted"

	codeRefused      = "workspace_refused"
	codeFlushTimeout = "workspace_flush_timeout"
	codeNoAnswer     = "workspace_no_answer"
	codeNotMounted   = "workspace_not_mounted"
)

// answerCode is the form of a code of the image. What is not of that form
// is not passed on.
var answerCode = regexp.MustCompile(`^workspace_[a-z_]{1,40}$`)

type workspacePayload struct {
	Type        string              `json:"type,omitempty"`
	FileSystem  string              `json:"fileSystem,omitempty"`
	AccessPoint string              `json:"accessPoint,omitempty"`
	Region      string              `json:"region,omitempty"`
	RefreshKey  string              `json:"refreshKey,omitempty"`
	Credentials *credentialsPayload `json:"credentials,omitempty"`
}

type credentialsPayload struct {
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	SessionToken    string `json:"sessionToken"`
	Expiration      string `json:"expiration,omitempty"`
}

type invocation struct {
	Action         string            `json:"action"`
	Session        string            `json:"session"`
	Workspace      *workspacePayload `json:"workspace,omitempty"`
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty"`
}

// answer is what the image says.
type answer struct {
	Status    string  `json:"status"`
	Workspace string  `json:"workspace"`
	Code      string  `json:"code"`
	Seconds   float64 `json:"seconds"`
}

func mountPayload(m *box.Mount) *workspacePayload {
	w := &workspacePayload{
		Type: m.Type, FileSystem: m.FileSystemID, AccessPoint: m.AccessPointID, Region: m.Region,
		RefreshKey: m.RefreshKey,
		Credentials: &credentialsPayload{
			AccessKeyID:     m.Credentials.AccessKeyID,
			SecretAccessKey: m.Credentials.SecretAccessKey,
			SessionToken:    m.Credentials.SessionToken,
		},
	}

	if !m.Credentials.Expires.IsZero() {
		w.Credentials.Expiration = m.Credentials.Expires.UTC().Format(time.RFC3339)
	}

	return w
}

// startPayload is the body of the initialisation: the plain one, or the one
// that asks for the mount.
func startPayload(s box.Session, t target) ([]byte, error) {
	if s.Workspace == nil {
		return initPayload(t), nil
	}

	raw, err := json.Marshal(invocation{Action: "init", Session: t.sessionID, Workspace: mountPayload(s.Workspace)})
	if err != nil {
		return nil, core.Internal(err)
	}

	return raw, nil
}

// wipe overwrites a payload that may have held credentials.
func wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func parseAnswer(raw []byte) (answer, bool) {
	var a answer

	if len(raw) == 0 || json.Unmarshal(raw, &a) != nil {
		return a, false
	}

	return a, true
}

func codeOf(a answer, fallback string) string {
	if answerCode.MatchString(a.Code) {
		return a.Code
	}

	return fallback
}

// mountAnswer reads the answer of an initialisation that asked for a mount:
// "" when the box says it is mounted, a code otherwise.
func mountAnswer(raw []byte) string {
	a, ok := parseAnswer(raw)

	switch {
	case !ok:
		return codeNoAnswer
	case a.Status == statusReady && a.Workspace == stateMounted:
		return ""
	case a.Status == statusReady:
		// An image without boxd-init, or a daemon that does not know the
		// workspace member: a box on its own disk.
		return codeNotMounted
	}

	return codeOf(a, codeNoAnswer)
}

// SupportsWorkspace implements box.WorkspaceBackend: the mount is made by
// boxd-init, which only the boxd mode talks to, and its background steps
// sign with SigV4.
func (b *Backend) SupportsWorkspace(env *config.Environment) bool {
	return daemonOf(env) == daemonBoxd && !isJWT(env)
}

// RefreshWorkspace implements box.WorkspaceBackend.
func (b *Backend) RefreshWorkspace(ctx context.Context, s box.Session) error {
	if s.Workspace == nil {
		return core.Internal(errNoWorkspace)
	}

	t, err := targetOf(s)
	if err != nil {
		return err
	}

	ac, err := b.agentCore(ctx, s, b)
	if err != nil {
		return err
	}

	payload, err := json.Marshal(invocation{
		Action: "workspace-refresh", Session: t.sessionID, Workspace: mountPayload(s.Workspace),
	})
	if err != nil {
		return core.Internal(err)
	}

	_, raw, err := ac.invoke(ctx, t, payload)
	wipe(payload)

	if err != nil {
		return awsErr(err, "replace the workspace credentials")
	}

	a, ok := parseAnswer(raw)

	switch {
	case ok && a.Status == statusReady:
		return nil
	case ok && a.Code == codeRefused:
		// The box does not know this workspace: its session is another one
		// than the one that was mounted, which has ended.
		return box.ErrWorkspaceGone
	}

	return &box.MountError{Code: codeOf(a, codeNoAnswer)}
}

// FlushWorkspace implements box.WorkspaceBackend.
func (b *Backend) FlushWorkspace(ctx context.Context, s box.Session, wait time.Duration) (box.FlushResult, error) {
	if s.Workspace == nil {
		return box.FlushResult{}, core.Internal(errNoWorkspace)
	}

	t, err := targetOf(s)
	if err != nil {
		return box.FlushResult{}, err
	}

	ac, err := b.agentCore(ctx, s, b)
	if err != nil {
		return box.FlushResult{}, err
	}

	payload, err := json.Marshal(invocation{
		Action: "workspace-flush", Session: t.sessionID,
		Workspace:      &workspacePayload{RefreshKey: s.Workspace.RefreshKey},
		TimeoutSeconds: max(int(wait/time.Second), 1),
	})
	if err != nil {
		return box.FlushResult{}, core.Internal(err)
	}

	_, raw, err := ac.invoke(ctx, t, payload)
	wipe(payload)

	if err != nil {
		return box.FlushResult{}, awsErr(err, "flush the workspace")
	}

	a, ok := parseAnswer(raw)

	switch {
	case ok && a.Status == statusFlushed:
		return box.FlushResult{Outcome: box.FlushDone, Took: time.Duration(a.Seconds * float64(time.Second))}, nil
	case ok && a.Code == codeFlushTimeout:
		return box.FlushResult{Outcome: box.FlushTimeout}, nil
	case ok && a.Code == codeRefused:
		return box.FlushResult{Outcome: box.FlushGone}, nil
	case ok && a.Status == statusReady:
		// A daemon that does not know the action took it for an
		// initialisation.
		return box.FlushResult{Outcome: box.FlushUnsupported}, nil
	}

	return box.FlushResult{Outcome: box.FlushFailed, Code: codeOf(a, codeNoAnswer)}, nil
}

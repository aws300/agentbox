// Package codeinterpreter runs boxes on Amazon Bedrock AgentCore Code
// Interpreter: one box is one interpreter session of the environment's
// interpreter (docs/architecture.zh.md §6.1).
//
// The backend keeps no state. The identifiers of a session live in the box
// record: a client token and a random session name generated before the
// record is reserved, and the session id AWS returned. Every call builds its
// client from the AWS session it is handed, which carries the caller's
// identity.
//
// Sources: the saved API pages under reference/sources/aws-agentcore-api
// (API_StartCodeInterpreterSession.md, API_InvokeCodeInterpreter.md), the Go
// SDK, and TestLiveCodeBox in the parent package. Behaviour the pages do not
// state is marked either as measured against the live service or as
// UNVERIFIED.
package codeinterpreter

import (
	"context"
	"errors"
	"fmt"
	"math"
	pathpkg "path"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ac "github.com/aws/aws-sdk-go-v2/service/bedrockagentcore"
	actypes "github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"
	"github.com/aws/smithy-go"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// DefaultIdentifier is the AWS-managed interpreter, which has no network
// access. It is used when an environment names none.
const DefaultIdentifier = "aws.codeinterpreter.v1"

// Keys of Record.Downstream.
const (
	// KeyClientToken is the idempotency token of the creation request.
	KeyClientToken = "ci_client_token"
	// KeySessionName is the random name the session is started with. The
	// reaper finds a session by it when the creation response was lost.
	KeySessionName = "ci_session_name"
	// KeySessionID is the session id AWS returned.
	KeySessionID = "ci_session_id"
)

const (
	// Limits of sessionTimeoutSeconds (API_StartCodeInterpreterSession.md):
	// at most 28800, recommended minimum 60.
	minSessionSeconds = 60
	maxSessionSeconds = 28800

	listPageSize = 100
	// maxListPages bounds a lookup by name. Past it the answer is "unknown",
	// never "absent".
	maxListPages = 50

	maxErrorText = 500
)

// Backend is the Code Interpreter box backend.
type Backend struct {
	newClient func(aws.Config) Client
}

var _ box.Backend = (*Backend)(nil)

// Option adjusts a Backend.
type Option func(*Backend)

// WithClientFactory replaces how a client is built from an AWS session, for
// tests.
func WithClientFactory(f func(aws.Config) Client) Option {
	return func(b *Backend) { b.newClient = f }
}

// New returns the backend.
func New(opts ...Option) *Backend {
	b := &Backend{newClient: newSDKClient}

	for _, opt := range opts {
		opt(b)
	}

	return b
}

// Capabilities implements box.Backend: stateful code, commands and text
// files. No interactive shell, no ports, no binary files.
func (*Backend) Capabilities(*config.Environment) box.Capabilities {
	return box.Capabilities{ExecuteCode: true, ExecuteCommand: true, Files: true}
}

// Prepare implements box.Backend.
func (*Backend) Prepare(_ *config.Environment, rec *core.Record) {
	if rec.Downstream == nil {
		rec.Downstream = map[string]string{}
	}

	// clientToken must be 33 to 256 characters (API page); one id is 32.
	rec.Downstream[KeyClientToken] = core.NewID() + core.NewID()
	rec.Downstream[KeySessionName] = "agentbox-" + core.NewID()
}

func identifier(env *config.Environment) string {
	if env != nil && env.CodeInterpreter.Identifier != "" {
		return env.CodeInterpreter.Identifier
	}

	return DefaultIdentifier
}

// sessionSeconds is the absolute lifetime of the record as
// sessionTimeoutSeconds. It depends on the record only, so a re-sent
// creation carries exactly the same request.
func sessionSeconds(rec *core.Record) int32 {
	secs := math.Ceil(rec.ExpiresAt.Sub(rec.CreatedAt).Seconds())

	return int32(min(max(secs, minSessionSeconds), maxSessionSeconds))
}

// Start implements box.Backend.
//
// Measured against the live service (2026-12-16): a repeated request with
// the same clientToken returns the session id of the first one, also when
// that session has been stopped in the meantime (it is then TERMINATED and
// the first operation on it reports the box as ended).
//
// UNVERIFIED (architecture §12 item 18): for how long a clientToken is
// remembered. The service only re-sends within its create window; after it,
// the reaper finds the session by its name.
func (b *Backend) Start(ctx context.Context, s box.Session) error {
	rec := s.Record

	token, name := rec.Downstream[KeyClientToken], rec.Downstream[KeySessionName]
	if token == "" || name == "" {
		return core.Internal(errors.New("codeinterpreter: record has no creation identifiers"))
	}

	sessionID, reqID, err := b.newClient(s.AWS).Start(ctx, &ac.StartCodeInterpreterSessionInput{
		CodeInterpreterIdentifier: aws.String(identifier(s.Env)),
		ClientToken:               aws.String(token),
		Name:                      aws.String(name),
		SessionTimeoutSeconds:     aws.Int32(sessionSeconds(rec)),
	})
	box.NoteAWSRequest(ctx, reqID)

	if err != nil {
		return startError(err)
	}

	if sessionID == "" {
		return core.Unavailable("the box creation result is not known yet", 0,
			errors.New("codeinterpreter: start returned no session id"))
	}

	rec.Downstream[KeySessionID] = sessionID

	return nil
}

// startError classifies a failed creation. Only an error that AWS returned
// and that means the request was refused counts as "no session was created";
// everything else, including a timeout and a lost response, is unknown.
func startError(err error) error {
	switch errorCode(err) {
	case "AccessDeniedException", "UnauthorizedException":
		return &core.Error{Code: core.CodeForbidden, Message: "not permitted", Cause: err}
	case "ServiceQuotaExceededException":
		return &core.Error{
			Code: core.CodeQuota, Message: "the code interpreter session quota is exhausted",
			RetryAfter: 30 * time.Second, Cause: err,
		}
	case "ThrottlingException", "ThrottledException":
		return &core.Error{
			Code: core.CodeQuota, Message: "the code interpreter is throttling requests",
			RetryAfter: 2 * time.Second, Cause: err,
		}
	case "ValidationException", "ResourceNotFoundException":
		// The environment points at an interpreter that does not exist, or
		// the request is malformed: an operator's problem, not the caller's.
		return core.Internal(fmt.Errorf("codeinterpreter: start refused: %w", err))
	}

	return core.Unavailable("the box creation result is not known yet", 0, err)
}

// Stop implements box.Backend. A session that is gone, or that was never
// created, is not an error.
func (b *Backend) Stop(ctx context.Context, s box.Session) error {
	client := b.newClient(s.AWS)

	sessionID := s.Record.Downstream[KeySessionID]
	if sessionID == "" {
		// Stopped before the creation response was recorded: look the
		// session up by the name it was started with.
		found, err := b.find(ctx, client, s)
		if err != nil {
			return err
		}

		if found == "" {
			return nil
		}

		sessionID = found
	}

	reqID, err := client.Stop(ctx, &ac.StopCodeInterpreterSessionInput{
		CodeInterpreterIdentifier: aws.String(identifier(s.Env)),
		SessionId:                 aws.String(sessionID),
	})
	box.NoteAWSRequest(ctx, reqID)

	if err != nil && !isSessionGone(err) {
		return fmt.Errorf("codeinterpreter: stop session: %w", err)
	}

	return nil
}

// Probe implements box.Backend. When the session is found by name, its id is
// stored in the record so that a following Stop can address it.
func (b *Backend) Probe(ctx context.Context, s box.Session) (bool, error) {
	client := b.newClient(s.AWS)

	sessionID := s.Record.Downstream[KeySessionID]
	if sessionID == "" {
		found, err := b.find(ctx, client, s)

		return found != "", err
	}

	status, reqID, err := client.Get(ctx, &ac.GetCodeInterpreterSessionInput{
		CodeInterpreterIdentifier: aws.String(identifier(s.Env)),
		SessionId:                 aws.String(sessionID),
	})
	box.NoteAWSRequest(ctx, reqID)

	if err != nil {
		if isSessionGone(err) {
			return false, nil
		}

		return false, fmt.Errorf("codeinterpreter: get session: %w", err)
	}

	return status == actypes.CodeInterpreterSessionStatusReady, nil
}

// find looks for the live session started with the record's session name and
// stores its id in the record. It returns "" when there is none.
//
// Session names are not unique in AgentCore, but this one is 128 random bits
// generated for this record, so a match is this record's session.
func (b *Backend) find(ctx context.Context, client Client, s box.Session) (string, error) {
	name := s.Record.Downstream[KeySessionName]
	if name == "" {
		return "", nil
	}

	var next *string

	for range maxListPages {
		items, token, reqID, err := client.List(ctx, &ac.ListCodeInterpreterSessionsInput{
			CodeInterpreterIdentifier: aws.String(identifier(s.Env)),
			MaxResults:                aws.Int32(listPageSize),
			NextToken:                 next,
			Status:                    actypes.CodeInterpreterSessionStatusReady,
		})
		box.NoteAWSRequest(ctx, reqID)

		if err != nil {
			return "", fmt.Errorf("codeinterpreter: list sessions: %w", err)
		}

		for i := range items {
			if aws.ToString(items[i].Name) == name && aws.ToString(items[i].SessionId) != "" {
				id := aws.ToString(items[i].SessionId)

				if s.Record.Downstream == nil {
					s.Record.Downstream = map[string]string{}
				}

				s.Record.Downstream[KeySessionID] = id

				return id, nil
			}
		}

		if aws.ToString(token) == "" {
			return "", nil
		}

		next = token
	}

	return "", errors.New("codeinterpreter: too many sessions to look one up by name")
}

// invoke runs one tool in the box's session and returns the merged result.
func (b *Backend) invoke(
	ctx context.Context, s box.Session, tool actypes.ToolName, args *actypes.ToolArguments,
) (*result, error) {
	sessionID := s.Record.Downstream[KeySessionID]
	if sessionID == "" {
		return nil, fmt.Errorf("%w: the record has no session id", box.ErrSessionGone)
	}

	var res result

	reqID, err := b.newClient(s.AWS).Invoke(ctx, &ac.InvokeCodeInterpreterInput{
		CodeInterpreterIdentifier: aws.String(identifier(s.Env)),
		SessionId:                 aws.String(sessionID),
		Name:                      tool,
		Arguments:                 args,
	}, res.merge)
	box.NoteAWSRequest(ctx, reqID)

	if err != nil {
		return nil, invokeError(err)
	}

	return &res, nil
}

// invokeError classifies a failed tool call. An error that does not prove
// the call was refused is an unknown result: the caller must not replay it.
func invokeError(err error) error {
	if isSessionGone(err) {
		return fmt.Errorf("%w: %w", box.ErrSessionGone, err)
	}

	switch errorCode(err) {
	case "AccessDeniedException", "UnauthorizedException":
		return &core.Error{Code: core.CodeForbidden, Message: "not permitted", Cause: err}
	case "ValidationException":
		return &core.Error{
			Code: core.CodeInvalid, Message: "the code interpreter rejected the request: " + clip(errorMessage(err)),
			Cause: err,
		}
	case "ServiceQuotaExceededException", "ThrottlingException", "ThrottledException":
		return &core.Error{
			Code: core.CodeQuota, Message: "the code interpreter is throttling requests",
			RetryAfter: 2 * time.Second, Cause: err,
		}
	}

	return core.Unavailable("the result of the operation is not known; it was not retried", 0, err)
}

func errorCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}

	return ""
}

func errorMessage(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorMessage()
	}

	return ""
}

// isSessionGone classifies "this session id is not usable any more": the
// session timed out, was stopped, or never existed.
func isSessionGone(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}

	switch apiErr.ErrorCode() {
	case "ResourceNotFoundException":
		return true
	case "ValidationException", "ConflictException":
		// A terminated session is reported as a state conflict rather than
		// a 404 on some paths; only treat it as gone when the message says
		// so.
		m := strings.ToLower(apiErr.ErrorMessage())

		return strings.Contains(m, "session") &&
			(strings.Contains(m, "terminat") || strings.Contains(m, "expired") ||
				strings.Contains(m, "not found") || strings.Contains(m, "not active") ||
				strings.Contains(m, "stopped"))
	}

	return false
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxErrorText {
		return strings.ToValidUTF8(s[:maxErrorText], "") + "..."
	}

	return s
}

// ExecuteCode implements box.Backend.
func (b *Backend) ExecuteCode(ctx context.Context, s box.Session, req box.CodeRequest, emit func(box.Event)) error {
	var lang actypes.ProgrammingLanguage

	switch req.Language {
	case box.LangPython:
		lang = actypes.ProgrammingLanguagePython
	case box.LangJavaScript:
		lang = actypes.ProgrammingLanguageJavascript
	case box.LangTypeScript:
		lang = actypes.ProgrammingLanguageTypescript
	default:
		return core.Invalid("language must be python, javascript or typescript")
	}

	started := time.Now()

	res, err := b.invoke(ctx, s, actypes.ToolNameExecuteCode, &actypes.ToolArguments{
		Code:         aws.String(req.Code),
		Language:     lang,
		ClearContext: aws.Bool(req.ClearContext),
	})
	if err != nil {
		return err
	}

	res.emit(emit, time.Since(started))

	return nil
}

// ExecuteCommand implements box.Backend. The interpreter has no timeout
// argument for a command, so a requested timeout only bounds how long the
// caller waits: the command itself may keep running in the box.
func (b *Backend) ExecuteCommand(
	ctx context.Context, s box.Session, req box.CommandRequest, emit func(box.Event),
) error {
	if req.Input != nil {
		// The executeCommand tool of Code Interpreter takes a command and
		// nothing else.
		return core.Unsupported("stdin_not_supported: environment %q cannot feed a running command", s.Env.Name)
	}

	started := time.Now()

	if req.Timeout > 0 {
		var cancel context.CancelFunc

		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	res, err := b.invoke(ctx, s, actypes.ToolNameExecuteCommand, &actypes.ToolArguments{
		Command: aws.String(req.Command),
	})
	if err != nil {
		if req.Timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			emit(box.Event{Exit: &box.Exit{
				Code:     -1,
				Error:    fmt.Sprintf("timed out after %s; the command may still be running in the box", req.Timeout),
				Duration: time.Since(started),
			}})

			return nil
		}

		return err
	}

	res.emit(emit, time.Since(started))

	return nil
}

// WriteFiles implements box.Backend. Text files only.
func (b *Backend) WriteFiles(ctx context.Context, s box.Session, files []box.File) error {
	content := make([]actypes.InputContentBlock, 0, len(files))

	for _, f := range files {
		if f.Binary {
			return core.Unsupported("this environment stores text files only")
		}

		content = append(content, actypes.InputContentBlock{Path: aws.String(f.Path), Text: aws.String(f.Text)})
	}

	res, err := b.invoke(ctx, s, actypes.ToolNameWriteFiles, &actypes.ToolArguments{Content: content})
	if err != nil {
		return err
	}

	return res.failure("write files")
}

// ReadFiles implements box.Backend.
func (b *Backend) ReadFiles(ctx context.Context, s box.Session, paths []string) ([]box.File, error) {
	res, err := b.invoke(ctx, s, actypes.ToolNameReadFiles, &actypes.ToolArguments{Paths: paths})
	if err != nil {
		return nil, err
	}

	err = res.failure("read files")
	if err != nil {
		return nil, err
	}

	if len(res.files) == 0 && len(paths) == 1 && res.text.Len() > 0 {
		// A single file answered as plain text rather than as a resource.
		return []box.File{{Path: paths[0], Text: res.text.String()}}, nil
	}

	return res.files, nil
}

// ListFiles implements box.Backend.
func (b *Backend) ListFiles(ctx context.Context, s box.Session, path string) ([]box.FileInfo, error) {
	// Measured against the live service (2026-12-16): listFiles reads
	// directoryPath and ignores path; without it the working directory is
	// listed. Paths are relative to the working directory; an absolute path
	// is refused by the interpreter as a path traversal.
	args := &actypes.ToolArguments{}
	if dir := pathpkg.Clean(strings.TrimSpace(path)); dir != "." {
		args.DirectoryPath = aws.String(dir)
	}

	res, err := b.invoke(ctx, s, actypes.ToolNameListFiles, args)
	if err != nil {
		return nil, err
	}

	err = res.failure("list files")
	if err != nil {
		return nil, err
	}

	return res.listing(), nil
}

// RemoveFiles implements box.Backend.
func (b *Backend) RemoveFiles(ctx context.Context, s box.Session, paths []string) error {
	res, err := b.invoke(ctx, s, actypes.ToolNameRemoveFiles, &actypes.ToolArguments{Paths: paths})
	if err != nil {
		return err
	}

	return res.failure("remove files")
}

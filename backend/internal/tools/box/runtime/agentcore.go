package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

var errNoSession = errors.New("runtime: the record has no runtime session id or the environment no runtime ARN")

// agentCore is the part of the AgentCore data plane a box uses. The SDK
// implementation is sdkClient; tests use a fake.
type agentCore interface {
	// invoke calls InvokeAgentRuntime, which creates the session if needed
	// and runs the image's initialisation. It returns the session endpoint
	// URL when the runtime has allowedPorts, and the image's answer (at
	// most maxAnswer bytes of it). The payload may hold credentials: an
	// implementation never logs it.
	invoke(ctx context.Context, t target, payload []byte) (endpointURL string, answer []byte, err error)
	// command calls InvokeAgentRuntimeCommand and reports output as it
	// arrives. A stream that ends without an exit is an error.
	command(ctx context.Context, t target, command string, timeout time.Duration,
		output func(stdout, stderr string)) (exitCode int, timedOut bool, err error)
	// stop calls StopRuntimeSession.
	stop(ctx context.Context, t target, clientToken string) error
}

// sdkClient is agentCore on the AWS SDK.
type sdkClient struct {
	api *bedrockagentcore.Client
}

// newSDKClient builds the client of one call from the principal's AWS
// session. For a runtime with JWT inbound authentication the request is not
// signed; it carries a relay token minted for this runtime.
func newSDKClient(ctx context.Context, s box.Session, b *Backend) (agentCore, error) {
	cfg := s.AWS.Copy()
	cfg.Region = regionOf(s)

	// A background step (the reaper) has no principal to mint a token for;
	// it keeps the maintenance credentials.
	//
	// Measured 2026-12-16 in us-west-2 (architecture §12 item 25):
	// StopRuntimeSession signed with SigV4 on a runtime that has a JWT
	// authorizer is refused with AccessDeniedException, "Authorization
	// method mismatch". The reaper therefore cannot stop a session of such
	// an environment (Stop says so without calling AWS); the session ends
	// at the runtime's idle timeout, and the record is closed when that has
	// certainly passed (box.Reaper). A stop by the owner carries a token
	// and is not affected.
	//
	// UNVERIFIED (architecture §12 item 3): whether InvokeAgentRuntimeCommand
	// accepts a bearer token at all. The documentation shows a bearer token
	// for InvokeAgentRuntime and StopRuntimeSession only. If the command
	// interface refuses it, such an environment must use daemon "boxd",
	// whose session endpoint is documented for both.
	if isJWT(s.Env) && s.Principal != nil {
		token, err := b.hopToken(ctx, s)
		if err != nil {
			return nil, err
		}

		cfg.Credentials = aws.AnonymousCredentials{}
		cfg.APIOptions = append(cfg.APIOptions, smithyhttp.SetHeaderValue("Authorization", "Bearer "+token))
	}

	api := bedrockagentcore.NewFromConfig(cfg, func(o *bedrockagentcore.Options) {
		if b.endpoint != "" {
			o.BaseEndpoint = aws.String(b.endpoint)
		}
	})

	return &sdkClient{api: api}, nil
}

// hopToken mints the relay token for the runtime of s. The audience is the
// runtime's ARN: the runtime's JWT authorizer must list it as an allowed
// audience and trust the relay issuer.
func (b *Backend) hopToken(ctx context.Context, s box.Session) (string, error) {
	if b.relay == nil || s.Principal == nil {
		return "", core.Internal(errors.New("runtime: a relay token is needed but no relay or no principal is available"))
	}

	token, _, err := b.relay.Token(ctx, s.Principal, core.Hop{
		Audience: s.Env.Runtime.ARN,
		Scopes:   []string{core.ScopeBoxUse},
	})
	if err != nil {
		return "", err //nolint:wrapcheck // already a core error
	}

	return token, nil
}

// maxAnswer bounds the answer of an invocation that is read.
const maxAnswer = 64 << 10

func (c *sdkClient) invoke(ctx context.Context, t target, payload []byte) (string, []byte, error) {
	out, err := c.api.InvokeAgentRuntime(ctx, &bedrockagentcore.InvokeAgentRuntimeInput{
		AgentRuntimeArn:  aws.String(t.arn),
		Qualifier:        optional(t.qualifier),
		RuntimeSessionId: aws.String(t.sessionID),
		ContentType:      aws.String("application/json"),
		Accept:           aws.String("application/json"),
		Payload:          payload,
	})
	if err != nil {
		return "", nil, fmt.Errorf("InvokeAgentRuntime: %w", err)
	}

	noteRequest(ctx, out.ResultMetadata)

	var answer []byte

	if out.Response != nil {
		answer, _ = io.ReadAll(io.LimitReader(out.Response, maxAnswer))
		_, _ = io.Copy(io.Discard, io.LimitReader(out.Response, 1<<20))
		_ = out.Response.Close()
	}

	return aws.ToString(out.SessionEndpointUrl), answer, nil
}

func (c *sdkClient) command(
	ctx context.Context, t target, command string, timeout time.Duration, output func(stdout, stderr string),
) (int, bool, error) {
	out, err := c.api.InvokeAgentRuntimeCommand(ctx, &bedrockagentcore.InvokeAgentRuntimeCommandInput{
		AgentRuntimeArn:  aws.String(t.arn),
		Qualifier:        optional(t.qualifier),
		RuntimeSessionId: aws.String(t.sessionID),
		ContentType:      aws.String("application/json"),
		Accept:           aws.String("application/vnd.amazon.eventstream"),
		Body: &types.InvokeAgentRuntimeCommandRequestBody{
			Command: aws.String(command),
			Timeout: aws.Int32(int32(timeout / time.Second)), //nolint:gosec // at most 3600
		},
	}, func(o *bedrockagentcore.Options) {
		// A command is never sent twice: the session id does not make it
		// idempotent.
		o.RetryMaxAttempts = 1
	})
	if err != nil {
		return 0, false, fmt.Errorf("InvokeAgentRuntimeCommand: %w", err)
	}

	noteRequest(ctx, out.ResultMetadata)

	stream := out.GetStream()
	defer func() { _ = stream.Close() }()

	var stop *types.ContentStopEvent

	for ev := range stream.Events() {
		chunk, ok := ev.(*types.InvokeAgentRuntimeCommandStreamOutputMemberChunk)
		if !ok {
			continue
		}

		if d := chunk.Value.ContentDelta; d != nil {
			output(aws.ToString(d.Stdout), aws.ToString(d.Stderr))
		}

		if chunk.Value.ContentStop != nil {
			stop = chunk.Value.ContentStop
		}
	}

	err = stream.Err()
	if err != nil {
		return 0, false, fmt.Errorf("InvokeAgentRuntimeCommand stream: %w", err)
	}

	if stop == nil {
		return 0, false, errNoExit
	}

	return int(aws.ToInt32(stop.ExitCode)), stop.Status == types.CommandExecutionStatusTimedOut, nil
}

func (c *sdkClient) stop(ctx context.Context, t target, clientToken string) error {
	out, err := c.api.StopRuntimeSession(ctx, &bedrockagentcore.StopRuntimeSessionInput{
		AgentRuntimeArn:  aws.String(t.arn),
		Qualifier:        optional(t.qualifier),
		RuntimeSessionId: aws.String(t.sessionID),
		ClientToken:      aws.String(clientToken),
	})
	if err != nil {
		return fmt.Errorf("StopRuntimeSession: %w", err)
	}

	noteRequest(ctx, out.ResultMetadata)

	return nil
}

var errNoExit = errors.New("the command stream ended without an exit status")

func optional(s string) *string {
	if s == "" {
		return nil
	}

	return &s
}

func noteRequest(ctx context.Context, md middleware.Metadata) {
	if id, ok := awsmiddleware.GetRequestIDMetadata(md); ok {
		box.NoteAWSRequest(ctx, id)
	}
}

// errorCode is the AWS error code of err, or "".
func errorCode(err error) string {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode()
	}

	return ""
}

func httpStatus(err error) int {
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) {
		return respErr.HTTPStatusCode()
	}

	return 0
}

// isNotFound reports an AWS answer that the runtime or the session does not
// exist.
func isNotFound(err error) bool {
	return errorCode(err) == "ResourceNotFoundException" || httpStatus(err) == http.StatusNotFound
}

// isGone reports that an operation found the box's session gone.
func isGone(err error) bool {
	return errors.Is(err, box.ErrSessionGone)
}

// awsErr turns a failed AgentCore call into a core error. Whatever cannot be
// shown not to have happened is Unavailable: the result is unknown.
func awsErr(err error, what string) error {
	var coreErr *core.Error
	if errors.As(err, &coreErr) {
		return coreErr
	}

	wrapped := fmt.Errorf("runtime: %s: %w", what, err)

	switch errorCode(err) {
	case "ThrottlingException", "ServiceQuotaExceededException":
		q := core.Quota("the environment is at capacity; retry later", 2*time.Second)
		q.Cause = wrapped

		return q
	case "ValidationException", "AccessDeniedException", "ResourceNotFoundException":
		// The request was refused before it had any effect. The cause is
		// agentbox's configuration, not the caller's request.
		return core.Internal(wrapped)
	}

	return core.Unavailable("the environment did not answer; the result is not known", 2*time.Second, wrapped)
}

func fileBytes(f box.File) []byte {
	if f.Binary {
		return f.Data
	}

	return []byte(f.Text)
}

// fileOf returns content as text when it is valid UTF-8 without a NUL, and
// as binary data otherwise.
func fileOf(path string, data []byte) box.File {
	if utf8.Valid(data) && !containsNUL(data) {
		return box.File{Path: path, Text: string(data)}
	}

	return box.File{Path: path, Data: data, Binary: true}
}

func containsNUL(b []byte) bool {
	for _, c := range b {
		if c == 0 {
			return true
		}
	}

	return false
}

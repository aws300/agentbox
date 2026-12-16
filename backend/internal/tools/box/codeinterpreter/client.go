package codeinterpreter

import (
	"context"
	"errors"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	ac "github.com/aws/aws-sdk-go-v2/service/bedrockagentcore"
	actypes "github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"
	"github.com/aws/smithy-go/middleware"
)

// Client is the part of the AgentCore data plane this backend uses, reduced
// to plain values so that tests can fake it. Every method also returns the
// AWS request id when the service gave one, for the audit record.
type Client interface {
	// Start creates a session and returns its id.
	Start(ctx context.Context, in *ac.StartCodeInterpreterSessionInput) (sessionID, requestID string, err error)
	Stop(ctx context.Context, in *ac.StopCodeInterpreterSessionInput) (requestID string, err error)
	// Get returns the status of one session.
	Get(ctx context.Context, in *ac.GetCodeInterpreterSessionInput) (
		status actypes.CodeInterpreterSessionStatus, requestID string, err error)
	// List returns one page of the sessions of an interpreter.
	List(ctx context.Context, in *ac.ListCodeInterpreterSessionsInput) (
		items []actypes.CodeInterpreterSessionSummary, next *string, requestID string, err error)
	// Invoke runs one tool and calls each for every result event of the
	// response stream, in order.
	Invoke(ctx context.Context, in *ac.InvokeCodeInterpreterInput, each func(actypes.CodeInterpreterResult)) (
		requestID string, err error)
}

// sdkClient is Client on the AWS SDK.
type sdkClient struct {
	c *ac.Client
}

// newSDKClient builds a client from the AWS session of one call.
func newSDKClient(cfg aws.Config) Client {
	return sdkClient{c: ac.NewFromConfig(cfg)}
}

func requestID(md middleware.Metadata, err error) string {
	if err != nil {
		var re *awshttp.ResponseError
		if errors.As(err, &re) {
			return re.ServiceRequestID()
		}

		return ""
	}

	id, _ := awsmiddleware.GetRequestIDMetadata(md)

	return id
}

func (s sdkClient) Start(ctx context.Context, in *ac.StartCodeInterpreterSessionInput) (string, string, error) {
	out, err := s.c.StartCodeInterpreterSession(ctx, in)
	if err != nil {
		return "", requestID(middleware.Metadata{}, err), err //nolint:wrapcheck // classified by the caller
	}

	return aws.ToString(out.SessionId), requestID(out.ResultMetadata, nil), nil
}

func (s sdkClient) Stop(ctx context.Context, in *ac.StopCodeInterpreterSessionInput) (string, error) {
	out, err := s.c.StopCodeInterpreterSession(ctx, in)
	if err != nil {
		return requestID(middleware.Metadata{}, err), err //nolint:wrapcheck // classified by the caller
	}

	return requestID(out.ResultMetadata, nil), nil
}

func (s sdkClient) Get(
	ctx context.Context, in *ac.GetCodeInterpreterSessionInput,
) (actypes.CodeInterpreterSessionStatus, string, error) {
	out, err := s.c.GetCodeInterpreterSession(ctx, in)
	if err != nil {
		return "", requestID(middleware.Metadata{}, err), err //nolint:wrapcheck // classified by the caller
	}

	return out.Status, requestID(out.ResultMetadata, nil), nil
}

func (s sdkClient) List(
	ctx context.Context, in *ac.ListCodeInterpreterSessionsInput,
) ([]actypes.CodeInterpreterSessionSummary, *string, string, error) {
	out, err := s.c.ListCodeInterpreterSessions(ctx, in)
	if err != nil {
		return nil, nil, requestID(middleware.Metadata{}, err), err //nolint:wrapcheck // classified by the caller
	}

	return out.Items, out.NextToken, requestID(out.ResultMetadata, nil), nil
}

func (s sdkClient) Invoke(
	ctx context.Context, in *ac.InvokeCodeInterpreterInput, each func(actypes.CodeInterpreterResult),
) (string, error) {
	// A tool call is sent exactly once. The SDK's default retryer would
	// re-send it after a 5xx or a broken connection, which could run the
	// same code or command twice.
	out, err := s.c.InvokeCodeInterpreter(ctx, in, func(o *ac.Options) {
		o.Retryer = aws.NopRetryer{}
	})
	if err != nil {
		return requestID(middleware.Metadata{}, err), err //nolint:wrapcheck // classified by the caller
	}

	id := requestID(out.ResultMetadata, nil)

	stream := out.GetStream()
	defer func() { _ = stream.Close() }()

	for ev := range stream.Events() {
		if r, ok := ev.(*actypes.CodeInterpreterStreamOutputMemberResult); ok {
			each(r.Value)
		}
	}

	return id, stream.Err() //nolint:wrapcheck // classified by the caller
}

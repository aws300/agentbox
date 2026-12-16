package box

import (
	"context"
	"errors"
	"sync"
)

// ErrSessionGone is returned (wrapped) by a backend operation when the
// downstream session of the box no longer exists: it timed out, was stopped,
// or was never there. The service then records the box as stopped and tells
// the caller that the box has ended. It is never retried: a box is one
// session, and a new session would silently lose the box's files and state.
var ErrSessionGone = errors.New("box: downstream session is gone")

// CallTrace collects what a backend learns about its downstream calls, for
// the audit record of the step. A backend reports through NoteAWSRequest; a
// backend that does not report simply leaves the audit field empty.
type CallTrace struct {
	mu         sync.Mutex
	requestIDs []string
}

type callTraceKey struct{}

// WithCallTrace returns ctx carrying a new trace, and the trace.
func WithCallTrace(ctx context.Context) (context.Context, *CallTrace) {
	t := &CallTrace{}

	return context.WithValue(ctx, callTraceKey{}, t), t
}

// NoteAWSRequest records the AWS request id of a downstream call made for
// ctx. It does nothing when ctx carries no trace or id is empty.
func NoteAWSRequest(ctx context.Context, id string) {
	t, ok := ctx.Value(callTraceKey{}).(*CallTrace)
	if !ok || id == "" {
		return
	}

	t.mu.Lock()
	t.requestIDs = append(t.requestIDs, id)
	t.mu.Unlock()
}

// LastAWSRequestID returns the id of the last recorded call, or "".
func (t *CallTrace) LastAWSRequestID() string {
	if t == nil {
		return ""
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if len(t.requestIDs) == 0 {
		return ""
	}

	return t.requestIDs[len(t.requestIDs)-1]
}

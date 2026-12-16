package core

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Code is the outcome class of a failed call (docs/architecture.zh.md §7.4).
type Code int

const (
	// CodeInternal is an unexpected failure. Its message is not shown to callers.
	CodeInternal Code = iota
	// CodeInvalid is a malformed request.
	CodeInvalid
	// CodeUnauthenticated is a missing or unverifiable token: HTTP 401.
	CodeUnauthenticated
	// CodeForbidden is a missing scope or a policy denial: HTTP 403.
	CodeForbidden
	// CodeNotFound is a resource that does not exist or belongs to another
	// principal. The two are never told apart: HTTP 404.
	CodeNotFound
	// CodeConflict is a named creation with other parameters, or a name still
	// retained after a stop: HTTP 409.
	CodeConflict
	// CodeQuota is an exhausted quota or rate limit: HTTP 429 with Retry-After.
	CodeQuota
	// CodeUnavailable is a state store that cannot be reached or a creation
	// whose downstream result is not known yet: HTTP 503 with Retry-After.
	CodeUnavailable
	// CodeUnsupported is an operation the box's environment does not support.
	CodeUnsupported
	// CodeNotImplemented is an E2B call outside the declared subset: HTTP 501.
	CodeNotImplemented
)

// Error is the error every capability returns. Entrances translate it with
// GRPCStatus and HTTPStatus; anything that is not an *Error is CodeInternal.
type Error struct {
	Code Code
	// Message is safe to show to the caller. It never contains a token, a
	// ticket, a presigned address or a policy detail.
	Message string
	// RetryAfter is a hint for CodeQuota and CodeUnavailable.
	RetryAfter time.Duration
	// Cause is kept for logs only.
	Cause error
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.Cause)
	}

	return e.Message
}

func (e *Error) Unwrap() error { return e.Cause }

// GRPCStatus makes *Error a gRPC status error, so handlers can return it as is.
func (e *Error) GRPCStatus() *status.Status {
	return status.New(e.grpcCode(), e.Message)
}

func (e *Error) grpcCode() codes.Code {
	switch e.Code {
	case CodeInvalid:
		return codes.InvalidArgument
	case CodeUnauthenticated:
		return codes.Unauthenticated
	case CodeForbidden:
		return codes.PermissionDenied
	case CodeNotFound:
		return codes.NotFound
	case CodeConflict:
		return codes.AlreadyExists
	case CodeQuota:
		return codes.ResourceExhausted
	case CodeUnavailable:
		return codes.Unavailable
	case CodeUnsupported:
		return codes.FailedPrecondition
	case CodeNotImplemented:
		return codes.Unimplemented
	case CodeInternal:
		return codes.Internal
	}

	return codes.Internal
}

// HTTPStatus is the status of the error on the plain HTTP entrances.
func (e *Error) HTTPStatus() int {
	switch e.Code {
	case CodeInvalid:
		return http.StatusBadRequest
	case CodeUnauthenticated:
		return http.StatusUnauthorized
	case CodeForbidden:
		return http.StatusForbidden
	case CodeNotFound:
		return http.StatusNotFound
	case CodeConflict:
		return http.StatusConflict
	case CodeQuota:
		return http.StatusTooManyRequests
	case CodeUnavailable:
		return http.StatusServiceUnavailable
	case CodeUnsupported:
		return http.StatusUnprocessableEntity
	case CodeNotImplemented:
		return http.StatusNotImplemented
	case CodeInternal:
		return http.StatusInternalServerError
	}

	return http.StatusInternalServerError
}

// AsError returns err as an *Error. An error of another type becomes
// CodeInternal with a fixed message; its text stays in Cause.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}

	var e *Error
	if errors.As(err, &e) {
		return e
	}

	return &Error{Code: CodeInternal, Message: "internal error", Cause: err}
}

// IsCode reports whether err is an *Error with the given code.
func IsCode(err error, code Code) bool {
	var e *Error

	return errors.As(err, &e) && e.Code == code
}

// Invalid is a malformed request.
func Invalid(format string, args ...any) *Error {
	return &Error{Code: CodeInvalid, Message: fmt.Sprintf(format, args...)}
}

// Unauthenticated is a missing or unverifiable token.
func Unauthenticated(msg string) *Error {
	return &Error{Code: CodeUnauthenticated, Message: msg}
}

// Forbidden is a missing scope or a policy denial. The message is fixed: the
// policy detail is recorded in the audit log, not returned.
func Forbidden() *Error {
	return &Error{Code: CodeForbidden, Message: "not permitted"}
}

// NotFound is a resource that does not exist for this principal.
func NotFound(what string) *Error {
	return &Error{Code: CodeNotFound, Message: what + " not found"}
}

// Conflict is a name already used with other parameters, or still retained.
func Conflict(format string, args ...any) *Error {
	return &Error{Code: CodeConflict, Message: fmt.Sprintf(format, args...)}
}

// Quota is an exhausted quota or rate limit.
func Quota(msg string, retryAfter time.Duration) *Error {
	return &Error{Code: CodeQuota, Message: msg, RetryAfter: retryAfter}
}

// Unavailable is a dependency that cannot be reached, or a result that is not
// known yet.
func Unavailable(msg string, retryAfter time.Duration, cause error) *Error {
	return &Error{Code: CodeUnavailable, Message: msg, RetryAfter: retryAfter, Cause: cause}
}

// Unsupported is an operation the environment of the resource cannot do.
func Unsupported(format string, args ...any) *Error {
	return &Error{Code: CodeUnsupported, Message: fmt.Sprintf(format, args...)}
}

// NotImplemented is a call outside a declared subset.
func NotImplemented(what string) *Error {
	return &Error{Code: CodeNotImplemented, Message: what + " is not implemented"}
}

// Internal wraps an unexpected failure.
func Internal(cause error) *Error {
	return &Error{Code: CodeInternal, Message: "internal error", Cause: cause}
}

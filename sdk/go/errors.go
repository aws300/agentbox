package agentbox

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Code is the class of a failed call. The values are the Connect protocol's error codes.
type Code string

// Error codes. The comments give the HTTP status agentbox answers with.
const (
	CodeCanceled           Code = "canceled"
	CodeUnknown            Code = "unknown"
	CodeInvalidArgument    Code = "invalid_argument" // 400: a malformed request
	CodeDeadlineExceeded   Code = "deadline_exceeded"
	CodeNotFound           Code = "not_found"      // 404: missing, or not yours (never told apart)
	CodeAlreadyExists      Code = "already_exists" // 409: a name used with other parameters, or still retained
	CodePermissionDenied   Code = "permission_denied"
	CodeResourceExhausted  Code = "resource_exhausted"  // 429: over quota; see RetryAfter
	CodeFailedPrecondition Code = "failed_precondition" // the box's environment does not support the operation
	CodeAborted            Code = "aborted"
	CodeOutOfRange         Code = "out_of_range"
	CodeUnimplemented      Code = "unimplemented" // 501
	CodeInternal           Code = "internal"
	CodeUnavailable        Code = "unavailable" // 503: see RetryAfter and the retry rules in the README
	CodeDataLoss           Code = "data_loss"
	CodeUnauthenticated    Code = "unauthenticated" // 401: missing, invalid or expired token
)

// Error is every error returned by agentbox. Compare with errors.Is against the sentinels
// below, or use errors.As to read RetryAfter.
//
//	var e *agentbox.Error
//	if errors.As(err, &e) && e.Code == agentbox.CodeResourceExhausted { time.Sleep(e.RetryAfter) }
type Error struct {
	// Code is the class of the failure.
	Code Code
	// HTTPStatus is the HTTP status of the response, or 200 for an error at the end of a stream.
	HTTPStatus int
	// Message is the server's explanation. agentbox never puts a token, ticket or address in it.
	Message string
	// RetryAfter is the server's hint for CodeResourceExhausted and CodeUnavailable, or zero.
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Message == "" {
		return "agentbox: " + string(e.Code)
	}

	return fmt.Sprintf("agentbox: %s: %s", e.Code, e.Message)
}

// Is reports whether target is an *Error with the same code, so that
// errors.Is(err, agentbox.ErrNotFound) works.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)

	return ok && t.Code == e.Code
}

// Sentinels for errors.Is.
var (
	ErrUnauthenticated    = &Error{Code: CodeUnauthenticated}
	ErrPermissionDenied   = &Error{Code: CodePermissionDenied}
	ErrNotFound           = &Error{Code: CodeNotFound}
	ErrAlreadyExists      = &Error{Code: CodeAlreadyExists}
	ErrResourceExhausted  = &Error{Code: CodeResourceExhausted}
	ErrUnavailable        = &Error{Code: CodeUnavailable}
	ErrUnimplemented      = &Error{Code: CodeUnimplemented}
	ErrInvalidArgument    = &Error{Code: CodeInvalidArgument}
	ErrFailedPrecondition = &Error{Code: CodeFailedPrecondition}
)

// grpcCodes maps numeric codes (sent by some agentbox entrances) to names.
var grpcCodes = map[int]Code{
	1: CodeCanceled, 2: CodeUnknown, 3: CodeInvalidArgument, 4: CodeDeadlineExceeded,
	5: CodeNotFound, 6: CodeAlreadyExists, 7: CodePermissionDenied, 8: CodeResourceExhausted,
	9: CodeFailedPrecondition, 10: CodeAborted, 11: CodeOutOfRange, 12: CodeUnimplemented,
	13: CodeInternal, 14: CodeUnavailable, 15: CodeDataLoss, 16: CodeUnauthenticated,
}

func codeFromHTTP(status int) Code {
	switch status {
	case http.StatusBadRequest:
		return CodeInvalidArgument
	case http.StatusUnauthorized:
		return CodeUnauthenticated
	case http.StatusForbidden:
		return CodePermissionDenied
	case http.StatusNotFound:
		return CodeNotFound
	case http.StatusConflict:
		return CodeAlreadyExists
	case http.StatusUnprocessableEntity:
		return CodeFailedPrecondition
	case http.StatusTooManyRequests:
		return CodeResourceExhausted
	case http.StatusNotImplemented:
		return CodeUnimplemented
	case http.StatusServiceUnavailable, http.StatusBadGateway:
		return CodeUnavailable
	case http.StatusGatewayTimeout:
		return CodeDeadlineExceeded
	case 499:
		return CodeCanceled
	}

	return CodeUnknown
}

// wireError is the Connect error body. Code is a name, or a number on some entrances.
type wireError struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
}

func (w *wireError) code() Code {
	var name string
	if json.Unmarshal(w.Code, &name) == nil && name != "" {
		return Code(name)
	}

	var n int
	if json.Unmarshal(w.Code, &n) == nil {
		if c, ok := grpcCodes[n]; ok {
			return c
		}
	}

	return ""
}

// errorFromResponse builds an *Error from a non-200 response. The body is the Connect error
// JSON, a JSON error of another entrance, or anything else (a proxy's page), which is ignored.
func errorFromResponse(status int, header http.Header, body []byte) *Error {
	e := &Error{Code: codeFromHTTP(status), HTTPStatus: status}

	var w wireError
	if json.Unmarshal(body, &w) == nil {
		if c := w.code(); c != "" {
			e.Code = c
		}

		e.Message = w.Message
	}

	if e.Message == "" {
		e.Message = http.StatusText(status)
	}

	e.RetryAfter = parseRetryAfter(header.Get("Retry-After"))

	return e
}

// parseRetryAfter reads delay-seconds or an HTTP date.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}

	if s, err := strconv.Atoi(v); err == nil {
		if s < 0 {
			return 0
		}

		return time.Duration(s) * time.Second
	}

	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}

	return 0
}

package agentbox

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Connect streaming framing: every message is a 5-byte prefix (1 flag byte, 4-byte big-endian
// length) followed by the message. The last frame carries flagEndStream and a JSON object
// {"error": {...}, "metadata": {...}} instead of a message.
const (
	flagCompressed = 0x01
	flagEndStream  = 0x02
	maxFrame       = 16 << 20
)

func envelope(flags byte, msg []byte) []byte {
	b := make([]byte, 5+len(msg))
	b[0] = flags
	binary.BigEndian.PutUint32(b[1:5], uint32(len(msg))) //nolint:gosec // bounded by request limits
	copy(b[5:], msg)

	return b
}

type endStream struct {
	Error    *wireError          `json:"error"`
	Metadata map[string][]string `json:"metadata"`
}

// errIncomplete is a stream that ended without its end-of-stream frame: the result of the call
// is unknown. Executions are never retried by this SDK; do not retry one blindly either.
func errIncomplete(cause error) *Error {
	msg := "the stream ended before the server finished; the result is unknown and the call was not retried"
	if cause != nil {
		msg += " (" + cause.Error() + ")"
	}

	return &Error{Code: CodeUnknown, HTTPStatus: http.StatusOK, Message: msg}
}

// frames reads Connect streaming frames from a response body.
type frames struct {
	body io.ReadCloser
	done bool
}

// next returns the next message. At the end of the stream it returns io.EOF, or the error the
// server sent.
func (f *frames) next() ([]byte, error) {
	if f.done {
		return nil, io.EOF
	}

	var prefix [5]byte
	if _, err := io.ReadFull(f.body, prefix[:]); err != nil {
		f.done = true

		return nil, errIncomplete(err)
	}

	size := binary.BigEndian.Uint32(prefix[1:5])
	if size > maxFrame {
		f.done = true

		return nil, fmt.Errorf("agentbox: stream message of %d bytes exceeds the limit", size)
	}

	data := make([]byte, size)
	if _, err := io.ReadFull(f.body, data); err != nil {
		f.done = true

		return nil, errIncomplete(err)
	}

	flags := prefix[0]
	if flags&flagCompressed != 0 {
		f.done = true

		return nil, errors.New("agentbox: the server sent a compressed message, which was not requested")
	}

	if flags&flagEndStream == 0 {
		return data, nil
	}

	f.done = true

	return nil, endOfStream(data)
}

// endOfStream reads the end-of-stream message of a call: io.EOF, or the error the server
// ended the call with.
func endOfStream(data []byte) error {
	var end endStream
	if err := json.Unmarshal(data, &end); err != nil {
		return fmt.Errorf("agentbox: decode end of stream: %w", err)
	}

	if end.Error == nil {
		return io.EOF
	}

	e := &Error{Code: end.Error.code(), HTTPStatus: http.StatusOK, Message: end.Error.Message}
	if e.Code == "" {
		e.Code = CodeUnknown
	}

	for k, v := range end.Metadata {
		if strings.EqualFold(k, "retry-after") && len(v) > 0 {
			e.RetryAfter = parseRetryAfter(v[0])
		}
	}

	return e
}

func (f *frames) close() error { return f.body.Close() }

// source is where the messages of a stream come from: the body of a server-streaming call
// (frames) or a bidirectional call (wsCall).
type source interface {
	next() ([]byte, error)
	close() error
}

// stream is the common part of ExecStream and AgentStream.
type stream[T any] struct {
	f      source
	decode func([]byte) (T, error)
	cur    T
	err    error
}

func (s *stream[T]) next() bool {
	if s.err != nil {
		return false
	}

	data, err := s.f.next()
	if err != nil {
		if !errors.Is(err, io.EOF) {
			s.err = err
		}

		return false
	}

	v, err := s.decode(data)
	if err != nil {
		s.err = err

		return false
	}

	s.cur = v

	return true
}

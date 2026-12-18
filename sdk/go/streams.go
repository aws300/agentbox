package agentbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// The two bidirectional calls of a box. They run as Connect over WebSocket (websocket.go), so
// they work through any HTTP/1.1 path to agentbox, a browser's included.

// streamChunk is how many bytes of input one message carries. The server takes 1 MiB.
const streamChunk = 256 << 10

// ShellOptions configures an interactive shell.
type ShellOptions struct {
	// Cols and Rows are the size of the terminal. Zero: the box's default.
	Cols, Rows int
}

// Shell is the interactive shell of a box: a login shell on a terminal. It is an
// io.ReadWriteCloser: Read returns what the terminal prints, Write types into it.
//
// One goroutine may Read while another Writes and Resizes. Read returns io.EOF when the shell
// exited (Exited then reports true) or the stream ended without an error, and an *Error when
// agentbox ended it: CodeAborted with a message starting with "slow_reader" when the output
// was not read, CodeDeadlineExceeded with "max_stream_age" after one hour. Close ends the
// shell.
type Shell struct {
	call   *wsCall
	rest   []byte
	exited bool
	err    error
}

type termSize struct {
	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`
}

// Shell opens the interactive shell of a box. ctx bounds the whole session: cancelling it ends
// the shell. Environments without one (BoxCapabilities.Shell) answer CodeFailedPrecondition,
// which the first Read reports.
func (c *Client) Shell(ctx context.Context, boxID string, opts ShellOptions) (*Shell, error) {
	type start struct {
		BoxID string    `json:"boxId"`
		Size  *termSize `json:"size,omitempty"`
	}

	first := struct {
		Start start `json:"start"`
	}{start{BoxID: boxID}}
	if opts.Cols > 0 || opts.Rows > 0 {
		first.Start.Size = &termSize{Cols: opts.Cols, Rows: opts.Rows}
	}

	call, err := c.call(ctx, "BoxService", "Shell", first)
	if err != nil {
		return nil, err
	}

	return &Shell{call: call}, nil
}

// Read returns terminal output.
func (s *Shell) Read(p []byte) (int, error) {
	for len(s.rest) == 0 {
		if s.err != nil {
			return 0, s.err
		}

		data, err := s.call.next()
		if err != nil {
			s.err = err

			return 0, err
		}

		var m struct {
			Data []byte    `json:"data"`
			Exit *struct{} `json:"exit"`
		}
		if err = json.Unmarshal(data, &m); err != nil {
			s.err = fmt.Errorf("agentbox: decode shell output: %w", err)

			return 0, s.err
		}

		s.rest = m.Data
		if m.Exit != nil {
			s.exited = true
		}
	}

	n := copy(p, s.rest)
	s.rest = s.rest[n:]

	return n, nil
}

// Exited reports whether the shell exited by itself. It is meaningful once Read has returned
// io.EOF.
func (s *Shell) Exited() bool { return s.exited }

// Write sends terminal input.
func (s *Shell) Write(p []byte) (int, error) {
	return writeChunks(p, func(chunk []byte) error {
		return s.call.send(struct {
			Data []byte `json:"data"`
		}{chunk})
	})
}

// Resize sets the size of the terminal.
func (s *Shell) Resize(cols, rows int) error {
	return s.call.send(struct {
		Resize termSize `json:"resize"`
	}{termSize{Cols: cols, Rows: rows}})
}

// Close ends the shell and releases the connection. It is safe to call more than once.
func (s *Shell) Close() error {
	_ = s.call.closeSend()

	return s.call.close()
}

func writeChunks(p []byte, send func([]byte) error) (int, error) {
	written := 0

	for len(p) > 0 {
		n := min(len(p), streamChunk)
		if err := send(p[:n]); err != nil {
			return written, err
		}

		written += n
		p = p[n:]
	}

	return written, nil
}

// Signal is a signal for a running command.
type Signal string

// Signals of CommandStream.Signal.
const (
	SignalTerm Signal = "EXEC_SIGNAL_TERM"
	SignalKill Signal = "EXEC_SIGNAL_KILL"
)

// CommandStream is a running command that takes standard input. Its events are read like an
// ExecStream's (Next, Event, Err, Collect); Write feeds its standard input.
//
// One goroutine may read events while another writes. A command that reads its input to the
// end only exits after CloseStdin.
type CommandStream struct {
	ExecStream

	call *wsCall
}

// ExecuteCommandStream runs a shell command in the box and feeds its standard input while it
// runs. ctx bounds the whole call: cancelling it ends the command. The call is never retried.
//
// Only environments that can feed a running command take it (BoxCapabilities.Stdin). The
// others end the stream with CodeFailedPrecondition and a message that starts with
// "stdin_not_supported" (see IsStdinNotSupported): use ExecuteCommand there.
func (c *Client) ExecuteCommandStream(ctx context.Context, boxID string, req ExecuteCommandRequest) (*CommandStream, error) {
	type start struct {
		BoxID   string    `json:"boxId"`
		Command string    `json:"command"`
		Timeout *Duration `json:"timeout,omitempty"`
	}

	first := struct {
		Start start `json:"start"`
	}{start{BoxID: boxID, Command: req.Command}}
	if req.Timeout > 0 {
		d := Duration(req.Timeout)
		first.Start.Timeout = &d
	}

	call, err := c.call(ctx, "BoxService", "ExecuteCommandStream", first)
	if err != nil {
		return nil, err
	}

	return &CommandStream{
		ExecStream: ExecStream{s: stream[ExecEvent]{f: call, decode: decodeExec}},
		call:       call,
	}, nil
}

// Write sends bytes to the command's standard input.
func (s *CommandStream) Write(p []byte) (int, error) {
	return writeChunks(p, func(chunk []byte) error {
		return s.call.send(struct {
			Stdin []byte `json:"stdin"`
		}{chunk})
	})
}

// CloseStdin ends the command's standard input. The events keep coming until the command
// exits.
func (s *CommandStream) CloseStdin() error {
	return s.call.send(struct {
		CloseStdin bool `json:"closeStdin"`
	}{true})
}

// Signal sends a signal to the command.
func (s *CommandStream) Signal(sig Signal) error {
	return s.call.send(struct {
		Signal Signal `json:"signal"`
	}{sig})
}

// IsStdinNotSupported reports whether err is the refusal of ExecuteCommandStream by an
// environment that cannot feed a running command.
func IsStdinNotSupported(err error) bool {
	var e *Error

	return errors.As(err, &e) && e.Code == CodeFailedPrecondition && hasWord(e.Message, "stdin_not_supported")
}

// hasWord reports whether a server message starts with the reason word.
func hasWord(message, word string) bool {
	return len(message) >= len(word) && message[:len(word)] == word
}

var _ io.ReadWriteCloser = (*Shell)(nil)

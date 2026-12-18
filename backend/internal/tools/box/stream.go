package box

import (
	"bytes"
	"context"
	"errors"
	"io"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/aws300/agentbox/backend/internal/core"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
	"github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1/agentboxv1connect"
)

// This file is the two bidirectional streams of BoxService: Shell and
// ExecuteCommandStream. They are served like every other method of the
// service (authentication, validation of each message, metrics, drain), over
// gRPC, Connect on HTTP/2 and Connect over WebSocket, which is the form a
// browser uses.
//
// A stream is bounded in three ways, whatever its transport:
//
//   - Its first message must arrive within streamLimits.first.
//   - It lasts at most streamLimits.maxAge (AgentCore ends a streaming
//     connection to a box after 60 minutes; docs/architecture.zh.md §12).
//   - Its output goes through a queue of streamLimits.queue messages, sent by
//     one goroutine. When one Send blocks for streamLimits.stall the caller
//     is not reading: the call is cancelled, which ends the shell or the
//     command. Neither a goroutine nor the output of a box is then held for a
//     caller that has stopped reading; while the queue is full the box is not
//     read from either.

// CommandInput is one input of a running command (CommandRequest.Input). The
// values of the channel are applied in order; closing the channel closes the
// command's standard input. A backend stops reading the channel when the
// command ends.
type CommandInput struct {
	// Stdin are bytes for the standard input.
	Stdin []byte
	// CloseStdin ends the standard input, after Stdin.
	CloseStdin bool
	// Signal is sent to the command, last.
	Signal Signal
}

// Signal is a signal for a running command.
type Signal int

// Signals of CommandInput.
const (
	SignalNone Signal = iota
	SignalTerm
	SignalKill
)

// stdinNotSupported is the refusal of a command with input in an environment
// that cannot feed one. Its message starts with the word a caller matches.
func stdinNotSupported(environment string) *core.Error {
	return core.Unsupported(
		"stdin_not_supported: environment %q cannot feed a running command; use ExecuteCommand", environment)
}

// streamLimits bound one bidirectional stream.
type streamLimits struct {
	// first is how long the caller has to send the first message.
	first time.Duration
	// maxAge is how long a stream lasts at most.
	maxAge time.Duration
	// stall is how long one Send may block before the caller counts as not
	// reading.
	stall time.Duration
	// queue is how many messages wait to be sent.
	queue int
}

// The limits of a stream unless an option says otherwise. The first message
// has as long as the WebSocket form gives the message before it, the one
// with the request headers.
const (
	defaultFirstMessage = 10 * time.Second
	defaultMaxStreamAge = time.Hour
	defaultStreamStall  = 30 * time.Second
	defaultStreamQueue  = 32
)

func defaultStreamLimits() streamLimits {
	return streamLimits{
		first: defaultFirstMessage, maxAge: defaultMaxStreamAge, stall: defaultStreamStall, queue: defaultStreamQueue,
	}
}

const (
	// shellChunk is how much terminal output one message carries.
	shellChunk = 32 * 1024
	// maxTermDimension is the largest number of columns or rows.
	maxTermDimension = 1000
)

var (
	errSlowReader   = errors.New("box: the caller does not read the stream")
	errMaxStreamAge = errors.New("box: the stream reached its maximum age")
)

// outbox sends the messages of one stream from one goroutine.
type outbox[T any] struct {
	ctx   context.Context //nolint:containedctx // the lifetime of the stream
	fail  context.CancelCauseFunc
	send  func(*T) error
	stall time.Duration
	queue chan *T
	// done is closed when the sending goroutine has returned.
	done chan struct{}
}

func newOutbox[T any](
	ctx context.Context, fail context.CancelCauseFunc, send func(*T) error, lim streamLimits,
) *outbox[T] {
	o := &outbox[T]{
		ctx: ctx, fail: fail, send: send, stall: lim.stall,
		queue: make(chan *T, lim.queue), done: make(chan struct{}),
	}

	go o.run()

	return o
}

// run sends what is queued. A Send that blocks for stall cancels the stream;
// the Send itself returns when the transport ends the call, which it does
// once the handler has returned.
func (o *outbox[T]) run() {
	defer close(o.done)

	for {
		var (
			m  *T
			ok bool
		)

		select {
		case <-o.ctx.Done():
			return
		case m, ok = <-o.queue:
		}

		if !ok {
			return
		}

		watchdog := time.AfterFunc(o.stall, func() { o.fail(errSlowReader) })
		err := o.send(m)

		if !watchdog.Stop() {
			return
		}

		if err != nil {
			o.fail(err)

			return
		}
	}
}

// put queues m. It waits while the queue is full, and reports false when the
// stream has ended instead.
func (o *outbox[T]) put(m *T) bool {
	select {
	case o.queue <- m:
		return true
	case <-o.ctx.Done():
		return false
	}
}

// flush sends what is queued and returns when it is sent or the stream has
// ended. Nothing may be put afterwards.
func (o *outbox[T]) flush() {
	close(o.queue)

	select {
	case <-o.done:
	case <-o.ctx.Done():
	}
}

// bidi is one bidirectional stream being served.
type bidi[In, Out any] struct {
	parent context.Context //nolint:containedctx // the context of the call
	ctx    context.Context //nolint:containedctx // parent, bounded by the limits
	cancel context.CancelCauseFunc
	stop   context.CancelFunc
	lim    streamLimits
	// in carries the caller's messages. It is closed when the caller ended
	// its side, or when the stream failed (ctx is then done).
	in  chan *In
	out *outbox[Out]
}

// openBidi starts the two pumps of a stream. recv and send are the
// stream's own: Recv and Send of a gRPC stream, Receive and Send of a Connect
// stream. Both pumps end at the latest when the handler has returned and the
// transport has ended the call.
func openBidi[In, Out any](
	parent context.Context, lim streamLimits, recv func() (*In, error), send func(*Out) error,
) *bidi[In, Out] {
	ctx, cancel := context.WithCancelCause(parent)
	ctx, stop := context.WithTimeoutCause(ctx, lim.maxAge, errMaxStreamAge)

	d := &bidi[In, Out]{parent: parent, ctx: ctx, cancel: cancel, stop: stop, lim: lim, in: make(chan *In)}
	d.out = newOutbox(ctx, cancel, send, lim)

	go func() {
		defer close(d.in)

		for {
			m, err := recv()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					cancel(err)
				}

				return
			}

			select {
			case d.in <- m:
			case <-ctx.Done():
				return
			}
		}
	}()

	return d
}

// close ends the stream's context. Call it when the handler returns.
func (d *bidi[In, Out]) close() {
	d.cancel(nil)
	d.stop()
}

// first waits for the first message of the caller.
func (d *bidi[In, Out]) first() (*In, error) {
	timer := time.NewTimer(d.lim.first)
	defer timer.Stop()

	select {
	case m, ok := <-d.in:
		if !ok {
			if d.ctx.Err() != nil {
				return nil, d.err()
			}

			return nil, rpcError(core.Invalid("the first message must be start"))
		}

		return m, nil
	case <-timer.C:
		return nil, status.Error(codes.DeadlineExceeded,
			"first_message_timeout: the first message did not arrive within "+d.lim.first.String())
	case <-d.ctx.Done():
		return nil, d.err()
	}
}

// err is the status a stream whose context is done ends with.
func (d *bidi[In, Out]) err() error {
	cause := context.Cause(d.ctx)

	switch {
	case errors.Is(cause, errSlowReader):
		return status.Error(codes.Aborted,
			"slow_reader: the stream was ended because its output was not read for "+d.lim.stall.String())
	case errors.Is(cause, errMaxStreamAge):
		return status.Error(codes.DeadlineExceeded,
			"max_stream_age: a stream lasts at most "+d.lim.maxAge.String()+"; open a new one")
	case d.parent.Err() != nil:
		// The caller left, its deadline passed, or the server drains.
		return status.FromContextError(d.parent.Err()).Err()
	case cause != nil && !errors.Is(cause, context.Canceled):
		// What Recv or Send reported: a refused message, a broken transport.
		return cause //nolint:wrapcheck // the status of the stream itself
	}

	return status.Error(codes.Canceled, "the stream ended")
}

// finish flushes the output of a stream that ended by itself.
func (d *bidi[In, Out]) finish() error {
	d.out.flush()

	if d.ctx.Err() != nil {
		return d.err()
	}

	return nil
}

// Shell implements BoxService over gRPC.
func (h *Handler) Shell(stream grpc.BidiStreamingServer[agentboxv1.ShellRequest, agentboxv1.ShellResponse]) error {
	return h.shell(stream.Context(), stream.Recv, stream.Send)
}

// Shell implements BoxService for Connect, over HTTP/2 and over WebSocket.
func (h connectHandler) Shell(ctx context.Context, stream agentboxv1connect.BoxServiceShellServerStream) error {
	return h.shell(ctx, stream.Receive, stream.Send)
}

func (h *Handler) shell(
	ctx context.Context,
	recv func() (*agentboxv1.ShellRequest, error), send func(*agentboxv1.ShellResponse) error,
) error {
	d := openBidi(ctx, h.limits, recv, send)
	defer d.close()

	first, err := d.first()
	if err != nil {
		return err
	}

	start := first.GetStart()
	if start == nil {
		return rpcError(core.Invalid("the first message must be start"))
	}

	// Authorized here, as the caller of this call, on every stream.
	sh, err := h.api.Shell(d.ctx, start.GetBoxId(), termSize(start.GetSize()))
	if err != nil {
		return rpcError(err)
	}

	defer func() { _ = sh.Close() }()

	// Closing the shell is what unblocks a read or a write on it.
	defer context.AfterFunc(d.ctx, func() { _ = sh.Close() })()

	exited := shellOutput(sh, d.out)
	gone := status.Error(codes.Unavailable, "the connection to the shell of the box ended")

	for {
		select {
		case <-d.ctx.Done():
			return d.err()
		case rerr := <-exited:
			switch {
			case d.ctx.Err() != nil:
				return d.err()
			case errors.As(rerr, new(*core.Error)):
				// The box was stopped: the reason, not the end of a shell.
				return rpcError(rerr)
			case !errors.Is(rerr, io.EOF):
				return gone
			}

			d.out.put(&agentboxv1.ShellResponse{Output: &agentboxv1.ShellResponse_Exit{Exit: &agentboxv1.ShellExit{}}})

			return d.finish()
		case m, ok := <-d.in:
			if !ok {
				// The caller ended its side: nothing more will be typed.
				return d.finish()
			}

			err = shellInput(sh, m)

			switch {
			case err == nil:
			case d.ctx.Err() != nil:
				return d.err()
			case errors.Is(err, errShellWrite):
				// The reader knows why, when the box was stopped.
				select {
				case rerr := <-exited:
					if errors.As(rerr, new(*core.Error)) {
						return rpcError(rerr)
					}
				case <-time.After(shellGoneWait):
				}

				return gone
			default:
				return rpcError(err)
			}
		}
	}
}

// shellGoneWait is how long a failed write waits for the reader's account of
// why the shell is gone.
const shellGoneWait = time.Second

// errShellWrite is a write the shell of the box did not take.
var errShellWrite = errors.New("box: the shell did not take the input")

// shellOutput forwards what the shell prints to the caller, and reports how
// the shell ended: io.EOF when it exited. It ends when the shell is closed.
func shellOutput(sh ShellConn, out *outbox[agentboxv1.ShellResponse]) <-chan error {
	exited := make(chan error, 1)

	go func() {
		buf := make([]byte, shellChunk)

		for {
			n, rerr := sh.Read(buf)
			if n > 0 && !out.put(&agentboxv1.ShellResponse{
				Output: &agentboxv1.ShellResponse_Data{Data: bytes.Clone(buf[:n])},
			}) {
				return
			}

			if rerr != nil {
				exited <- rerr

				return
			}
		}
	}()

	return exited
}

// shellInput applies one message of the caller after the first.
func shellInput(sh ShellConn, m *agentboxv1.ShellRequest) error {
	switch in := m.GetInput().(type) {
	case *agentboxv1.ShellRequest_Data:
		_, err := sh.Write(in.Data)
		if err != nil {
			return errShellWrite
		}
	case *agentboxv1.ShellRequest_Resize:
		_ = sh.Resize(termSize(in.Resize))
	default:
		return core.Invalid("start is the first message, and only the first")
	}

	return nil
}

// termSize keeps a terminal dimension sane; 0 means the backend's default.
func termSize(s *agentboxv1.TerminalSize) TermSize {
	clamp := func(n uint32) int {
		if n > maxTermDimension {
			return 0
		}

		return int(n)
	}

	return TermSize{Cols: clamp(s.GetCols()), Rows: clamp(s.GetRows())}
}

// ExecuteCommandStream implements BoxService over gRPC.
func (h *Handler) ExecuteCommandStream(
	stream grpc.BidiStreamingServer[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse],
) error {
	return h.executeCommandStream(stream.Context(), stream.Recv, stream.Send)
}

// ExecuteCommandStream implements BoxService for Connect, over HTTP/2 and
// over WebSocket.
func (h connectHandler) ExecuteCommandStream(
	ctx context.Context, stream agentboxv1connect.BoxServiceExecuteCommandStreamServerStream,
) error {
	return h.executeCommandStream(ctx, stream.Receive, stream.Send)
}

func (h *Handler) executeCommandStream(
	ctx context.Context,
	recv func() (*agentboxv1.ExecuteCommandStreamRequest, error),
	send func(*agentboxv1.ExecuteCommandStreamResponse) error,
) error {
	d := openBidi(ctx, h.limits, recv, send)
	defer d.close()

	first, err := d.first()
	if err != nil {
		return err
	}

	start := first.GetStart()
	if start == nil {
		return rpcError(core.Invalid("the first message must be start"))
	}

	input := make(chan CommandInput)

	go commandInputs(d, input)

	creq := CommandRequest{Command: start.GetCommand(), Timeout: start.GetTimeout().AsDuration(), Input: input}

	err = h.api.ExecuteCommand(d.ctx, start.GetBoxId(), creq, func(ev Event) {
		d.out.put(&agentboxv1.ExecuteCommandStreamResponse{Event: eventToProto(ev)})
	})

	switch {
	case d.ctx.Err() != nil:
		return d.err()
	case err != nil:
		return rpcError(err)
	}

	return d.finish()
}

// commandInputs forwards the caller's messages after the first to the
// command, until the caller ends its side, which ends the standard input, or
// the stream ends.
func commandInputs(
	d *bidi[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse], input chan<- CommandInput,
) {
	for {
		var (
			m    *agentboxv1.ExecuteCommandStreamRequest
			more bool
		)

		select {
		case <-d.ctx.Done():
			return
		case m, more = <-d.in:
		}

		if !more {
			// A failed stream is not an end of input.
			if d.ctx.Err() == nil {
				close(input)
			}

			return
		}

		in, ok := commandInput(m)
		if !ok {
			d.cancel(rpcError(core.Invalid("start is the first message, and only the first")))

			return
		}

		select {
		case input <- in:
		case <-d.ctx.Done():
			return
		}
	}
}

func commandInput(m *agentboxv1.ExecuteCommandStreamRequest) (CommandInput, bool) {
	switch in := m.GetInput().(type) {
	case *agentboxv1.ExecuteCommandStreamRequest_Stdin:
		return CommandInput{Stdin: in.Stdin}, true
	case *agentboxv1.ExecuteCommandStreamRequest_CloseStdin:
		return CommandInput{CloseStdin: in.CloseStdin}, true
	case *agentboxv1.ExecuteCommandStreamRequest_Signal:
		switch in.Signal {
		case agentboxv1.ExecSignal_EXEC_SIGNAL_TERM:
			return CommandInput{Signal: SignalTerm}, true
		case agentboxv1.ExecSignal_EXEC_SIGNAL_KILL:
			return CommandInput{Signal: SignalKill}, true
		case agentboxv1.ExecSignal_EXEC_SIGNAL_UNSPECIFIED:
		}
	}

	return CommandInput{}, false
}

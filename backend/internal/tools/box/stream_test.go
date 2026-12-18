package box

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/aws300/agentbox/backend/internal/core"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
)

// streamAPI is the part of API the two streams call.
type streamAPI struct {
	API

	shell   func(boxID string, size TermSize) (ShellConn, error)
	command func(ctx context.Context, boxID string, req CommandRequest, emit func(Event)) error
}

func (a streamAPI) Shell(_ context.Context, boxID string, size TermSize) (ShellConn, error) {
	return a.shell(boxID, size)
}

func (a streamAPI) ExecuteCommand(ctx context.Context, boxID string, req CommandRequest, emit func(Event)) error {
	return a.command(ctx, boxID, req, emit)
}

// pipeShell is a shell whose output the test writes and whose input the test
// reads.
type pipeShell struct {
	out     chan []byte // what the shell prints; closed: the shell exited
	in      chan []byte
	sizes   chan TermSize
	closed  chan struct{}
	once    sync.Once
	reads   atomic.Int64
	endless bool // prints for ever
}

func newPipeShell() *pipeShell {
	return &pipeShell{
		out: make(chan []byte, 16), in: make(chan []byte, 16), sizes: make(chan TermSize, 4),
		closed: make(chan struct{}),
	}
}

func (s *pipeShell) Read(p []byte) (int, error) {
	s.reads.Add(1)

	if s.endless {
		select {
		case <-s.closed:
			return 0, errors.New("closed")
		default:
			return len(p), nil
		}
	}

	select {
	case b, ok := <-s.out:
		if !ok {
			return 0, io.EOF
		}

		return copy(p, b), nil
	case <-s.closed:
		return 0, errors.New("closed")
	}
}

func (s *pipeShell) Write(p []byte) (int, error) {
	s.in <- append([]byte(nil), p...)

	return len(p), nil
}

func (s *pipeShell) Resize(size TermSize) error {
	s.sizes <- size

	return nil
}

func (s *pipeShell) Close() error {
	s.once.Do(func() { close(s.closed) })

	return nil
}

// client is the caller's side of a stream served by a handler function.
type client[In, Out any] struct {
	in  chan *In
	out chan *Out
	// stalled makes Send block until released, as a caller that has stopped
	// reading does once the transport's buffers are full.
	stalled  atomic.Bool
	released chan struct{}
	sends    atomic.Int64
}

func newClient[In, Out any]() *client[In, Out] {
	return &client[In, Out]{in: make(chan *In, 16), out: make(chan *Out, 1024), released: make(chan struct{})}
}

func (c *client[In, Out]) recv() (*In, error) {
	m, ok := <-c.in
	if !ok {
		return nil, io.EOF
	}

	return m, nil
}

func (c *client[In, Out]) send(m *Out) error {
	c.sends.Add(1)

	if c.stalled.Load() {
		<-c.released

		return errors.New("the call has ended")
	}

	c.out <- m

	return nil
}

func testLimits() streamLimits {
	return streamLimits{first: 2 * time.Second, maxAge: time.Minute, stall: 150 * time.Millisecond, queue: 4}
}

func shellStart(boxID string, cols, rows uint32) *agentboxv1.ShellRequest {
	return &agentboxv1.ShellRequest{Input: &agentboxv1.ShellRequest_Start{Start: &agentboxv1.ShellStart{
		BoxId: boxID, Size: &agentboxv1.TerminalSize{Cols: cols, Rows: rows},
	}}}
}

func wantStatusWord(t *testing.T, err error, code codes.Code, word string) {
	t.Helper()

	st, _ := status.FromError(err)
	if st.Code() != code || !strings.HasPrefix(st.Message(), word) {
		t.Fatalf("error = %v, want %s with a message starting with %q", err, code, word)
	}
}

func TestShellStream(t *testing.T) {
	t.Parallel()

	sh := newPipeShell()

	var opened struct {
		boxID string
		size  TermSize
	}

	h := &Handler{limits: testLimits(), api: streamAPI{shell: func(boxID string, size TermSize) (ShellConn, error) {
		opened.boxID, opened.size = boxID, size

		return sh, nil
	}}}

	c := newClient[agentboxv1.ShellRequest, agentboxv1.ShellResponse]()
	done := make(chan error, 1)

	go func() { done <- h.shell(context.Background(), c.recv, c.send) }()

	c.in <- shellStart("b1", 120, 40)
	c.in <- &agentboxv1.ShellRequest{Input: &agentboxv1.ShellRequest_Data{Data: []byte("ls\n")}}

	if got := string(<-sh.in); got != "ls\n" {
		t.Fatalf("shell input = %q", got)
	}

	if opened.boxID != "b1" || opened.size != (TermSize{Cols: 120, Rows: 40}) {
		t.Fatalf("opened = %+v", opened)
	}

	c.in <- &agentboxv1.ShellRequest{Input: &agentboxv1.ShellRequest_Resize{Resize: &agentboxv1.TerminalSize{Cols: 80, Rows: 24}}}

	if got := <-sh.sizes; got != (TermSize{Cols: 80, Rows: 24}) {
		t.Fatalf("resize = %+v", got)
	}

	sh.out <- []byte("file\n")

	if got := string((<-c.out).GetData()); got != "file\n" {
		t.Fatalf("output = %q", got)
	}

	close(sh.out) // the shell exits

	if m := <-c.out; m.GetExit() == nil {
		t.Fatalf("last message = %v, want exit", m)
	}

	if err := <-done; err != nil {
		t.Fatalf("Shell = %v", err)
	}

	select {
	case <-sh.closed:
	default:
		t.Fatal("the shell was not closed")
	}
}

// The caller ending its side ends the shell, without an error.
func TestShellStreamCallerLeaves(t *testing.T) {
	t.Parallel()

	sh := newPipeShell()
	h := &Handler{limits: testLimits(), api: streamAPI{shell: func(string, TermSize) (ShellConn, error) { return sh, nil }}}
	c := newClient[agentboxv1.ShellRequest, agentboxv1.ShellResponse]()

	c.in <- shellStart("b1", 0, 0)
	close(c.in)

	if err := h.shell(context.Background(), c.recv, c.send); err != nil {
		t.Fatalf("Shell = %v", err)
	}

	<-sh.closed
}

func TestStreamFirstMessage(t *testing.T) {
	t.Parallel()

	refuse := streamAPI{shell: func(string, TermSize) (ShellConn, error) {
		return nil, core.Unsupported("environment %q has no interactive shell", "code")
	}}

	lim := testLimits()
	lim.first = 50 * time.Millisecond
	h := &Handler{limits: lim, api: refuse}

	// No message at all.
	c := newClient[agentboxv1.ShellRequest, agentboxv1.ShellResponse]()
	wantStatusWord(t, h.shell(context.Background(), c.recv, c.send), codes.DeadlineExceeded, "first_message_timeout")

	// Something else than start.
	c = newClient[agentboxv1.ShellRequest, agentboxv1.ShellResponse]()
	c.in <- &agentboxv1.ShellRequest{Input: &agentboxv1.ShellRequest_Data{Data: []byte("x")}}
	wantStatusWord(t, h.shell(context.Background(), c.recv, c.send), codes.InvalidArgument, "the first message must be start")

	// The refusal of the box API is the status of the call.
	c = newClient[agentboxv1.ShellRequest, agentboxv1.ShellResponse]()
	c.in <- shellStart("b1", 0, 0)
	wantStatusWord(t, h.shell(context.Background(), c.recv, c.send), codes.FailedPrecondition, "environment")

	// A caller that has left.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c = newClient[agentboxv1.ShellRequest, agentboxv1.ShellResponse]()
	wantStatusWord(t, h.shell(ctx, c.recv, c.send), codes.Canceled, "")
}

// A caller that stops reading is cut off: the handler returns, the shell is
// closed, at most the queue and one message of output are held, and the
// sending goroutine ends once the transport has ended the call.
func TestShellStreamSlowReader(t *testing.T) {
	t.Parallel()

	sh := newPipeShell()
	sh.endless = true

	lim := testLimits()
	h := &Handler{limits: lim, api: streamAPI{shell: func(string, TermSize) (ShellConn, error) { return sh, nil }}}

	c := newClient[agentboxv1.ShellRequest, agentboxv1.ShellResponse]()
	c.stalled.Store(true)
	c.in <- shellStart("b1", 0, 0)

	begin := time.Now()
	err := h.shell(context.Background(), c.recv, c.send)
	wantStatusWord(t, err, codes.Aborted, "slow_reader")

	if took := time.Since(begin); took < lim.stall || took > 20*lim.stall {
		t.Errorf("the stream was cut after %s, stall is %s", took, lim.stall)
	}

	select {
	case <-sh.closed:
	default:
		t.Fatal("the shell was not closed")
	}

	// One message in Send, the queue, and one being put: nothing more was
	// read from the shell while the caller did not read.
	if reads := sh.reads.Load(); reads > int64(lim.queue)+3 {
		t.Errorf("%d chunks were read from the shell for a caller that reads nothing", reads)
	}

	if sends := c.sends.Load(); sends != 1 {
		t.Errorf("Send was called %d times", sends)
	}
}

// The outbox's goroutine is held only as long as the transport holds Send.
func TestOutboxEndsWithTheCall(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	release := make(chan struct{})
	o := newOutbox(ctx, cancel, func(*int) error {
		<-release

		return errors.New("the call has ended")
	}, testLimits())

	one := 1
	if !o.put(&one) {
		t.Fatal("put on an open stream")
	}

	<-ctx.Done()

	if !errors.Is(context.Cause(ctx), errSlowReader) {
		t.Fatalf("cause = %v", context.Cause(ctx))
	}

	// While the queue has room a put may still succeed (both cases of its
	// select are ready); it never waits, and a full queue always refuses.
	refused := false

	for range 100 * testLimits().queue {
		if !o.put(&one) {
			refused = true

			break
		}
	}

	if !refused {
		t.Fatal("put kept queueing on a stream that has ended")
	}

	select {
	case <-o.done:
		t.Fatal("the sender returned while Send was blocked")
	default:
	}

	close(release) // what the transport does when the handler has returned

	select {
	case <-o.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the sender did not end with the call")
	}
}

func TestShellStreamMaxAge(t *testing.T) {
	t.Parallel()

	sh := newPipeShell()
	lim := testLimits()
	lim.maxAge = 100 * time.Millisecond
	h := &Handler{limits: lim, api: streamAPI{shell: func(string, TermSize) (ShellConn, error) { return sh, nil }}}

	c := newClient[agentboxv1.ShellRequest, agentboxv1.ShellResponse]()
	c.in <- shellStart("b1", 0, 0)

	wantStatusWord(t, h.shell(context.Background(), c.recv, c.send), codes.DeadlineExceeded, "max_stream_age")
	<-sh.closed
}

func execStart(boxID, command string) *agentboxv1.ExecuteCommandStreamRequest {
	return &agentboxv1.ExecuteCommandStreamRequest{Input: &agentboxv1.ExecuteCommandStreamRequest_Start{
		Start: &agentboxv1.ExecuteCommandRequest{BoxId: boxID, Command: command},
	}}
}

func stdin(s string) *agentboxv1.ExecuteCommandStreamRequest {
	return &agentboxv1.ExecuteCommandStreamRequest{Input: &agentboxv1.ExecuteCommandStreamRequest_Stdin{Stdin: []byte(s)}}
}

// cat is a command that prints its input and exits when it ends; a signal
// ends it with 143.
func cat(ctx context.Context, _ string, req CommandRequest, emit func(Event)) error {
	if req.Input == nil {
		return errors.New("no input")
	}

	for {
		select {
		case <-ctx.Done():
			return core.Unavailable("the result is not known", 0, ctx.Err())
		case in, ok := <-req.Input:
			if len(in.Stdin) > 0 {
				emit(Event{Stdout: string(in.Stdin)})
			}

			if in.Signal != SignalNone {
				emit(Event{Exit: &Exit{Code: 143}})

				return nil
			}

			if !ok || in.CloseStdin {
				emit(Event{Exit: &Exit{Code: 0}})

				return nil
			}
		}
	}
}

func TestExecuteCommandStream(t *testing.T) {
	t.Parallel()

	h := &Handler{limits: testLimits(), api: streamAPI{command: cat}}

	run := func(end func(c *client[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse])) (string, int32) {
		c := newClient[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse]()
		c.in <- execStart("b1", "cat")
		c.in <- stdin("one ")
		c.in <- stdin("two")
		end(c)

		if err := h.executeCommandStream(context.Background(), c.recv, c.send); err != nil {
			t.Fatalf("ExecuteCommandStream = %v", err)
		}

		close(c.out)

		var (
			out  strings.Builder
			exit int32 = -1
		)

		for m := range c.out {
			out.WriteString(m.GetEvent().GetStdout())

			if e := m.GetEvent().GetExit(); e != nil {
				exit = e.GetExitCode()
			}
		}

		return out.String(), exit
	}

	// The end of the request side is the end of the input.
	if out, exit := run(func(c *client[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse]) {
		close(c.in)
	}); out != "one two" || exit != 0 {
		t.Errorf("half-close: output %q, exit %d", out, exit)
	}

	if out, exit := run(func(c *client[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse]) {
		c.in <- &agentboxv1.ExecuteCommandStreamRequest{Input: &agentboxv1.ExecuteCommandStreamRequest_CloseStdin{CloseStdin: true}}
	}); out != "one two" || exit != 0 {
		t.Errorf("close_stdin: output %q, exit %d", out, exit)
	}

	if out, exit := run(func(c *client[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse]) {
		c.in <- &agentboxv1.ExecuteCommandStreamRequest{Input: &agentboxv1.ExecuteCommandStreamRequest_Signal{
			Signal: agentboxv1.ExecSignal_EXEC_SIGNAL_TERM,
		}}
	}); out != "one two" || exit != 143 {
		t.Errorf("signal: output %q, exit %d", out, exit)
	}

	// A second start is refused, and the command is ended.
	c := newClient[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse]()
	c.in <- execStart("b1", "cat")
	c.in <- execStart("b1", "cat")
	wantStatusWord(t, h.executeCommandStream(context.Background(), c.recv, c.send), codes.InvalidArgument, "start is the first")
}

// A command whose output is not read is ended.
func TestExecuteCommandStreamSlowReader(t *testing.T) {
	t.Parallel()

	var emitted atomic.Int64

	ended := make(chan struct{})
	h := &Handler{limits: testLimits(), api: streamAPI{
		command: func(ctx context.Context, _ string, _ CommandRequest, emit func(Event)) error {
			defer close(ended)

			for ctx.Err() == nil {
				emit(Event{Stdout: "y\n"})
				emitted.Add(1)
			}

			return core.Unavailable("the result is not known", 0, ctx.Err())
		},
	}}

	c := newClient[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse]()
	c.stalled.Store(true)
	c.in <- execStart("b1", "yes")

	wantStatusWord(t, h.executeCommandStream(context.Background(), c.recv, c.send), codes.Aborted, "slow_reader")
	<-ended

	if n := emitted.Load(); n > int64(testLimits().queue)+3 {
		t.Errorf("%d events were taken from a command whose caller reads nothing", n)
	}
}

// An environment that cannot feed a command refuses one with input, by a
// word, before anything runs; the same command without input runs.
func TestStdinNotSupported(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	h := NewHandler(f.svc, nil)

	c := newClient[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse]()
	c.in <- execStart(b.ID, "cat")

	wantStatusWord(t, h.executeCommandStream(f.ctx("a"), c.recv, c.send), codes.FailedPrecondition, "stdin_not_supported")

	if got := boxToProto(b).GetCapabilities().GetStdin(); got {
		t.Error("the code environment reports stdin")
	}

	err := f.svc.ExecuteCommand(f.ctx("a"), b.ID, CommandRequest{Command: "true"}, func(Event) {})
	if err != nil {
		t.Fatalf("ExecuteCommand without input: %v", err)
	}
}

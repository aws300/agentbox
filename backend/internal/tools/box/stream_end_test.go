package box

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/aws300/agentbox/backend/internal/core"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
)

// The two bidirectional streams and the end of their box: a box that is
// stopping (its workspace is being flushed) takes no new stream, and an open
// one is ended with the word box_ended, well before the send watchdog.

// stoppingFixture is a mounted box whose flush lasts until release is closed.
func stoppingFixture(t *testing.T) (*wsFixture, *Box, chan struct{}) {
	t.Helper()

	w := newWSFixture(t)
	w.svc.endWatchEvery = 10 * time.Millisecond
	w.rt.caps.Stdin = true
	b := w.create(t, "a", "conv", apA)

	release := make(chan struct{})
	w.ws.flush = func(int, time.Duration) (FlushResult, error) {
		<-release

		return FlushResult{Outcome: FlushDone}, nil
	}

	t.Cleanup(func() { close(release) })

	return w, b, release
}

func (w *wsFixture) stopNow(t *testing.T, id string) {
	t.Helper()

	got, err := w.svc.Stop(w.wctx("a"), id)
	if err != nil || got.State != core.StateStopping {
		t.Fatalf("Stop = %+v, %v; want stopping", got, err)
	}
}

func TestStoppingBoxRefusesStreams(t *testing.T) {
	t.Parallel()

	w, b, _ := stoppingFixture(t)
	w.stopNow(t, b.ID)

	h := &Handler{limits: testLimits(), api: w.svc}

	// The same refusal as every other call on a box that is stopping.
	plain := w.svc.ExecuteCommand(w.wctx("a"), b.ID, CommandRequest{Command: "true"}, discard)
	wantCode(t, plain, core.CodeUnsupported)

	sc := newClient[agentboxv1.ShellRequest, agentboxv1.ShellResponse]()
	sc.in <- shellStart(b.ID, 80, 24)

	err := h.shell(w.wctx("a"), sc.recv, sc.send)
	wantStatusWord(t, err, codes.FailedPrecondition, plain.Error())

	ec := newClient[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse]()
	ec.in <- execStart(b.ID, "cat")

	err = h.executeCommandStream(w.wctx("a"), ec.recv, ec.send)
	wantStatusWord(t, err, codes.FailedPrecondition, plain.Error())

	if _, _, calls := w.rt.counts(); calls != 0 {
		t.Fatalf("backend calls = %d: a refused stream reached the box", calls)
	}
}

// streamEnd waits for the stream to end and fails when it takes as long as the
// send watchdog would.
func streamEnd(t *testing.T, done <-chan error) error {
	t.Helper()

	select {
	case err := <-done:
		return err
	case <-time.After(testLimits().stall * 20):
		t.Fatal("the stream did not end when its box was stopped")

		return nil
	}
}

func TestOpenShellEndsWithItsBox(t *testing.T) {
	t.Parallel()

	for name, killed := range map[string]bool{
		// The flush stops the processes of the box: the shell ends by itself.
		"the shell is ended by the box": true,
		// Nothing ends it: the watch on the box does.
		"the shell stays open": false,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w, b, _ := stoppingFixture(t)
			sh := newPipeShell()
			w.rt.shell = func() ShellConn { return sh }

			h := &Handler{limits: testLimits(), api: w.svc}
			c := newClient[agentboxv1.ShellRequest, agentboxv1.ShellResponse]()
			done := make(chan error, 1)

			go func() { done <- h.shell(w.wctx("a"), c.recv, c.send) }()

			c.in <- shellStart(b.ID, 80, 24)
			sh.out <- []byte("$ ")

			if got := string((<-c.out).GetData()); got != "$ " {
				t.Fatalf("output = %q", got)
			}

			w.stopNow(t, b.ID)

			if killed {
				close(sh.out)
			}

			wantStatusWord(t, streamEnd(t, done), codes.FailedPrecondition, "box_ended")

			select {
			case <-sh.closed:
			default:
				t.Fatal("the shell of the box was left open")
			}

			// Not the message of a shell that exited by itself.
			close(c.out)

			for m := range c.out {
				if m.GetExit() != nil {
					t.Fatal("the stream reported an exit of the shell")
				}
			}
		})
	}
}

func TestOpenStdinCommandEndsWithItsBox(t *testing.T) {
	t.Parallel()

	for name, killed := range map[string]bool{
		"the command is ended by the box": true,
		"the command stays open":          false,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w, b, _ := stoppingFixture(t)
			kill := make(chan struct{})
			started := make(chan struct{})

			w.rt.commandCtx = func(ctx context.Context, _ CommandRequest, emit func(Event)) error {
				close(started)

				select {
				case <-kill:
					emit(Event{Exit: &Exit{Code: 137}})

					return nil
				case <-ctx.Done():
					return core.Unavailable("the result is not known", 0, ctx.Err())
				}
			}

			h := &Handler{limits: testLimits(), api: w.svc}
			c := newClient[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse]()
			done := make(chan error, 1)

			go func() { done <- h.executeCommandStream(w.wctx("a"), c.recv, c.send) }()

			c.in <- execStart(b.ID, "cat")
			<-started

			w.stopNow(t, b.ID)

			if killed {
				close(kill)
			}

			err := streamEnd(t, done)
			wantStatusWord(t, err, codes.FailedPrecondition, "box_ended")

			if strings.Contains(err.Error(), "result is not known") {
				t.Fatalf("the reason was lost: %v", err)
			}
		})
	}
}

// A stream on a box that goes on ends as before: the watch changes nothing.
func TestStreamsOfALivingBox(t *testing.T) {
	t.Parallel()

	w, b, _ := stoppingFixture(t)
	sh := newPipeShell()
	w.rt.shell = func() ShellConn { return sh }
	w.rt.commandCtx = func(ctx context.Context, req CommandRequest, emit func(Event)) error {
		return cat(ctx, "", req, emit)
	}

	h := &Handler{limits: testLimits(), api: w.svc}

	sc := newClient[agentboxv1.ShellRequest, agentboxv1.ShellResponse]()
	sc.in <- shellStart(b.ID, 80, 24)

	close(sh.out) // the shell exits

	// Longer than several looks of the watch.
	time.Sleep(5 * w.svc.endWatchEvery)

	if err := h.shell(w.wctx("a"), sc.recv, sc.send); err != nil {
		t.Fatalf("Shell = %v", err)
	}

	if m := <-sc.out; m.GetExit() == nil {
		t.Fatalf("message = %v, want exit", m)
	}

	ec := newClient[agentboxv1.ExecuteCommandStreamRequest, agentboxv1.ExecuteCommandStreamResponse]()
	ec.in <- execStart(b.ID, "cat")
	ec.in <- stdin("one")
	close(ec.in)

	if err := h.executeCommandStream(w.wctx("a"), ec.recv, ec.send); err != nil {
		t.Fatalf("ExecuteCommandStream = %v", err)
	}

	if got := (<-ec.out).GetEvent().GetStdout(); got != "one" {
		t.Fatalf("stdout = %q", got)
	}
}

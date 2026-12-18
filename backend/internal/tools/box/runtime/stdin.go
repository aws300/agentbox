package runtime

import (
	"context"
	"maps"
	"sync"

	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// This file feeds a running command of the boxd mode: the daemon's
// process.Process/SendInput, CloseStdin and SendSignal (envd's interface),
// one unary call per input, in the order the inputs arrive. The command mode
// has nothing like it: InvokeAgentRuntimeCommand carries no standard input.

// stdinFeeder forwards the inputs of one command to its process in the box.
type stdinFeeder struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// start begins forwarding input to the process pid. It is called when the
// daemon has reported the process as started; without an input, and a second
// time, it does nothing.
func (f *stdinFeeder) start(ctx context.Context, d *daemon, pid uint32, input <-chan box.CommandInput) {
	if input == nil || f.cancel != nil {
		return
	}

	ctx, f.cancel = context.WithCancel(ctx)
	p := &fedProcess{d: d, selector: map[string]any{"pid": pid}}

	f.wg.Go(func() { p.feed(ctx, input) })
}

// stop ends the forwarding and waits for the call in flight.
func (f *stdinFeeder) stop() {
	if f.cancel == nil {
		return
	}

	f.cancel()
	f.wg.Wait()
}

// fedProcess is the process of one command, as the daemon's calls name it.
type fedProcess struct {
	d *daemon
	// selector is process.ProcessSelector in the Protobuf JSON mapping.
	selector map[string]any
	closed   bool
}

// feed forwards inputs until the channel is closed, which closes the
// process's standard input, or ctx ends.
func (p *fedProcess) feed(ctx context.Context, input <-chan box.CommandInput) {
	for {
		select {
		case <-ctx.Done():
			return
		case in, ok := <-input:
			if !ok {
				p.closeStdin(ctx)

				return
			}

			p.apply(ctx, in)
		}
	}
}

// call makes one unary call about the process. A refusal of the daemon is
// not an error of the command: a process that has stopped reading, or has
// ended, reports itself through its exit event.
func (p *fedProcess) call(ctx context.Context, method string, more map[string]any) {
	body := map[string]any{"process": p.selector}
	maps.Copy(body, more)

	_ = p.d.unary(ctx, "process.Process/"+method, body, nil)
}

func (p *fedProcess) closeStdin(ctx context.Context) {
	if !p.closed {
		p.closed = true
		p.call(ctx, "CloseStdin", nil)
	}
}

// apply forwards one input: its bytes, then the end of the input, then the
// signal.
func (p *fedProcess) apply(ctx context.Context, in box.CommandInput) {
	if len(in.Stdin) > 0 && !p.closed {
		// []byte is base64 in JSON, which is the Protobuf JSON form of bytes.
		p.call(ctx, "SendInput", map[string]any{"input": map[string]any{"stdin": in.Stdin}})
	}

	if in.CloseStdin {
		p.closeStdin(ctx)
	}

	switch in.Signal {
	case box.SignalTerm:
		p.call(ctx, "SendSignal", map[string]any{"signal": "SIGNAL_SIGTERM"})
	case box.SignalKill:
		p.call(ctx, "SendSignal", map[string]any{"signal": "SIGNAL_SIGKILL"})
	case box.SignalNone:
	}
}

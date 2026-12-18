package boxd

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/creack/pty"

	"github.com/aws300/agentbox/images/base/gen/process"
	"github.com/aws300/agentbox/images/base/gen/process/processconnect"
)

const (
	// keepAliveEvery is how often an otherwise silent Start stream carries a
	// keep-alive event, so that no proxy on the way treats it as idle.
	keepAliveEvery = 30 * time.Second
	// drainGrace is how long output is still read after the process itself
	// has ended: a background child may hold the pipes open for ever.
	drainGrace = 500 * time.Millisecond
	// outputChunk is the largest output one data event carries.
	outputChunk = 32 * 1024
	// maxDetached is how many processes may run on after their caller has
	// gone (DetachHeader). One more is killed with its call, as without the
	// header.
	maxDetached = 32
)

// proc is a running process.
type proc struct {
	pid    uint32
	config *process.ProcessConfig
	tag    *string
	cmd    *exec.Cmd

	// detached is set, under Daemon.mu, once the process runs on without the
	// call that started it.
	detached bool

	mu    sync.Mutex
	stdin io.WriteCloser // nil when the process has no stdin or it is closed
	ptmx  *os.File       // nil unless the process runs on a terminal
}

// processService implements the envd process service. Connect (re-attaching
// to a running process) and StreamInput answer Unimplemented.
type processService struct {
	processconnect.UnimplementedProcessHandler

	d *Daemon
}

func (s *processService) List(context.Context, *process.ListRequest) (*process.ListResponse, error) {
	s.d.mu.Lock()
	defer s.d.mu.Unlock()

	out := &process.ListResponse{}
	for _, p := range s.d.procs {
		out.Processes = append(out.Processes, &process.ProcessInfo{Config: p.config, Pid: p.pid, Tag: p.tag})
	}

	return out, nil
}

// Start runs a process and streams a start event, its output, and an end
// event. The process is killed when the request ends: when the caller goes
// away or when the request's deadline (the Connect timeout) passes.
//
// A request that carries DetachHeader, and starts no terminal, has envd's
// lifetime instead: the process runs on when the caller goes away, and is
// killed only at the request's deadline, by SendSignal, or with the daemon.
// From then on its output is discarded, it stays in List, and it no longer
// keeps the session busy. At most maxDetached processes run on this way.
func (s *processService) Start(
	ctx context.Context, req *process.StartRequest, stream processconnect.ProcessStartServerStream,
) error {
	cfg := req.GetProcess()
	if cfg.GetCmd() == "" {
		return connect.NewError(connect.CodeInvalidArgument, "process.cmd is required")
	}

	dir, err := s.d.workdir(cfg.GetCwd())
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, "invalid working directory")
	}

	cmd := exec.Command(cfg.GetCmd(), cfg.GetArgs()...) //nolint:gosec // running commands is what a box is for
	cmd.Dir = dir
	cmd.Env = s.d.environ()

	for k, v := range cfg.GetEnvs() {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		if token := info.RequestHeader().Get(IdentityHeader); token != "" {
			cmd.Env = append(cmd.Env, IdentityEnv+"="+token)
		}

		if req.GetPty() != nil && info.RequestHeader().Get(NoTerminalHeader) != "" {
			return connect.NewError(connect.CodePermissionDenied, "terminals are not allowed for this caller")
		}
	}

	// detachable: the caller's going away does not end the process.
	detachable := false
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		detachable = req.GetPty() == nil && info.RequestHeader().Get(DetachHeader) != ""
	}

	p := &proc{config: cfg, tag: req.Tag, cmd: cmd}

	// Both ends of the output are ours, so that reading can be cut short
	// when a background child keeps the write end open.
	var readers []*os.File

	closeAll := func(files []*os.File) {
		for _, f := range files {
			_ = f.Close()
		}
	}

	type source struct {
		r    *os.File
		wrap func([]byte) *process.ProcessEvent_DataEvent
	}

	var sources []source

	if size := req.GetPty().GetSize(); req.GetPty() != nil {
		var ptmx *os.File

		err := startChild(cmd, func() (serr error) {
			ptmx, serr = pty.StartWithSize(cmd, winsize(size.GetCols(), size.GetRows()))

			return serr
		})
		if err != nil {
			return connect.NewError(connect.CodeInvalidArgument, "cannot start the process: "+startError(err))
		}

		p.ptmx = ptmx
		readers = append(readers, ptmx)
		sources = append(sources, source{ptmx, func(b []byte) *process.ProcessEvent_DataEvent {
			return &process.ProcessEvent_DataEvent{Output: &process.ProcessEvent_DataEvent_Pty{Pty: b}}
		}})
	} else {
		outR, outW, err := os.Pipe()
		if err != nil {
			return connect.NewError(connect.CodeInternal, "pipe")
		}

		errR, errW, err := os.Pipe()
		if err != nil {
			closeAll([]*os.File{outR, outW})

			return connect.NewError(connect.CodeInternal, "pipe")
		}

		cmd.Stdout, cmd.Stderr = outW, errW
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

		// envd's default: a process has a stdin unless the caller says no.
		if req.Stdin == nil || req.GetStdin() {
			p.stdin, err = cmd.StdinPipe()
			if err != nil {
				closeAll([]*os.File{outR, outW, errR, errW})

				return connect.NewError(connect.CodeInternal, "pipe")
			}
		}

		err = startChild(cmd, cmd.Start)

		closeAll([]*os.File{outW, errW})

		if err != nil {
			closeAll([]*os.File{outR, errR})

			return connect.NewError(connect.CodeInvalidArgument, "cannot start the process: "+startError(err))
		}

		readers = append(readers, outR, errR)
		sources = append(sources,
			source{outR, func(b []byte) *process.ProcessEvent_DataEvent {
				return &process.ProcessEvent_DataEvent{Output: &process.ProcessEvent_DataEvent_Stdout{Stdout: b}}
			}},
			source{errR, func(b []byte) *process.ProcessEvent_DataEvent {
				return &process.ProcessEvent_DataEvent{Output: &process.ProcessEvent_DataEvent_Stderr{Stderr: b}}
			}})
	}

	p.pid = uint32(cmd.Process.Pid) //nolint:gosec // a pid is positive

	done := s.d.work()

	s.d.mu.Lock()
	s.d.procs[p.pid] = p
	s.d.mu.Unlock()

	// quiet is closed once nobody reads the output any more: from then on it
	// is read and thrown away, so that the process never blocks on a full
	// pipe and never writes to a closed one.
	quiet := make(chan struct{})

	var quietOnce sync.Once

	mute := func() { quietOnce.Do(func() { close(quiet) }) }

	// Wait for the process in the background; cut the output short after it.
	// What a detachable process left running keeps its pipes, drained.
	exited := make(chan error, 1)

	go func() {
		werr := waitChild(cmd)

		if detachable {
			time.AfterFunc(drainGrace, mute)
		} else {
			time.AfterFunc(drainGrace, func() { closeAll(readers) })
		}

		exited <- werr
	}()

	// forget ends the bookkeeping of the process, once.
	forget := func() {
		s.d.mu.Lock()
		delete(s.d.procs, p.pid)
		s.d.mu.Unlock()

		done()
	}

	// Kill the whole process group when the request ends first. For a
	// detachable process the loop below decides instead.
	if !detachable {
		stopKill := context.AfterFunc(ctx, func() { p.signal(syscall.SIGKILL) })
		defer stopKill()
	}

	data := make(chan *process.ProcessEvent_DataEvent)

	var pumps sync.WaitGroup

	for _, src := range sources {
		pumps.Go(func() {
			defer func() { _ = src.r.Close() }()

			buf := make([]byte, outputChunk)

			for {
				n, rerr := src.r.Read(buf)
				if n > 0 {
					select {
					case data <- src.wrap(append([]byte(nil), buf[:n]...)):
					case <-quiet:
					}
				}

				if rerr != nil {
					return
				}
			}
		})
	}

	go func() {
		pumps.Wait()
		close(data)
	}()

	// From here on every exit path must drain data or close quiet, or a pump
	// blocks.
	send := func(ev *process.ProcessEvent) error {
		return stream.Send(&process.StartResponse{Event: ev})
	}

	sendErr := send(&process.ProcessEvent{Event: &process.ProcessEvent_Start{
		Start: &process.ProcessEvent_StartEvent{Pid: p.pid},
	}})

	keepAlive := time.NewTicker(keepAliveEvery)
	defer keepAlive.Stop()

	// gone is the request's end, watched only for a detachable process.
	var gone <-chan struct{}
	if detachable {
		gone = ctx.Done()
	}

	// leave is called when the caller is gone before the process: the
	// process runs on if it may, and is killed otherwise.
	detached, left := false, false
	leave := func() {
		if left {
			return
		}

		left = true

		if detachable && !errors.Is(ctx.Err(), context.DeadlineExceeded) && s.d.detach(p) {
			detached = true

			return
		}

		p.signal(syscall.SIGKILL)
	}

	for open := true; open && !detached; {
		select {
		case ev, ok := <-data:
			if !ok {
				open = false

				break
			}

			if sendErr == nil {
				sendErr = send(&process.ProcessEvent{Event: &process.ProcessEvent_Data{Data: ev}})
				if sendErr != nil {
					leave()
				}
			}
		case <-quiet:
			open = false
		case <-gone:
			gone = nil

			leave()
		case <-keepAlive.C:
			if sendErr == nil {
				sendErr = send(&process.ProcessEvent{Event: &process.ProcessEvent_Keepalive{
					Keepalive: &process.ProcessEvent_KeepAlive{},
				}})
				if sendErr != nil && detachable {
					leave()
				}
			}
		}
	}

	if detached {
		mute()
		done() // a process nobody waits for does not keep the session busy

		// envd's rule: the request's deadline still ends the process.
		var limit *time.Timer
		if deadline, ok := ctx.Deadline(); ok {
			limit = time.AfterFunc(time.Until(deadline), func() { p.signal(syscall.SIGKILL) })
		}

		go func() {
			werr := <-exited

			var exitErr *exec.ExitError
			if werr != nil && !errors.As(werr, &exitErr) {
				s.d.logf("process %d: wait failed: %v", p.pid, werr)
			}

			if limit != nil {
				limit.Stop()
			}

			forget()
		}()

		return connect.NewError(connect.CodeCanceled, "the caller left; the process runs on")
	}

	defer forget()

	werr := <-exited

	p.mu.Lock()
	if p.ptmx != nil {
		_ = p.ptmx.Close()
	}
	p.mu.Unlock()

	end := &process.ProcessEvent_EndEvent{Exited: true, Status: "exited"}

	var exitErr *exec.ExitError

	switch {
	case werr == nil:
	case errors.As(werr, &exitErr):
		end.ExitCode = int32(exitErr.ExitCode()) //nolint:gosec // an exit code fits
		end.Status = exitErr.Error()

		if exitErr.ExitCode() < 0 { // ended by a signal
			end.Exited = false
		}
	default:
		end.ExitCode = -1
		end.Status = "failed"
		msg := "wait failed"
		end.Error = &msg
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		msg := "cancelled"
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			msg = "timed out"
		}

		end.Error = &msg
	}

	if sendErr == nil {
		sendErr = send(&process.ProcessEvent{Event: &process.ProcessEvent_End{End: end}})
	}

	if sendErr != nil {
		return connect.NewError(connect.CodeAborted, "the stream ended before the process")
	}

	return nil
}

func (s *processService) Update(_ context.Context, req *process.UpdateRequest) (*process.UpdateResponse, error) {
	p, err := s.find(req.GetProcess())
	if err != nil {
		return nil, err
	}

	if size := req.GetPty().GetSize(); size != nil {
		err = p.resize(size.GetCols(), size.GetRows())
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "the process has no terminal")
		}
	}

	return &process.UpdateResponse{}, nil
}

func (s *processService) SendInput(
	_ context.Context, req *process.SendInputRequest,
) (*process.SendInputResponse, error) {
	p, err := s.find(req.GetProcess())
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	var w io.Writer

	var b []byte

	switch in := req.GetInput().GetInput().(type) {
	case *process.ProcessInput_Stdin:
		b = in.Stdin

		if p.stdin != nil {
			w = p.stdin
		}
	case *process.ProcessInput_Pty:
		b = in.Pty

		if p.ptmx != nil {
			w = p.ptmx
		}
	}

	if w == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "the process does not take this input")
	}

	_, werr := w.Write(b)
	if werr != nil {
		return nil, connect.NewError(connect.CodeUnavailable, "the process no longer reads input")
	}

	return &process.SendInputResponse{}, nil
}

func (s *processService) SendSignal(
	_ context.Context, req *process.SendSignalRequest,
) (*process.SendSignalResponse, error) {
	p, err := s.find(req.GetProcess())
	if err != nil {
		return nil, err
	}

	switch req.GetSignal() {
	case process.Signal_SIGNAL_SIGTERM:
		p.signal(syscall.SIGTERM)
	case process.Signal_SIGNAL_SIGKILL:
		p.signal(syscall.SIGKILL)
	case process.Signal_SIGNAL_UNSPECIFIED:
		return nil, connect.NewError(connect.CodeInvalidArgument, "signal is required")
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, "unsupported signal")
	}

	return &process.SendSignalResponse{}, nil
}

func (s *processService) CloseStdin(
	_ context.Context, req *process.CloseStdinRequest,
) (*process.CloseStdinResponse, error) {
	p, err := s.find(req.GetProcess())
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stdin == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "the process has no open stdin")
	}

	_ = p.stdin.Close()
	p.stdin = nil

	return &process.CloseStdinResponse{}, nil
}

func (s *processService) find(sel *process.ProcessSelector) (*proc, error) {
	s.d.mu.Lock()
	defer s.d.mu.Unlock()

	switch v := sel.GetSelector().(type) {
	case *process.ProcessSelector_Pid:
		if p, ok := s.d.procs[v.Pid]; ok {
			return p, nil
		}
	case *process.ProcessSelector_Tag:
		for _, p := range s.d.procs {
			if p.tag != nil && *p.tag == v.Tag {
				return p, nil
			}
		}
	}

	return nil, connect.NewError(connect.CodeNotFound, "no such process")
}

// detach records that p runs on without its call. It reports false when
// maxDetached processes already do.
func (d *Daemon) detach(p *proc) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	n := 0

	for _, other := range d.procs {
		if other.detached {
			n++
		}
	}

	if n >= maxDetached {
		return false
	}

	p.detached = true

	return true
}

// killAll kills every process boxd started that is still running, with its
// process group.
func (d *Daemon) killAll() {
	d.mu.Lock()
	defer d.mu.Unlock()

	for _, p := range d.procs {
		p.signal(syscall.SIGKILL)
	}

	d.killCode()
}

// signal signals the process group, so that children end with the process.
func (p *proc) signal(sig syscall.Signal) {
	if p.cmd.Process == nil {
		return
	}

	// A process on a terminal leads its own session, a piped one its own
	// group: in both cases the group id is the pid.
	err := syscall.Kill(-p.cmd.Process.Pid, sig)
	if err != nil {
		_ = p.cmd.Process.Signal(sig)
	}
}

func (p *proc) resize(cols, rows uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.ptmx == nil {
		return errors.New("no terminal")
	}

	return pty.Setsize(p.ptmx, winsize(cols, rows))
}

func winsize(cols, rows uint32) *pty.Winsize {
	if cols == 0 || cols > 1000 {
		cols = 80
	}

	if rows == 0 || rows > 1000 {
		rows = 24
	}

	return &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)} //nolint:gosec // bounded above
}

// startError names why a process could not start without the host details.
func startError(err error) string {
	switch {
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return "command not found"
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	}

	return "start failed"
}

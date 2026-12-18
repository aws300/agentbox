package boxinit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
)

// Procs starts the children of boxd-init and collects every process that
// ends as its child.
//
// boxd-init is process 1: besides the processes it starts (boxd, the mount
// helper, the watchdog) it inherits the orphans of the root side, such as the
// TLS proxy the mount helper leaves behind. boxd makes itself the subreaper
// of the box user's processes, so those never arrive here.
//
// One loop waits for "any child" and hands the status of a process started
// here to whoever waits for it. A process is started and entered into the
// table under the same lock the loop collects under, so a status is never
// taken before somebody can ask for it.
type Procs struct {
	mu      sync.Mutex
	waiters map[int]chan syscall.WaitStatus
}

// NewProcs returns an empty table.
func NewProcs() *Procs {
	return &Procs{waiters: map[int]chan syscall.WaitStatus{}}
}

// Start starts argv[0] and returns its pid and a channel that delivers its
// exit status once.
func (p *Procs) Start(argv, env []string, attr *syscall.ProcAttr) (int, <-chan syscall.WaitStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if attr == nil {
		attr = &syscall.ProcAttr{}
	}

	attr.Env = env

	pid, err := syscall.ForkExec(argv[0], argv, attr)
	if err != nil {
		return 0, nil, fmt.Errorf("start %s: %w", argv[0], err)
	}

	ch := make(chan syscall.WaitStatus, 1)
	p.waiters[pid] = ch

	return pid, ch, nil
}

// Reap collects every child that has ended.
func (p *Procs) Reap() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for {
		var status syscall.WaitStatus

		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}

		if err != nil || pid <= 0 {
			return
		}

		if ch, ok := p.waiters[pid]; ok {
			delete(p.waiters, pid)
			ch <- status
		}
	}
}

// Watch collects children whenever one ends, until ctx is done.
func (p *Procs) Watch(ctx context.Context) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGCHLD)

	go func() {
		defer signal.Stop(sig)

		p.Reap()

		for {
			select {
			case <-ctx.Done():
				return
			case <-sig:
				p.Reap()
			}
		}
	}()
}

// maxOutput bounds what Run keeps of a command's output.
const maxOutput = 64 << 10

// ExitError is a command that ran and did not exit with 0.
type ExitError struct {
	Status syscall.WaitStatus
}

func (e *ExitError) Error() string {
	if e.Status.Signaled() {
		return "killed by signal " + strconv.Itoa(int(e.Status.Signal()))
	}

	return "exit status " + strconv.Itoa(e.Status.ExitStatus())
}

// Run runs argv with exactly env, without a shell and without input, in a
// process group of its own, and returns what it wrote. When ctx ends first
// the whole group is killed. The output goes to an unlinked file, not a pipe:
// a daemon the command leaves behind (the TLS proxy) keeps its copy of the
// descriptor and would otherwise hold the reader for ever.
func (p *Procs) Run(ctx context.Context, argv, env []string) ([]byte, error) {
	out, err := os.CreateTemp("", "boxd-init-out-*")
	if err != nil {
		return nil, fmt.Errorf("run %s: %w", argv[0], err)
	}

	defer func() { _ = out.Close() }()

	_ = os.Remove(out.Name())

	null, err := os.Open(os.DevNull)
	if err != nil {
		return nil, fmt.Errorf("run %s: %w", argv[0], err)
	}

	defer func() { _ = null.Close() }()

	pid, done, err := p.Start(argv, env, &syscall.ProcAttr{
		Dir:   "/",
		Files: []uintptr{null.Fd(), out.Fd(), out.Fd()},
		Sys:   &syscall.SysProcAttr{Setpgid: true},
	})
	if err != nil {
		return nil, err
	}

	var status syscall.WaitStatus

	select {
	case status = <-done:
	case <-ctx.Done():
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		status = <-done
	}

	buf := make([]byte, maxOutput)

	n, rerr := out.ReadAt(buf, 0)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		n = 0
	}

	buf = bytes.TrimSpace(buf[:n])

	if ctx.Err() != nil {
		return buf, fmt.Errorf("run %s: %w", argv[0], ctx.Err())
	}

	if !status.Exited() || status.ExitStatus() != 0 {
		return buf, &ExitError{Status: status}
	}

	return buf, nil
}

// KillUser sends SIGKILL to every process of the user and returns how many
// there were. It is for the end of the box, when nothing of the box user
// may go on writing.
func KillUser(uid int) int {
	pids := PidsOf("/proc", uint32(uid)) //nolint:gosec // a user id

	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}

	return len(pids)
}

// PidsOf lists the processes under dir (a /proc) that belong to uid.
func PidsOf(dir string, uid uint32) []int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	var pids []int

	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}

		var st syscall.Stat_t
		if syscall.Stat(dir+"/"+e.Name(), &st) != nil || st.Uid != uid {
			continue
		}

		pids = append(pids, pid)
	}

	return pids
}

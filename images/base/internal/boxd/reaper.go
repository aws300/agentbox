package boxd

import (
	"bytes"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// boxd is process 1 of the container, so a process whose parent has ended
// becomes its child (a daemon that forks twice, such as x11vnc -bg; what a
// command left running). When such a process ends, nobody but boxd can
// collect it; until then it stays in the process table as a zombie, and a
// program that looks for a process by name still finds it.
//
// The reaper collects those, and only those. It must never collect a process
// boxd started itself: os/exec waits for each of them by pid, and a status
// taken by somebody else is lost for good (Wait fails, the exit code is
// gone). Three rules make that impossible:
//
//  1. Every process boxd starts is started through startChild, which holds
//     children.spawn for reading from before the fork until the pid is in
//     children.pids. The reaper holds it for writing while it looks and
//     collects. So when the reaper looks, every child of boxd's own is in the
//     table: there is no moment in which one exists and is not.
//  2. The reaper collects one pid at a time (wait4 on that pid, never "any
//     child"), and only a pid that is not in the table.
//  3. A pid leaves the table only in waitChild, after Wait has collected the
//     process. From then on the pid is not boxd's any more; if the kernel
//     gives it to an orphan, collecting that orphan is right. waitChild
//     wakes the reaper, for an orphan that ended while the pid was still in
//     the table.
//
// It runs on SIGCHLD (and on that wake-up), never on a timer of its own,
// except to look once more a second later when a zombie could not be
// collected yet.
var children = struct {
	spawn sync.RWMutex
	mu    sync.Mutex
	pids  map[int]struct{}
	kick  chan struct{}
	once  sync.Once
}{pids: map[int]struct{}{}, kick: make(chan struct{}, 1)}

// startChild runs start, which starts cmd, and records the process as boxd's
// own (rule 1).
func startChild(cmd *exec.Cmd, start func() error) error {
	children.spawn.RLock()
	defer children.spawn.RUnlock()

	err := start()
	if err == nil && cmd.Process != nil {
		children.mu.Lock()
		children.pids[cmd.Process.Pid] = struct{}{}
		children.mu.Unlock()
	}

	return err
}

// waitChild waits for a process started with startChild (rule 3).
func waitChild(cmd *exec.Cmd) error {
	err := cmd.Wait()

	children.mu.Lock()
	delete(children.pids, cmd.Process.Pid)
	children.mu.Unlock()

	select {
	case children.kick <- struct{}{}:
	default:
	}

	return err //nolint:wrapcheck // the caller reads the exit status from it
}

// StartReaper starts collecting ended processes that became children of
// this process without being started by it. It is for the process of the
// daemon: as process 1 that is every orphan of the container; otherwise
// nothing is reparented to it and the reaper finds nothing to do. Calling it
// again does nothing.
func StartReaper() {
	children.once.Do(func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGCHLD)

		go func() {
			var again <-chan time.Time

			for {
				select {
				case <-sig:
				case <-children.kick:
				case <-again:
				}

				again = nil
				if left := reapOrphans(); left > 0 {
					again = time.After(time.Second)
				}
			}
		}()

		// What ended before the signal was watched.
		select {
		case children.kick <- struct{}{}:
		default:
		}
	})
}

// reapOrphans collects every zombie child of this process that boxd did not
// start. It returns how many it found and could not collect yet.
func reapOrphans() (left int) {
	children.spawn.Lock()
	defer children.spawn.Unlock()

	self := os.Getpid()

	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}

	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}

		if !zombieChildOf(pid, self) {
			continue
		}

		children.mu.Lock()
		_, own := children.pids[pid]
		children.mu.Unlock()

		if own {
			continue
		}

		var status syscall.WaitStatus

		got, werr := syscall.Wait4(pid, &status, syscall.WNOHANG, nil)

		// An error: collected by somebody else meanwhile, or no child of
		// ours after all. Zero: a zombie whose threads have not all ended.
		if werr == nil && got == 0 {
			left++
		}
	}

	return left
}

// zombieChildOf reports whether pid is a zombie whose parent is parent.
func zombieChildOf(pid, parent int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}

	// "pid (comm) state ppid ...": comm may contain spaces and brackets.
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return false
	}

	fields := bytes.Fields(stat[i+1:])
	if len(fields) < 2 || len(fields[0]) != 1 || fields[0][0] != 'Z' {
		return false
	}

	ppid, err := strconv.Atoi(string(fields[1]))

	return err == nil && ppid == parent
}

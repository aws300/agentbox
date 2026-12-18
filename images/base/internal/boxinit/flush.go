package boxinit

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// How the processes of the box user are stopped before the write-out.
const (
	// termGrace is how long they get after SIGTERM to end by themselves.
	termGrace = 3 * time.Second
	// killWait is how long SIGKILL is given to take effect.
	killWait = 2 * time.Second
	// busyWait is how long an unmount that finds the workspace in use is
	// tried again before the mount is detached instead.
	busyWait = 3 * time.Second
	// lateWait is how long a process that outlived SIGKILL is waited for
	// after the write-out, before the workspace is written out once more.
	lateWait = 10 * time.Second
)

// Flush ends a box with a mounted workspace (Flusher). In order:
//
//  1. Every process of the box user except Keep (boxd, which still has to
//     answer agentbox) gets SIGTERM, then termGrace, then SIGKILL. From then
//     on nothing writes to the workspace.
//  2. syncfs on the workspace: it returns when every page of the mount that
//     a program had handed to the kernel is on the file system's servers.
//     A process can outlive SIGKILL for a while: one that is closing a file
//     of the workspace is itself waiting for that file to be written out
//     (measured: 7 s and more behind 1.2 GiB). It writes nothing new, but
//     the system call it is in may still add pages, so when the write-out
//     began with such a process alive it is repeated once the process is
//     gone.
//  3. The workspace is unmounted. An unmount of an NFS mount writes out what
//     is left as well, so it is the second check of step 2. If something
//     still holds the workspace open the mount is detached instead: it is
//     written out already and goes away with its last user.
//
// What it cannot save: data a program still held in its own buffers when it
// was stopped. A program that handles SIGTERM can write them out in step 1.
type Flush struct {
	UID int
	// Keep is the process that is not stopped: boxd.
	Keep func() int
	Logf func(format string, args ...any)

	// The rest is replaced in tests only.
	Target      string
	Proc        string
	Kill        func(pid int, sig syscall.Signal) error
	Sync        func(target string) error
	Unmount     func(target string, flags int) error
	KillProxies func()
	Credentials string
	TermGrace   time.Duration
	KillWait    time.Duration
	BusyWait    time.Duration
	LateWait    time.Duration
}

func (f *Flush) defaults() {
	if f.Target == "" {
		f.Target = Target
	}

	if f.Proc == "" {
		f.Proc = "/proc"
	}

	if f.Kill == nil {
		f.Kill = syscall.Kill
	}

	if f.Sync == nil {
		f.Sync = syncfs
	}

	if f.Unmount == nil {
		f.Unmount = syscall.Unmount
	}

	if f.KillProxies == nil {
		f.KillProxies = killProxies
	}

	if f.Credentials == "" {
		f.Credentials = efsCredentials
	}

	if f.Logf == nil {
		f.Logf = func(string, ...any) {}
	}

	if f.TermGrace == 0 {
		f.TermGrace = termGrace
	}

	if f.KillWait == 0 {
		f.KillWait = killWait
	}

	if f.BusyWait == 0 {
		f.BusyWait = busyWait
	}

	if f.LateWait == 0 {
		f.LateWait = lateWait
	}
}

// Flush implements Flusher. It may be called again after it failed.
func (f *Flush) Flush() error {
	f.defaults()

	begin := time.Now()
	stopped, killed, left := f.stopBox()
	stopTook := time.Since(begin)

	dirty, writeback := pageCounters()
	syncBegin := time.Now()

	err := f.Sync(f.Target)
	if err != nil {
		return fmt.Errorf("syncfs: %w", err)
	}

	if left > 0 {
		if still := f.waitGone(f.LateWait); still > 0 {
			f.Logf("boxd-init: flush: %d processes of the box outlived the write-out", still)
		}

		err = f.Sync(f.Target)
		if err != nil {
			return fmt.Errorf("syncfs: %w", err)
		}
	}

	syncTook := time.Since(syncBegin)
	dirtyAfter, writebackAfter := pageCounters()

	umountBegin := time.Now()

	detached, err := f.unmount()
	if err != nil {
		return err
	}

	f.Logf("boxd-init: flush: %d processes stopped (%d killed) in %s; syncfs %s "+
		"(dirty %d -> %d kB, writeback %d -> %d kB); unmount %s (detached=%v)",
		stopped, killed, stopTook.Round(time.Millisecond), syncTook.Round(time.Millisecond),
		dirty, dirtyAfter, writeback, writebackAfter, time.Since(umountBegin).Round(time.Millisecond), detached)

	if !detached {
		// Nothing uses the mount any more: neither the proxy nor the
		// credentials are needed.
		f.KillProxies()

		_ = os.Remove(f.Credentials)
	}

	return nil
}

// alive lists the processes of the box user that still run, except Keep.
func (f *Flush) alive() []int {
	keep := 0
	if f.Keep != nil {
		keep = f.Keep()
	}

	var out []int

	for _, pid := range PidsOf(f.Proc, uint32(f.UID)) { //nolint:gosec // a user id
		if pid != keep && !zombie(f.Proc, pid) {
			out = append(out, pid)
		}
	}

	return out
}

// waitGone waits until none of them is left, for limit at most, and returns
// what is left.
func (f *Flush) waitGone(limit time.Duration) int {
	deadline := time.Now().Add(limit)

	for {
		pids := f.alive()
		if len(pids) == 0 || !time.Now().Before(deadline) {
			return len(pids)
		}

		time.Sleep(50 * time.Millisecond)
	}
}

// stopBox ends the processes of the box user except Keep. It returns how
// many there were, how many needed SIGKILL, and how many were still there
// when it gave up waiting.
func (f *Flush) stopBox() (stopped, killed, left int) {
	pids := f.alive()
	stopped = len(pids)

	for _, pid := range pids {
		_ = f.Kill(pid, syscall.SIGTERM)
	}

	if f.waitGone(f.TermGrace) == 0 {
		return stopped, 0, 0
	}

	// Everything that is left, and whatever it started in the meantime.
	pids = f.alive()
	killed = len(pids)

	for _, pid := range pids {
		_ = f.Kill(pid, syscall.SIGKILL)
	}

	left = f.waitGone(f.KillWait)
	if left > 0 {
		for _, pid := range f.alive() {
			_ = f.Kill(pid, syscall.SIGKILL)
		}

		f.Logf("boxd-init: flush: %d processes of the box have not ended yet", left)
	}

	return stopped, killed, left
}

// zombie reports a process that has ended and waits to be collected: it
// writes nothing any more.
func zombie(proc string, pid int) bool {
	raw, err := os.ReadFile(proc + "/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		// Gone since it was listed.
		return true
	}

	// "pid (comm) state ...": comm may hold anything, so look from its end.
	i := strings.LastIndexByte(string(raw), ')')

	return i >= 0 && i+2 < len(raw) && raw[i+2] == 'Z'
}

// unmount removes the mount at the target. detached reports that it was
// still in use and was detached instead.
func (f *Flush) unmount() (detached bool, err error) {
	deadline := time.Now().Add(f.BusyWait)

	for {
		err = f.Unmount(f.Target, 0)

		switch {
		case err == nil, errors.Is(err, syscall.EINVAL), errors.Is(err, syscall.ENOENT):
			// EINVAL: not a mount point (any more).
			return false, nil
		case !errors.Is(err, syscall.EBUSY):
			return false, fmt.Errorf("unmount: %w", err)
		case !time.Now().Before(deadline):
			err = f.Unmount(f.Target, syscall.MNT_DETACH)
			if err != nil && !errors.Is(err, syscall.EINVAL) {
				return false, fmt.Errorf("detach: %w", err)
			}

			return true, nil
		}

		time.Sleep(100 * time.Millisecond)
	}
}

// syncfs writes out the file system that holds target.
func syncfs(target string) error {
	dir, err := os.Open(target)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}

	defer func() { _ = dir.Close() }()

	for {
		_, _, errno := syscall.Syscall(syscall.SYS_SYNCFS, dir.Fd(), 0, 0)

		switch errno {
		case 0:
			return nil
		case syscall.EINTR:
			continue
		default:
			return errno
		}
	}
}

// pageCounters returns the Dirty and Writeback lines of /proc/meminfo in kB,
// for the log line of a flush: what the write-out had to do and what it left.
// They count every file system of the box, not the workspace alone.
func pageCounters() (dirty, writeback int64) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return -1, -1
	}

	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}

		n, _ := strconv.ParseInt(fields[1], 10, 64)

		switch fields[0] {
		case "Dirty:":
			dirty = n
		case "Writeback:":
			writeback = n
		}
	}

	return dirty, writeback
}

package boxinit

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

// prctl(2) and capset(2) numbers that package syscall does not name.
const (
	prSetNoNewPrivs     = 38
	prGetNoNewPrivs     = 39
	prCapBSetDrop       = 24
	prCapAmbient        = 47
	prCapAmbientClear   = 4
	capabilityVersion3  = 0x20080522
	highestCapabilityNo = 63
)

type capHeader struct {
	version uint32
	pid     int32
}

type capData struct {
	effective, permitted, inheritable uint32
}

// Drop makes the calling process the given user for good, and returns only
// after it has checked the result. It is called by the stage that boxd-init
// starts as root to become boxd (cmd/boxd-init, "-as-box"), and by nothing
// else; the caller then replaces itself with the program.
//
// After it: the three user ids and the three group ids are uid and gid, the
// supplementary groups are gid alone, every capability set including the
// bounding set is empty, and no_new_privs is set. So no program the process
// runs can get a privilege back: not through a set-user-id file (su, mount),
// not through file capabilities, not by asking. In particular it cannot
// mount, unmount or remount.
//
// The capability bounding set, the ambient set and no_new_privs belong to a
// thread, so the goroutine is locked to its thread and the caller must call
// syscall.Exec from the same goroutine.
func Drop(uid, gid int) error {
	if uid <= 0 || gid <= 0 {
		return errors.New("drop: the box user cannot be root")
	}

	runtime.LockOSThread()

	if err := prctl(prSetNoNewPrivs, 1, 0); err != nil {
		return fmt.Errorf("drop: no_new_privs: %w", err)
	}

	// Needs CAP_SETPCAP, so before the ids change. EINVAL: past the last
	// capability this kernel knows.
	for c := range uintptr(highestCapabilityNo + 1) {
		err := prctl(prCapBSetDrop, c, 0)
		if errors.Is(err, syscall.EINVAL) {
			break
		}

		if err != nil {
			return fmt.Errorf("drop: bounding set: %w", err)
		}
	}

	if err := prctl(prCapAmbient, prCapAmbientClear, 0); err != nil && !errors.Is(err, syscall.EINVAL) {
		return fmt.Errorf("drop: ambient set: %w", err)
	}

	// These three apply to every thread of the process.
	if err := syscall.Setgroups([]int{gid}); err != nil {
		return fmt.Errorf("drop: groups: %w", err)
	}

	if err := syscall.Setresgid(gid, gid, gid); err != nil {
		return fmt.Errorf("drop: group: %w", err)
	}

	if err := syscall.Setresuid(uid, uid, uid); err != nil {
		return fmt.Errorf("drop: user: %w", err)
	}

	// Leaving uid 0 emptied the permitted and effective sets; this empties
	// the inheritable one as well.
	hdr := capHeader{version: capabilityVersion3}

	var data [2]capData

	_, _, errno := syscall.RawSyscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0)
	if errno != 0 {
		return fmt.Errorf("drop: capabilities: %w", errno)
	}

	return verifyDropped(uid, gid)
}

// verifyDropped reads back what Drop did, from the kernel.
func verifyDropped(uid, gid int) error {
	if syscall.Getuid() != uid || syscall.Geteuid() != uid || syscall.Getgid() != gid || syscall.Getegid() != gid {
		return errors.New("drop: the ids did not change")
	}

	groups, err := syscall.Getgroups()
	if err != nil || len(groups) != 1 || groups[0] != gid {
		return errors.New("drop: supplementary groups remain")
	}

	if syscall.Setuid(0) == nil || syscall.Setgid(0) == nil {
		return errors.New("drop: root can be had back")
	}

	f, err := os.Open("/proc/thread-self/status")
	if err != nil {
		return fmt.Errorf("drop: %w", err)
	}

	defer func() { _ = f.Close() }()

	seen := 0
	want := fmt.Sprintf("%d\t%d\t%d\t%d", uid, uid, uid, uid)
	wantG := fmt.Sprintf("%d\t%d\t%d\t%d", gid, gid, gid, gid)

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		key, value, _ := strings.Cut(sc.Text(), ":")
		value = strings.TrimSpace(value)

		switch key {
		case "Uid":
			if value != want {
				return errors.New("drop: a saved user id remains")
			}
		case "Gid":
			if value != wantG {
				return errors.New("drop: a saved group id remains")
			}
		case "CapInh", "CapPrm", "CapEff", "CapBnd", "CapAmb":
			if strings.Trim(value, "0") != "" {
				return fmt.Errorf("drop: %s is not empty", key)
			}
		case "NoNewPrivs":
			if value != "1" {
				return errors.New("drop: no_new_privs is not set")
			}
		default:
			continue
		}

		seen++
	}

	// Uid, Gid, the five capability sets and NoNewPrivs.
	if seen != 8 {
		return errors.New("drop: the kernel did not report every field")
	}

	return nil
}

func prctl(option, arg2, arg3 uintptr) error {
	_, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, option, arg2, arg3, 0, 0, 0)
	if errno != 0 {
		return errno
	}

	return nil
}

// Command boxd-init is process 1 of agentbox's base image.
//
// It is the only part of a box that stays root. It starts boxd as the box
// user and then does one thing for it: at the first initialisation of the
// session it mounts the EFS access point the initialisation names at
// /workspace (internal/boxinit). Without such a request the box is what it
// is in an image without boxd-init: boxd, as the box user, on a local
// /workspace.
//
//	boxd-init [boxd flags]
//	    Process 1. Starts "boxd [boxd flags]" as the box user through the
//	    stage below, with one end of a socket pair as descriptor 3, serves
//	    the other end, collects ended children, and ends when boxd ends.
//	boxd-init -as-box UID GID PROGRAM [ARG...]
//	    The stage: gives up root for good (boxinit.Drop), checks that it
//	    has, and becomes PROGRAM. Not for use by hand.
//
// Started as another user than root (docker run --user), it becomes boxd at
// once: there is nothing to give up and nothing to mount with.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/aws300/agentbox/images/base/internal/boxinit"
	"github.com/aws300/agentbox/images/base/internal/initwire"
)

// What the image is made of. A derived image can move boxd; the box user is
// the one the base image creates.
const (
	defaultBoxd = "/usr/local/bin/boxd"
	boxUser     = 1000
	boxGroup    = 1000
	stageFlag   = "-as-box"
	// initFD is the descriptor boxd finds its end of the socket pair on.
	initFD = 3
	// watchdog is amazon-efs-utils' own: it renews the client certificate
	// of the mount and restarts the TLS proxy if that ends.
	watchdog = "/usr/bin/amazon-efs-mount-watchdog"

	// stopGrace is how long the end of the box waits for boxd to be gone.
	stopGrace = 2 * time.Second
)

func main() {
	log.SetFlags(0)

	if len(os.Args) > 1 && os.Args[1] == stageFlag {
		stage(os.Args[2:])
	}

	boxd := defaultBoxd
	if v := os.Getenv("BOXD_INIT_BOXD"); v != "" {
		boxd = v
	}

	argv := append([]string{boxd}, os.Args[1:]...)

	if os.Geteuid() != 0 {
		log.Printf("boxd-init: not root: starting boxd without the mount service")
		log.Fatalf("boxd-init: %v", syscall.Exec(boxd, argv, os.Environ()))
	}

	os.Exit(run(boxd, argv))
}

// stage is "boxd-init -as-box UID GID PROGRAM [ARG...]".
func stage(args []string) {
	if len(args) < 3 {
		log.Fatalf("boxd-init: %s needs a user, a group and a program", stageFlag)
	}

	uid, uerr := strconv.Atoi(args[0])
	gid, gerr := strconv.Atoi(args[1])

	if uerr != nil || gerr != nil {
		log.Fatalf("boxd-init: %s: the user and the group are numbers", stageFlag)
	}

	// Drop locks this goroutine to its thread; Exec below runs on it.
	err := boxinit.Drop(uid, gid)
	if err != nil {
		log.Fatalf("boxd-init: %v", err)
	}

	log.Fatalf("boxd-init: %v", syscall.Exec(args[2], args[2:], os.Environ()))
}

func run(boxd string, argv []string) int {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	procs := boxinit.NewProcs()
	procs.Watch(ctx)

	// A sequenced-packet pair: one request, one reply, each whole.
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		log.Printf("boxd-init: socket pair: %v", err)

		return 1
	}

	self, err := os.Executable()
	if err != nil {
		log.Printf("boxd-init: %v", err)

		return 1
	}

	dir := boxinit.Target
	if _, serr := os.Stat(dir); serr != nil {
		dir = "/"
	}

	child := append([]string{self, stageFlag, strconv.Itoa(boxUser), strconv.Itoa(boxGroup)}, argv...)
	env := append(os.Environ(), initwire.FDEnv+"="+strconv.Itoa(initFD))

	pid, ended, err := procs.Start(child, env, &syscall.ProcAttr{
		Dir:   dir,
		Files: []uintptr{0, 1, 2, uintptr(pair[1])},
	})
	if err != nil {
		log.Printf("boxd-init: %v", err)

		return 1
	}

	_ = syscall.Close(pair[1])
	_ = os.Chdir("/")

	end := os.NewFile(uintptr(pair[0]), "boxd")

	conn, err := net.FileConn(end)
	_ = end.Close()

	if err != nil {
		log.Printf("boxd-init: %v", err)

		return 1
	}

	efs := &boxinit.EFS{Run: procs.Run, Logf: log.Printf}
	efs.Started = func() { go keepWatchdog(ctx, procs) }

	sup := boxinit.New(boxinit.Config{
		Mounter: efs,
		// boxd is spared: it still has to pass the answer on.
		Flusher:     &boxinit.Flush{UID: boxUser, Keep: func() int { return pid }, Logf: log.Printf},
		FileSystem:  os.Getenv("BOXD_WORKSPACE_FILE_SYSTEM"),
		Unsupported: unsupported(),
		Logf:        log.Printf,
	})

	go serve(ctx, conn, sup)

	log.Printf("boxd-init: started boxd as %d:%d (pid %d)", boxUser, boxGroup, pid)

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)

	var (
		status syscall.WaitStatus
		killed int
	)

	select {
	case status = <-ended:
	case s := <-sig:
		log.Printf("boxd-init: %v: ending the box, then writing out the workspace", s)

		// At once, and everything of the box user: how much time the
		// platform leaves after the signal is not known (the box was gone
		// a few seconds later when measured), and all of it belongs to the
		// write-out below. A process in a session of its own would outlive
		// boxd and go on writing.
		killed = boxinit.KillUser(boxUser)

		select {
		case status = <-ended:
		case <-time.After(stopGrace):
		}
	}

	if sup.Flushed() {
		// agentbox asked for the write-out before it ended the session
		// (the action "workspace-flush"): nothing is mounted any more.
		log.Printf("boxd-init: the workspace was written out and unmounted before; nothing to do")

		return exitCode(status)
	}

	// The last resort, for a session that ends without a flush. Data a
	// program did not fsync can still be lost if the platform ends the box
	// before this returns.
	start := time.Now()

	syscall.Sync()
	log.Printf("boxd-init: %d processes of the box ended, workspace written out in %s",
		killed, time.Since(start).Round(time.Millisecond))

	_ = syscall.Unmount(boxinit.Target, 0)

	return exitCode(status)
}

func exitCode(status syscall.WaitStatus) int {
	if status.Signaled() {
		return 128 + int(status.Signal())
	}

	return status.ExitStatus()
}

// unsupported says why this start of the image cannot mount, or "".
func unsupported() string {
	root := os.Getenv("BOXD_ROOT")
	if root != "" && root != boxinit.Target {
		return "the image's workspace is not " + boxinit.Target
	}

	if _, err := os.Stat("/sbin/mount.efs"); err != nil {
		return "the image has no mount helper"
	}

	return ""
}

// serve answers boxd's requests, one at a time, until the socket closes.
func serve(ctx context.Context, conn net.Conn, sup *boxinit.Supervisor) {
	buf := make([]byte, initwire.MaxMessage+1)

	for {
		n, err := conn.Read(buf)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				log.Printf("boxd-init: the socket to boxd closed: %v", err)
			}

			return
		}

		reply := sup.Handle(ctx, buf[:n])
		initwire.Wipe(buf[:n])

		_, err = conn.Write(reply)
		if err != nil {
			log.Printf("boxd-init: reply: %v", err)

			return
		}
	}
}

// keepWatchdog runs the helper's watchdog for as long as the box lives.
func keepWatchdog(ctx context.Context, procs *boxinit.Procs) {
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}

	defer func() { _ = null.Close() }()

	for ctx.Err() == nil {
		_, ended, err := procs.Start([]string{watchdog}, []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "LANG=C"},
			&syscall.ProcAttr{Dir: "/", Files: []uintptr{null.Fd(), null.Fd(), null.Fd()}})
		if err != nil {
			log.Printf("boxd-init: watchdog: %v", err)

			return
		}

		select {
		case <-ctx.Done():
			return
		case st := <-ended:
			log.Printf("boxd-init: the watchdog ended (%d); starting it again", st.ExitStatus())
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

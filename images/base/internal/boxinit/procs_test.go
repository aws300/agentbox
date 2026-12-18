package boxinit_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws300/agentbox/images/base/internal/boxinit"
)

// stageEnv makes the test binary the stage of TestDropGivesUpEverything.
const stageEnv = "BOXINIT_TEST_STAGE"

// procs collects the children of this test process, as boxd-init does for
// process 1. No test of the package starts a process any other way.
var procs = boxinit.NewProcs()

func TestMain(m *testing.M) {
	if script := os.Getenv(stageEnv); script != "" {
		err := boxinit.Drop(1000, 1000)
		if err != nil {
			fmt.Println("DROP FAILED:", err)
			os.Exit(3)
		}

		_ = syscall.Exec("/bin/sh", []string{"sh", "-c", script}, []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"})

		os.Exit(4)
	}

	ctx, cancel := context.WithCancel(context.Background())
	procs.Watch(ctx)

	code := m.Run()

	cancel()
	os.Exit(code)
}

func TestRun(t *testing.T) {
	t.Parallel()

	out, err := procs.Run(context.Background(), []string{"/bin/sh", "-c", `echo "$0 $X $HOME"; echo err >&2`, "a b"}, []string{"X=1"})
	if err != nil || string(out) != "a b 1 \nerr" {
		t.Fatalf("got %q, %v", out, err)
	}

	_, err = procs.Run(context.Background(), []string{"/bin/sh", "-c", "exit 7"}, nil)

	var ee *boxinit.ExitError
	if !errors.As(err, &ee) || ee.Status.ExitStatus() != 7 {
		t.Fatalf("exit 7: got %v", err)
	}

	_, err = procs.Run(context.Background(), []string{"/nonexistent/program"}, nil)
	if err == nil {
		t.Fatal("a missing program ran")
	}
}

// TestRunTimeoutKillsTheGroup: a command that runs too long is ended with
// everything it started.
func TestRunTimeoutKillsTheGroup(t *testing.T) {
	t.Parallel()

	// A duration nothing else on the machine sleeps for.
	nap := fmt.Sprintf("9%d", 1000000+time.Now().UnixNano()%1000000)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	begin := time.Now()

	_, err := procs.Run(ctx, []string{"/bin/sh", "-c", "sleep " + nap + " & exec sleep " + nap}, nil)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(begin) > 10*time.Second {
		t.Fatalf("got %v after %s", err, time.Since(begin))
	}

	out, _ := procs.Run(context.Background(), []string{"/bin/sh", "-c", "sleep 0.2; ps -eo args | grep -c '^[s]leep " + nap + "' || true"}, nil)
	if strings.TrimSpace(string(out)) != "0" {
		t.Fatalf("processes of the command still run: %q", out)
	}
}

// TestRunDoesNotWaitForADaemon: the mount helper leaves the TLS proxy
// running with the helper's output still open; Run returns when the helper
// itself ends.
func TestRunDoesNotWaitForADaemon(t *testing.T) {
	t.Parallel()

	begin := time.Now()

	out, err := procs.Run(context.Background(), []string{"/bin/sh", "-c", "setsid sleep 3 & echo started"}, nil)
	if err != nil || string(out) != "started" || time.Since(begin) > 2*time.Second {
		t.Fatalf("got %q, %v after %s", out, err, time.Since(begin))
	}
}

// TestDropGivesUpEverything needs root (make test-root runs it in a
// container): the stage becomes the box user and can get nothing back.
func TestDropGivesUpEverything(t *testing.T) {
	t.Parallel()

	if err := boxinit.Drop(0, 0); err == nil {
		t.Fatal("Drop accepted root as the box user")
	}

	if os.Geteuid() != 0 {
		t.Skip("needs root: run `make test-root`")
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	const script = `
echo "ids $(id -u) $(id -g) $(id -G)"
grep -E '^(Uid|Gid|Groups|NoNewPrivs|Cap(Inh|Prm|Eff|Bnd|Amb)):' /proc/self/status
mkdir -p /tmp/boxinit-drop
mount -t tmpfs none /tmp/boxinit-drop >/dev/null 2>&1 && echo MOUNT-WORKED
umount /proc >/dev/null 2>&1 && echo UMOUNT-WORKED
mount -o remount,ro / >/dev/null 2>&1 && echo REMOUNT-WORKED
su -c 'echo SU-WORKED' </dev/null 2>/dev/null
cat /etc/shadow >/dev/null 2>&1 && echo SHADOW-READ
chown 0:0 /tmp/boxinit-drop 2>/dev/null && echo CHOWN-WORKED
echo done
`

	out, err := procs.Run(context.Background(), []string{self}, []string{stageEnv + "=" + script})
	if err != nil {
		t.Fatalf("stage: %v: %s", err, out)
	}

	text := string(out)

	for _, line := range []string{
		"ids 1000 1000 1000",
		"Uid:\t1000\t1000\t1000\t1000", "Gid:\t1000\t1000\t1000\t1000", "Groups:\t1000",
		"CapInh:\t0000000000000000", "CapPrm:\t0000000000000000", "CapEff:\t0000000000000000",
		"CapBnd:\t0000000000000000", "CapAmb:\t0000000000000000", "NoNewPrivs:\t1", "done",
	} {
		if !strings.Contains(text, line) {
			t.Errorf("missing %q in:\n%s", line, text)
		}
	}

	if strings.Contains(text, "WORKED") || strings.Contains(text, "SHADOW-READ") {
		t.Errorf("a privilege survived the drop:\n%s", text)
	}
}

func TestPidsOfListsOnlyTheUsersProcesses(t *testing.T) {
	dir := t.TempDir()

	for _, name := range []string{"1", "42", "4711", "self", "net", "0x10"} {
		if err := os.Mkdir(dir+"/"+name, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	me := uint32(os.Getuid()) //nolint:gosec // a user id

	got := boxinit.PidsOf(dir, me)
	if len(got) != 2 || got[0] != 42 || got[1] != 4711 {
		t.Fatalf("PidsOf = %v, want [42 4711]: process 1 and names that are not numbers are left out", got)
	}

	if other := boxinit.PidsOf(dir, me+1); len(other) != 0 {
		t.Fatalf("PidsOf for another user = %v, want none", other)
	}

	if none := boxinit.PidsOf(dir+"/missing", me); none != nil {
		t.Fatalf("PidsOf of a missing directory = %v", none)
	}
}

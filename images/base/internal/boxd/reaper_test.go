package boxd_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws300/agentbox/images/base/internal/boxd"
)

// prSetChildSubreaper is PR_SET_CHILD_SUBREAPER of prctl(2).
const prSetChildSubreaper = 36

// TestMain makes the test process what boxd is in a box: the process that
// inherits orphans (a subreaper here, process 1 there), with the reaper
// running. Every test of the package then runs beside it.
func TestMain(m *testing.M) {
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); errno != 0 {
		fmt.Fprintln(os.Stderr, "prctl(PR_SET_CHILD_SUBREAPER):", errno)
		os.Exit(1)
	}

	boxd.StartReaper()

	os.Exit(m.Run())
}

// zombies lists the zombie children of this process: "pid comm".
func zombies() []string {
	var out []string

	self := strconv.Itoa(os.Getpid())

	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}

		i := bytes.LastIndexByte(stat, ')')
		if i < 0 {
			continue
		}

		fields := strings.Fields(string(stat[i+1:]))
		if len(fields) >= 2 && fields[0] == "Z" && fields[1] == self {
			out = append(out, e.Name()+" "+string(stat[:i+1]))
		}
	}

	return out
}

// orphans is a script that leaves processes whose parent has ended: some
// end at once, some a little later, one in a session of its own (what a
// daemon such as x11vnc -bg does).
const orphans = "( ( : ) & ) ; ( ( sleep 0.05 ) & ) ; ( setsid sh -c 'sleep 0.1; exit 9' >/dev/null 2>&1 & ) ; "

func TestOrphansAreReaped(t *testing.T) {
	// Not parallel with the load test's final check, but parallel with the
	// rest: other tests leave orphans too, and all of them must go.
	t.Parallel()

	f := newFixture(t)

	for range 20 {
		got := f.start(t, sh(orphans+"exit 4"), nil, nil)
		if !got.ended || got.exit != 4 {
			t.Fatalf("result = %+v", got)
		}
	}

	// A daemon that is killed later, as `pkill x11vnc` does.
	got := f.start(t, sh("( setsid sleep 300 >/dev/null 2>&1 & ) ; sleep 0.2; pkill -n -x sleep; echo killed"), nil, nil)
	if got.stdout != "killed\n" {
		t.Fatalf("result = %+v", got)
	}

	// The orphans of this test are gone within their own run time. Zombies
	// that are boxd's own children (of tests running beside this one) are
	// collected by their Wait, so in the end none is left.
	eventually(t, 15*time.Second, "no zombie is left", func() bool { return len(zombies()) == 0 })
}

// TestExitStatusesSurviveTheReaper runs many commands of every kind at once,
// each leaving orphans, and checks that every exit status reaches its
// caller: the reaper never takes one.
func TestExitStatusesSurviveTheReaper(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	var (
		logMu sync.Mutex
		logs  []string
	)

	d, err := boxd.New(boxd.Config{Root: filepath.Join(base, "workspace"), Shell: "/bin/sh", Logf: func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}

	f := &fixture{root: filepath.Join(base, "workspace")}
	f.box = httptest.NewServer(d.BoxHandler())
	f.contract = httptest.NewServer(d.ContractHandler())

	t.Cleanup(func() {
		f.box.Close()
		f.contract.Close()

		_ = d.Close()
	})

	const (
		workers = 16
		rounds  = 6
	)

	var (
		wg     sync.WaitGroup
		failMu sync.Mutex
		fails  []string
		ran    int
	)

	fail := func(format string, args ...any) {
		failMu.Lock()
		fails = append(fails, fmt.Sprintf(format, args...))
		failMu.Unlock()
	}

	// run starts a command and returns the exit code and the status text.
	run := func(req map[string]any, header http.Header) (result, string) {
		var status string

		got := f.start(t, req, header, func(ev event) {
			if ev.Event.End != nil {
				status = ev.Event.End.Status
			}
		})

		failMu.Lock()
		ran++
		failMu.Unlock()

		return got, status
	}

	for w := range workers {
		wg.Go(func() {
			for r := range rounds {
				code := 1 + (w*rounds+r)%120

				// Foreground: an exit code.
				got, status := run(sh(orphans+"exit "+strconv.Itoa(code)), nil)
				if !got.ended || got.exit != code || got.endError != "" {
					fail("foreground exit %d: %+v %q", code, got, status)
				}

				// Foreground: ended by a signal.
				got, status = run(sh(orphans+"kill -TERM $$; sleep 5"), nil)
				if !got.ended || !strings.Contains(status, "terminated") || got.endError != "" {
					fail("foreground signal: %+v %q", got, status)
				}

				// With the detach header, the caller staying.
				got, status = run(sh(orphans+"exit "+strconv.Itoa(code)), detach)
				if !got.ended || got.exit != code || got.endError != "" {
					fail("detachable exit %d: %+v %q", code, got, status)
				}

				// With the detach header, the caller gone: the status goes to
				// nobody, but waiting for it must not fail (checked in the log).
				f.startAndLeave(t, sh(orphans+"sleep 0.1; exit "+strconv.Itoa(code)), detach)

				// On a terminal.
				req := sh(orphans + "exit " + strconv.Itoa(code))
				req["pty"] = map[string]any{"size": map[string]any{"cols": 80, "rows": 24}}

				got, status = run(req, nil)
				if !got.ended || got.exit != code || got.endError != "" {
					fail("terminal exit %d: %+v %q", code, got, status)
				}

				// On a terminal, ended by a signal.
				req = sh(orphans + "kill -KILL $$; sleep 5")
				req["pty"] = map[string]any{"size": map[string]any{"cols": 80, "rows": 24}}

				got, status = run(req, nil)
				if !got.ended || !strings.Contains(status, "killed") || got.endError != "" {
					fail("terminal signal: %+v %q", got, status)
				}
			}
		})
	}

	wg.Wait()

	// The detached ones have ended and are forgotten.
	eventually(t, 15*time.Second, "the detached processes are gone from List", func() bool {
		_, out := f.unary(t, "process.Process/List", map[string]any{})
		procs, _ := out["processes"].([]any)

		return len(procs) == 0
	})

	logMu.Lock()
	for _, line := range logs {
		if strings.Contains(line, "wait failed") {
			fail("log: %s", line)
		}
	}
	logMu.Unlock()

	if len(fails) > 0 {
		t.Fatalf("%d of %d commands lost their status; first: %s", len(fails), ran, fails[0])
	}

	if want := workers * rounds * 5; ran != want {
		t.Fatalf("ran %d commands, want %d", ran, want)
	}

	eventually(t, 15*time.Second, "no zombie is left", func() bool { return len(zombies()) == 0 })
}

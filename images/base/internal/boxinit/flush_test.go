package boxinit_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws300/agentbox/images/base/internal/boxinit"
	"github.com/aws300/agentbox/images/base/internal/initwire"
)

// fakeFlusher stands in for boxinit.Flush.
type fakeFlusher struct {
	mu    sync.Mutex
	calls int
	fail  error
	// release, when set, holds a flush until it is closed.
	release chan struct{}
}

func (f *fakeFlusher) Flush() error {
	f.mu.Lock()
	f.calls++
	fail, release := f.fail, f.release
	f.mu.Unlock()

	if release != nil {
		<-release
	}

	return fail
}

func (f *fakeFlusher) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

// flushRequest is a flush as boxd passes it on: the key and nothing else.
func flushRequest(t *testing.T, op, session, key string, timeout int) []byte {
	t.Helper()

	m := map[string]any{"op": op, "session": session, "workspace": map[string]any{"refreshKey": key}}
	if timeout != 0 {
		m["timeoutSeconds"] = timeout
	}

	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func flush(t *testing.T, s *boxinit.Supervisor, op, session, key string, timeout int) initwire.Reply {
	t.Helper()

	var reply initwire.Reply

	err := json.Unmarshal(s.Handle(context.Background(), flushRequest(t, op, session, key, timeout)), &reply)
	if err != nil {
		t.Fatal(err)
	}

	return reply
}

func mounted(t *testing.T, fl boxinit.Flusher) *boxinit.Supervisor {
	t.Helper()

	s := boxinit.New(boxinit.Config{Mounter: &fakeMounter{}, Flusher: fl})
	want(t, "init", send(t, s, initA("s1")), "")

	return s
}

// TestFlushNeedsTheKey: a flush is checked like a refresh, and one that
// fails the check stops nothing.
func TestFlushNeedsTheKey(t *testing.T) {
	t.Parallel()

	fl := &fakeFlusher{}
	s := mounted(t, fl)

	otherKey := "another-key-another-key-another-key-0002"

	for _, op := range []string{initwire.OpFlushBegin, initwire.OpFlush} {
		want(t, op+" with a wrong key", flush(t, s, op, "s1", otherKey, 0), initwire.CodeRefused)
		want(t, op+" for another session", flush(t, s, op, "s2", keyA, 0), initwire.CodeRefused)
	}

	if fl.count() != 0 {
		t.Fatalf("%d flushes after refused requests, want none", fl.count())
	}

	// The box still works.
	refresh := initA("s1")
	refresh.op = "refresh"
	want(t, "refresh after refused flushes", send(t, s, refresh), "")

	// A box without a mount, and one without a key, have nothing to flush.
	local := boxinit.New(boxinit.Config{Mounter: &fakeMounter{}, Flusher: fl})
	want(t, "init", send(t, local, request{op: "init", session: "s1"}), "")
	want(t, "flush without a mount", flush(t, local, initwire.OpFlush, "s1", keyA, 0), initwire.CodeRefused)

	keyless := boxinit.New(boxinit.Config{Mounter: &fakeMounter{}, Flusher: fl})
	noKey := initA("s1")
	noKey.key = ""
	want(t, "init", send(t, keyless, noKey), "")
	want(t, "flush of a box without a key", flush(t, keyless, initwire.OpFlush, "s1", keyA, 0), initwire.CodeRefused)

	never := boxinit.New(boxinit.Config{Mounter: &fakeMounter{}, Flusher: fl})
	want(t, "flush before any init", flush(t, never, initwire.OpFlush, "s1", keyA, 0), initwire.CodeRefused)

	// An image that cannot flush says so.
	without := mounted(t, nil)
	want(t, "flush without a flusher", flush(t, without, initwire.OpFlush, "s1", keyA, 0), initwire.CodeUnsupported)
}

// TestFlushEndsTheBox: after an accepted flush the box takes no
// initialisation and no refresh; the flush itself may be repeated and is
// done once.
func TestFlushEndsTheBox(t *testing.T) {
	t.Parallel()

	fl := &fakeFlusher{}
	s := mounted(t, fl)

	r := flush(t, s, initwire.OpFlushBegin, "s1", keyA, 0)
	want(t, "flush-begin", r, "")

	if r.Flushed || fl.count() != 0 {
		t.Fatalf("flush-begin flushed: %+v, %d calls", r, fl.count())
	}

	refresh := initA("s1")
	refresh.op = "refresh"
	want(t, "refresh of an ending box", send(t, s, refresh), initwire.CodeRefused)
	want(t, "init of an ending box", send(t, s, initA("s1")), initwire.CodeRefused)

	r = flush(t, s, initwire.OpFlush, "s1", keyA, 30)
	want(t, "flush", r, "")

	if !r.Flushed || r.FlushMillis < 1 || r.Workspace != initwire.StateLocal || !s.Flushed() {
		t.Fatalf("flush: %+v", r)
	}

	r = flush(t, s, initwire.OpFlush, "s1", keyA, 0)
	want(t, "flush again", r, "")

	if !r.Flushed || r.FlushMillis != 0 || fl.count() != 1 {
		t.Fatalf("flush again: %+v, %d calls, want one", r, fl.count())
	}

	want(t, "flush again with a wrong key", flush(t, s, initwire.OpFlush, "s1", "another-key-another-key-another-key-0002", 0),
		initwire.CodeRefused)
	want(t, "init of a flushed box", send(t, s, initA("s1")), initwire.CodeRefused)
}

// TestFlushTimeoutGoesOn: a flush that runs out of time is reported, goes
// on, and the next request waits for the same one.
func TestFlushTimeoutGoesOn(t *testing.T) {
	t.Parallel()

	fl := &fakeFlusher{release: make(chan struct{})}
	s := mounted(t, fl)

	want(t, "a flush that takes too long", flush(t, s, initwire.OpFlush, "s1", keyA, 1), initwire.CodeFlushTimeout)

	if s.Flushed() {
		t.Fatal("flushed after a timeout")
	}

	go func() {
		time.Sleep(100 * time.Millisecond)
		close(fl.release)
	}()

	r := flush(t, s, initwire.OpFlush, "s1", keyA, 30)
	want(t, "the repeated flush", r, "")

	if !r.Flushed || fl.count() != 1 {
		t.Fatalf("repeated flush: %+v, %d calls, want the one that was running", r, fl.count())
	}
}

// TestFlushFailureCanBeRepeated: a failed flush is reported and run again
// by the next request.
func TestFlushFailureCanBeRepeated(t *testing.T) {
	t.Parallel()

	fl := &fakeFlusher{fail: errors.New("unmount: device or resource busy")}
	s := mounted(t, fl)

	r := flush(t, s, initwire.OpFlush, "s1", keyA, 0)
	want(t, "a flush that fails", r, initwire.CodeFlushFailed)

	fl.mu.Lock()
	fl.fail = nil
	fl.mu.Unlock()

	want(t, "the repeated flush", flush(t, s, initwire.OpFlush, "s1", keyA, 0), "")

	if fl.count() != 2 || !s.Flushed() {
		t.Fatalf("%d calls, flushed=%v", fl.count(), s.Flushed())
	}
}

// TestFlushRequestsAreStrict: a flush names nothing but the key and a
// timeout in range.
func TestFlushRequestsAreStrict(t *testing.T) {
	t.Parallel()

	fl := &fakeFlusher{}
	s := mounted(t, fl)

	for name, raw := range map[string]string{
		"a target":            `{"op":"flush","session":"s1","workspace":{"refreshKey":"` + keyA + `","target":"/etc"}}`,
		"an access point":     `{"op":"flush","session":"s1","workspace":{"refreshKey":"` + keyA + `","accessPoint":"` + apB + `"}}`,
		"credentials":         `{"op":"flush","session":"s1","workspace":{"refreshKey":"` + keyA + `","credentials":{"accessKeyId":"ASIAEXAMPLEEXAMPLE00"}}}`,
		"no key":              `{"op":"flush","session":"s1","workspace":{}}`,
		"no workspace":        `{"op":"flush","session":"s1"}`,
		"no session":          `{"op":"flush","workspace":{"refreshKey":"` + keyA + `"}}`,
		"a timeout too long":  `{"op":"flush","session":"s1","timeoutSeconds":301,"workspace":{"refreshKey":"` + keyA + `"}}`,
		"a negative timeout":  `{"op":"flush","session":"s1","timeoutSeconds":-1,"workspace":{"refreshKey":"` + keyA + `"}}`,
		"a timeout on begin":  `{"op":"flush-begin","session":"s1","timeoutSeconds":5,"workspace":{"refreshKey":"` + keyA + `"}}`,
		"a timeout on init":   `{"op":"init","session":"s1","timeoutSeconds":5}`,
		"a command":           `{"op":"flush","session":"s1","command":"id","workspace":{"refreshKey":"` + keyA + `"}}`,
		"a key with a quote":  `{"op":"flush","session":"s1","workspace":{"refreshKey":"` + keyA + `\""}}`,
		"a key that is short": `{"op":"flush","session":"s1","workspace":{"refreshKey":"short"}}`,
	} {
		var reply initwire.Reply

		_ = json.Unmarshal(s.Handle(context.Background(), []byte(raw)), &reply)
		want(t, name, reply, initwire.CodeInvalid)
	}

	if fl.count() != 0 || s.Flushed() {
		t.Fatal("an invalid request flushed")
	}
}

// fakeProc is a /proc of processes that all belong to the current user.
type fakeProc struct {
	dir string
	mu  sync.Mutex
	// signals are what each process got, in order.
	signals map[int][]syscall.Signal
	// stubborn processes ignore SIGTERM.
	stubborn map[int]bool
}

func newFakeProc(t *testing.T, pids ...int) *fakeProc {
	t.Helper()

	p := &fakeProc{dir: t.TempDir(), signals: map[int][]syscall.Signal{}, stubborn: map[int]bool{}}

	for _, pid := range pids {
		dir := filepath.Join(p.dir, strconv.Itoa(pid))

		err := os.Mkdir(dir, 0o755)
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, "stat"), []byte(strconv.Itoa(pid)+" (a b) c) S 1 1"), 0o644)
		}

		if err != nil {
			t.Fatal(err)
		}
	}

	return p
}

func (p *fakeProc) kill(pid int, sig syscall.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.signals[pid] = append(p.signals[pid], sig)

	if sig == syscall.SIGKILL || !p.stubborn[pid] {
		// It ends: a zombie until it is collected.
		_ = os.WriteFile(filepath.Join(p.dir, strconv.Itoa(pid), "stat"), []byte(strconv.Itoa(pid)+" (x) Z 1 1"), 0o644)
	}

	return nil
}

func (p *fakeProc) got(pid int) []syscall.Signal {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]syscall.Signal(nil), p.signals[pid]...)
}

// TestFlushOrder: the processes of the box are stopped (SIGTERM, then
// SIGKILL for what is left), boxd is spared, and only then the workspace is
// written out and unmounted.
func TestFlushOrder(t *testing.T) {
	t.Parallel()

	proc := newFakeProc(t, 10, 20, 30)
	proc.stubborn[30] = true

	var (
		mu    sync.Mutex
		steps []string
	)

	step := func(s string) {
		mu.Lock()
		defer mu.Unlock()

		steps = append(steps, s)
	}

	credentials := filepath.Join(t.TempDir(), "credentials")
	_ = os.WriteFile(credentials, []byte("x"), 0o600)

	f := &boxinit.Flush{
		UID: os.Getuid(), Keep: func() int { return 10 }, Proc: proc.dir, Kill: proc.kill, Target: "/workspace",
		Sync: func(target string) error {
			// Nothing of the box may still run when the write-out starts.
			if len(proc.got(20)) == 0 || len(proc.got(30)) < 2 {
				t.Error("the write-out started before the processes were stopped")
			}

			step("sync " + target)

			return nil
		},
		Unmount: func(target string, flags int) error {
			step("unmount " + target + " " + strconv.Itoa(flags))

			return nil
		},
		KillProxies: func() { step("proxies") },
		Credentials: credentials,
		TermGrace:   100 * time.Millisecond, KillWait: 100 * time.Millisecond, BusyWait: 100 * time.Millisecond,
	}

	err := f.Flush()
	if err != nil {
		t.Fatal(err)
	}

	if got := proc.got(10); len(got) != 0 {
		t.Fatalf("boxd was signalled: %v", got)
	}

	if got := proc.got(20); len(got) != 1 || got[0] != syscall.SIGTERM {
		t.Fatalf("a process that ends on SIGTERM got %v", got)
	}

	if got := proc.got(30); len(got) != 2 || got[0] != syscall.SIGTERM || got[1] != syscall.SIGKILL {
		t.Fatalf("a process that ignores SIGTERM got %v", got)
	}

	want := []string{"sync /workspace", "unmount /workspace 0", "proxies"}
	if len(steps) != len(want) {
		t.Fatalf("steps %v, want %v", steps, want)
	}

	for i := range want {
		if steps[i] != want[i] {
			t.Fatalf("steps %v, want %v", steps, want)
		}
	}

	if _, err = os.Stat(credentials); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the credentials were kept after the unmount")
	}
}

// TestFlushUnmount: a workspace that is still in use is detached after the
// write-out; one that is not mounted any more is not an error; a failed
// write-out is, and nothing is unmounted then.
func TestFlushUnmount(t *testing.T) {
	t.Parallel()

	var flags []int

	busy := &boxinit.Flush{
		UID: os.Getuid(), Proc: t.TempDir(), Sync: func(string) error { return nil },
		Unmount: func(_ string, f int) error {
			flags = append(flags, f)
			if f == 0 {
				return syscall.EBUSY
			}

			return nil
		},
		KillProxies: func() { t.Error("the proxy of a detached mount was killed: the mount still needs it") },
		Credentials: filepath.Join(t.TempDir(), "none"),
		BusyWait:    150 * time.Millisecond,
	}

	err := busy.Flush()
	if err != nil {
		t.Fatal(err)
	}

	if len(flags) < 2 || flags[len(flags)-1] != syscall.MNT_DETACH {
		t.Fatalf("unmount flags %v, want plain attempts and then a detach", flags)
	}

	gone := &boxinit.Flush{
		UID: os.Getuid(), Proc: t.TempDir(), Sync: func(string) error { return nil },
		Unmount: func(string, int) error { return syscall.EINVAL }, KillProxies: func() {},
		Credentials: filepath.Join(t.TempDir(), "none"),
	}

	err = gone.Flush()
	if err != nil {
		t.Fatalf("a workspace that is not mounted any more: %v", err)
	}

	failed := &boxinit.Flush{
		UID: os.Getuid(), Proc: t.TempDir(), Sync: func(string) error { return syscall.EIO },
		Unmount: func(string, int) error {
			t.Error("unmounted after a failed write-out")

			return nil
		},
		KillProxies: func() {},
	}

	err = failed.Flush()
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("a failed write-out: %v", err)
	}
}

// TestFlushRepeatsTheWriteOut: a process that is still there when the
// write-out begins (it is closing a file of the workspace) may add pages;
// the workspace is written out again once it is gone.
func TestFlushRepeatsTheWriteOut(t *testing.T) {
	t.Parallel()

	proc := newFakeProc(t, 40)

	var (
		mu    sync.Mutex
		syncs int
	)

	f := &boxinit.Flush{
		UID: os.Getuid(), Proc: proc.dir, Target: "/workspace",
		// Neither signal ends it.
		Kill: func(int, syscall.Signal) error { return nil },
		Sync: func(string) error {
			mu.Lock()
			defer mu.Unlock()

			syncs++
			if syncs == 1 {
				// It ends while the first write-out runs.
				_ = os.RemoveAll(filepath.Join(proc.dir, "40"))
			}

			return nil
		},
		Unmount:     func(string, int) error { return nil },
		KillProxies: func() {},
		Credentials: filepath.Join(t.TempDir(), "none"),
		TermGrace:   50 * time.Millisecond, KillWait: 50 * time.Millisecond, LateWait: time.Second,
	}

	err := f.Flush()
	if err != nil {
		t.Fatal(err)
	}

	if syncs != 2 {
		t.Fatalf("%d write-outs, want 2", syncs)
	}
}

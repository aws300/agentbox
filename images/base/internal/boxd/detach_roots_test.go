package boxd_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/aws300/agentbox/images/base/internal/boxd"
)

// newFixtureWith is newFixture with extra file roots; it also returns the
// daemon. The extra root is <base>/extra, beside the workspace.
func newFixtureWith(t *testing.T, extra bool) (*fixture, *boxd.Daemon, string) {
	t.Helper()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	f := &fixture{root: filepath.Join(base, "workspace"), outside: filepath.Join(base, "outside")}
	extraDir := filepath.Join(base, "extra")

	for _, dir := range []string{f.outside, extraDir} {
		if err = os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err = os.WriteFile(filepath.Join(f.outside, "secret"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := boxd.Config{Root: f.root, Shell: "/bin/sh", Logf: t.Logf}
	if extra {
		cfg.ExtraRoots = []string{extraDir}
	}

	d, err := boxd.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	f.box = httptest.NewServer(d.BoxHandler())
	f.contract = httptest.NewServer(d.ContractHandler())

	t.Cleanup(func() {
		f.box.Close()
		f.contract.Close()

		_ = d.Close()
	})

	return f, d, extraDir
}

var detach = http.Header{boxd.DetachHeader: {"1"}}

// startAndLeave starts a process, reads the start event and disconnects, as
// an E2B SDK does with a background command. It returns the pid.
func (f *fixture) startAndLeave(t *testing.T, req map[string]any, header http.Header) uint32 {
	t.Helper()

	body, _ := json.Marshal(req)
	envelope := make([]byte, 5, 5+len(body))
	binary.BigEndian.PutUint32(envelope[1:], uint32(len(body)))
	envelope = append(envelope, body...)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		f.box.URL+"/process.Process/Start", bytes.NewReader(envelope))
	if err != nil {
		t.Fatal(err)
	}

	hreq.Header.Set("Content-Type", "application/connect+json")
	hreq.Header.Set("Connect-Protocol-Version", "1")

	for k, v := range header {
		hreq.Header[k] = v
	}

	// A connection of its own, closed on return: the disconnect.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()

	resp, err := client.Do(hreq)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	r := bufio.NewReader(resp.Body)

	var head [5]byte
	if _, err = io.ReadFull(r, head[:]); err != nil {
		t.Fatalf("no start event: %v", err)
	}

	msg := make([]byte, binary.BigEndian.Uint32(head[1:]))
	if _, err = io.ReadFull(r, msg); err != nil {
		t.Fatalf("short start event: %v", err)
	}

	var ev event
	if err = json.Unmarshal(msg, &ev); err != nil || ev.Event.Start == nil {
		t.Fatalf("first event %s: %v", msg, err)
	}

	return ev.Event.Start.Pid
}

// listed reports whether List names the pid.
func (f *fixture) listed(t *testing.T, pid uint32) bool {
	t.Helper()

	_, out := f.unary(t, "process.Process/List", map[string]any{})

	procs, _ := out["processes"].([]any)
	for _, p := range procs {
		m, _ := p.(map[string]any)
		if n, _ := m["pid"].(float64); uint32(n) == pid {
			return true
		}
	}

	return false
}

func eventually(t *testing.T, within time.Duration, what string, check func() bool) {
	t.Helper()

	deadline := time.Now().Add(within)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %s: %s", within, what)
		}

		time.Sleep(20 * time.Millisecond)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// running reports whether a process exists and is not a zombie.
func running(pid uint32) bool {
	stat, err := os.ReadFile("/proc/" + strconv.FormatUint(uint64(pid), 10) + "/stat")
	if err != nil {
		return syscall.Kill(int(pid), 0) == nil && !os.IsNotExist(err)
	}

	i := bytes.LastIndexByte(stat, ')')

	return i >= 0 && i+2 < len(stat) && stat[i+2] != 'Z'
}

func TestCallerLeavingKillsWithoutTheDetachHeader(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	pid := f.startAndLeave(t, sh("sleep 1; touch survived; sleep 30"), nil)

	eventually(t, 5*time.Second, "the process is gone from List", func() bool { return !f.listed(t, pid) })
	time.Sleep(1500 * time.Millisecond)

	if exists(filepath.Join(f.root, "survived")) {
		t.Fatal("without the header the process outlived its caller")
	}
}

func TestDetachedProcessOutlivesItsCaller(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	// The output after the caller left must not block or kill the process.
	pid := f.startAndLeave(t, sh("sleep 1; echo out; echo err >&2; touch survived; sleep 30"), detach)

	eventually(t, 5*time.Second, "the process ran on", func() bool { return exists(filepath.Join(f.root, "survived")) })

	if !f.listed(t, pid) {
		t.Fatal("a detached process is not in List")
	}

	// It does not keep the session busy: an idle box is still reaped.
	eventually(t, 5*time.Second, "ping is Healthy", func() bool { return f.ping(t) == "Healthy" })

	// It is killed through the process interface.
	status, _ := f.unary(t, "process.Process/SendSignal", map[string]any{
		"process": map[string]any{"pid": pid}, "signal": "SIGNAL_SIGKILL",
	})
	if status != http.StatusOK {
		t.Fatalf("SendSignal: status %d", status)
	}

	eventually(t, 5*time.Second, "the killed process is gone from List", func() bool { return !f.listed(t, pid) })

	if running(pid) {
		t.Fatal("the process survived SIGKILL")
	}
}

func TestDetachedProcessEndsAtTheDeadline(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	header := http.Header{boxd.DetachHeader: {"1"}, "Connect-Timeout-Ms": {"1500"}}
	pid := f.startAndLeave(t, sh("(sleep 3; touch late) & sleep 30"), header)

	time.Sleep(500 * time.Millisecond)

	if !f.listed(t, pid) {
		t.Fatal("the process did not outlive its caller")
	}

	eventually(t, 5*time.Second, "the deadline ended the process", func() bool { return !f.listed(t, pid) })
	time.Sleep(3 * time.Second)

	if exists(filepath.Join(f.root, "late")) {
		t.Fatal("a child of the process outlived the deadline")
	}
}

func TestDetachedProcessThatExitsLeavesAChildWithItsPipes(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	// What gtk-launch does: start a program and exit. The program writes
	// later; a closed pipe would kill it.
	begin := time.Now()
	got := f.start(t, sh("(sleep 1.5; echo a; echo b >&2; touch late) & echo started"), detach, nil)

	if !got.ended || got.exit != 0 || got.stdout != "started\n" || time.Since(begin) > 10*time.Second {
		t.Fatalf("result = %+v after %s", got, time.Since(begin))
	}

	eventually(t, 5*time.Second, "the child wrote and went on", func() bool { return exists(filepath.Join(f.root, "late")) })
}

func TestDetachedProcessesAreBoundedAndDieWithTheDaemon(t *testing.T) {
	t.Parallel()

	f, d, _ := newFixtureWith(t, false)

	const limit = 32

	pids := make([]uint32, 0, limit)
	for range limit {
		pids = append(pids, f.startAndLeave(t, sh("sleep 60"), detach))
	}

	eventually(t, 5*time.Second, "all are detached", func() bool { return f.ping(t) == "Healthy" })

	// One more is killed with its call, as without the header.
	extra := f.startAndLeave(t, sh("sleep 60"), detach)
	eventually(t, 5*time.Second, "the process over the limit is killed", func() bool { return !f.listed(t, extra) })

	for _, pid := range pids {
		if !f.listed(t, pid) || !running(pid) {
			t.Fatalf("detached process %d is gone", pid)
		}
	}

	_ = d.Close()

	eventually(t, 5*time.Second, "no process outlives the daemon", func() bool {
		for _, pid := range pids {
			if running(pid) {
				return false
			}
		}

		return true
	})
}

func TestAnotherSessionEndsDetachedProcesses(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	init := func(session string) {
		resp, err := http.Post(f.contract.URL+"/invocations", "application/json",
			bytes.NewReader([]byte(`{"action":"init","session":"`+session+`"}`)))
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()
	}

	init("one")

	pid := f.startAndLeave(t, sh("sleep 60"), detach)

	init("one") // a retry of the same box changes nothing
	time.Sleep(300 * time.Millisecond)

	if !f.listed(t, pid) {
		t.Fatal("a repeated initialisation ended the process")
	}

	init("two")
	eventually(t, 5*time.Second, "the other session's process is gone", func() bool { return !f.listed(t, pid) })
}

func TestTerminalIsNeverDetached(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	f := newFixture(t)
	req := sh("sleep 60")
	req["pty"] = map[string]any{"size": map[string]any{"cols": 80, "rows": 24}}

	pid := f.startAndLeave(t, req, detach)
	eventually(t, 5*time.Second, "the terminal's process is killed", func() bool { return !f.listed(t, pid) })
}

func TestExtraRootsAreOffByDefault(t *testing.T) {
	t.Parallel()

	f, _, extra := newFixtureWith(t, false)
	file := filepath.Join(extra, "shot.png")

	if err := os.WriteFile(file, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}

	if status, body := f.download(t, file); status == http.StatusOK || bytes.Contains(body, []byte("png")) {
		t.Fatalf("download: status %d body %q", status, body)
	}

	if status, _ := f.unary(t, "filesystem.Filesystem/Remove", map[string]any{"path": file}); status == http.StatusOK {
		t.Fatal("Remove succeeded")
	}

	if !exists(file) {
		t.Fatal("the file was removed")
	}
}

func TestExtraRootReadAndRemoveOnly(t *testing.T) {
	t.Parallel()

	f, _, extra := newFixtureWith(t, true)

	write := func(name, content string) string {
		path := filepath.Join(extra, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}

		return path
	}

	shot := write("shot.png", "png-bytes")
	nested := write("dir/nested.txt", "nested")
	kept := write("kept.txt", "kept")

	// Read: a regular file, also below a directory and through ".." that
	// stays inside.
	for path, want := range map[string]string{
		shot:                              "png-bytes",
		nested:                            "nested",
		extra + "/dir/../shot.png":        "png-bytes",
		extra + "//dir/./nested.txt":      "nested",
		extra + "/dir/../dir/../kept.txt": "kept",
	} {
		if status, body := f.download(t, path); status != http.StatusOK || string(body) != want {
			t.Errorf("download %q: status %d body %q", path, status, body)
		}
	}

	// Everything but read and remove stays the workspace's.
	if status := f.upload(t, filepath.Join(extra, "new.txt"), []byte("x")); status == http.StatusOK {
		t.Error("upload into an extra root succeeded")
	}

	if status := f.upload(t, shot, []byte("x")); status == http.StatusOK {
		t.Error("overwriting a file of an extra root succeeded")
	}

	for _, method := range []string{"Stat", "ListDir", "MakeDir"} {
		for _, path := range []string{extra, shot, filepath.Join(extra, "dir"), filepath.Join(extra, "made")} {
			if status, _ := f.unary(t, "filesystem.Filesystem/"+method, map[string]any{"path": path}); status == http.StatusOK {
				t.Errorf("%s %q succeeded", method, path)
			}
		}
	}

	for _, mv := range [][2]string{{shot, "moved.png"}, {shot, filepath.Join(extra, "moved.png")}, {"a.txt", shot}} {
		_ = os.WriteFile(filepath.Join(f.root, "a.txt"), []byte("a"), 0o644)

		status, _ := f.unary(t, "filesystem.Filesystem/Move", map[string]any{"source": mv[0], "destination": mv[1]})
		if status == http.StatusOK {
			t.Errorf("Move %q -> %q succeeded", mv[0], mv[1])
		}
	}

	if b, _ := os.ReadFile(shot); string(b) != "png-bytes" {
		t.Fatalf("the file changed: %q", b)
	}

	// Remove: a regular file only.
	for _, path := range []string{extra, extra + "/", filepath.Join(extra, "dir"), extra + "/dir/.."} {
		if status, _ := f.unary(t, "filesystem.Filesystem/Remove", map[string]any{"path": path}); status == http.StatusOK {
			t.Errorf("Remove %q succeeded", path)
		}
	}

	if !exists(nested) || !exists(kept) {
		t.Fatal("removing a directory removed files")
	}

	if status, out := f.unary(t, "filesystem.Filesystem/Remove", map[string]any{"path": shot}); status != http.StatusOK {
		t.Fatalf("Remove: status %d %v", status, out)
	}

	if exists(shot) {
		t.Fatal("the file is still there")
	}

	if status, _ := f.download(t, shot); status != http.StatusNotFound {
		t.Fatalf("download of a removed file: status %d", status)
	}
}

func TestExtraRootRefusesEscapes(t *testing.T) {
	t.Parallel()

	f, _, extra := newFixtureWith(t, true)
	secret := filepath.Join(f.outside, "secret")

	if err := os.WriteFile(filepath.Join(extra, "inside"), []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}

	for name, target := range map[string]string{
		"link-file":   "../outside/secret",
		"link-dir":    "../outside",
		"link-abs":    secret,
		"link-passwd": "/etc/passwd",
		"link-proc":   "/proc/self/environ",
		"link-ws":     f.root,
		"link-inside": "inside",
	} {
		if err := os.Symlink(target, filepath.Join(extra, name)); err != nil {
			t.Fatal(err)
		}
	}

	if err := syscall.Mkfifo(filepath.Join(extra, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{
		extra + "/../outside/secret",
		extra + "/dir/../../outside/secret",
		extra + "/..",
		extra + "/link-file",
		extra + "/link-dir/secret",
		extra + "/link-abs",
		extra + "/link-passwd",
		extra + "/link-proc",
		extra + "/link-ws/x",
		extra + "/bad\x00name",
		extra,
		extra + "/",
		extra + "x/secret",
		"/proc/self/environ",
		"/etc/passwd",
		secret,
		// A relative path is the workspace's, never an extra root's.
		"../extra/inside",
		"extra/inside",
	} {
		status, body := f.download(t, path)
		if status == http.StatusOK || bytes.Contains(body, []byte("secret")) || bytes.Contains(body, []byte("root:")) {
			t.Errorf("download %q: status %d body %q", path, status, body)
		}

		if status, _ = f.unary(t, "filesystem.Filesystem/Remove", map[string]any{"path": path}); status == http.StatusOK {
			t.Errorf("Remove %q succeeded", path)
		}
	}

	// A named pipe is refused at once, not waited for.
	done := make(chan int, 1)

	go func() {
		status, _ := f.download(t, extra+"/fifo")
		done <- status
	}()

	select {
	case status := <-done:
		if status == http.StatusOK {
			t.Error("download of a named pipe succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("download of a named pipe blocks")
	}

	// A link that stays inside is read; no link is removed.
	if status, body := f.download(t, extra+"/link-inside"); status != http.StatusOK || string(body) != "inside" {
		t.Errorf("download through an inside link: status %d body %q", status, body)
	}

	for _, name := range []string{"link-inside", "link-file", "fifo"} {
		if status, _ := f.unary(t, "filesystem.Filesystem/Remove", map[string]any{"path": extra + "/" + name}); status == http.StatusOK {
			t.Errorf("Remove of %s succeeded", name)
		}
	}

	if b, _ := os.ReadFile(secret); string(b) != "secret" {
		t.Fatal("the file outside was touched")
	}
}

func TestExtraRootsThatAreRefused(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	workspace := filepath.Join(base, "ws", "workspace")
	if err = os.MkdirAll(filepath.Join(workspace, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	for name, target := range map[string]string{"to-etc": "/etc", "to-proc": "/proc/self", "to-ws": workspace, "to-root": "/"} {
		if err = os.Symlink(target, filepath.Join(base, name)); err != nil {
			t.Fatal(err)
		}
	}

	file := filepath.Join(base, "file")
	if err = os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	home, _ := os.UserHomeDir()

	bad := []string{
		"/", "//", "/proc", "/proc/self", "/sys", "/dev", "/dev/shm", "/etc", "/etc/ssl", "/run", "/usr/local/bin",
		"/var", "/var/run", "/home", "/root",
		"tmp", "./tmp", filepath.Join(base, "missing"), file,
		workspace, filepath.Dir(workspace), filepath.Join(workspace, "sub"), workspace + "/../workspace",
		filepath.Join(base, "to-etc"), filepath.Join(base, "to-proc"), filepath.Join(base, "to-ws"),
		filepath.Join(base, "to-root"),
	}
	if home != "" {
		bad = append(bad, home, filepath.Join(home, ".ssh"))
	}

	for _, root := range bad {
		d, nerr := boxd.New(boxd.Config{Root: workspace, ExtraRoots: []string{root}})
		if nerr == nil {
			_ = d.Close()

			t.Errorf("extra root %q was accepted", root)
		}
	}

	// A good one beside a bad one is not enough: the daemon does not start.
	good := filepath.Join(base, "good")
	if err = os.MkdirAll(good, 0o755); err != nil {
		t.Fatal(err)
	}

	if d, nerr := boxd.New(boxd.Config{Root: workspace, ExtraRoots: []string{good, "/etc"}}); nerr == nil {
		_ = d.Close()

		t.Error("a bad entry was skipped")
	}

	d, err := boxd.New(boxd.Config{Root: workspace, ExtraRoots: []string{good, ""}})
	if err != nil {
		t.Fatalf("a good extra root was refused: %v", err)
	}

	_ = d.Close()
}

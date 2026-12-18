package boxd_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/creack/pty"

	"github.com/aws300/agentbox/images/base/internal/boxd"
)

type fixture struct {
	root     string
	outside  string
	box      *httptest.Server
	contract *httptest.Server
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	f := &fixture{root: filepath.Join(base, "workspace"), outside: filepath.Join(base, "outside")}

	err = os.MkdirAll(f.outside, 0o755)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(f.outside, "secret"), []byte("secret"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	d, err := boxd.New(boxd.Config{Root: f.root, Shell: "/bin/sh", Logf: t.Logf})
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

	return f
}

// event is a process event in the Connect JSON mapping.
type event struct {
	Event struct {
		Start *struct {
			Pid uint32 `json:"pid"`
		} `json:"start"`
		Data *struct {
			Stdout string `json:"stdout"`
			Stderr string `json:"stderr"`
			Pty    string `json:"pty"`
		} `json:"data"`
		End *struct {
			ExitCode int    `json:"exitCode"`
			Exited   bool   `json:"exited"`
			Status   string `json:"status"`
			Error    string `json:"error"`
		} `json:"end"`
	} `json:"event"`
}

type result struct {
	pid            uint32
	stdout, stderr string
	pty            string
	exit           int
	ended          bool
	endError       string
	streamError    string
}

// start calls process.Process/Start the way agentbox does: the Connect
// protocol with JSON, one enveloped message per event.
func (f *fixture) start(t *testing.T, req map[string]any, header http.Header, onEvent func(event)) result {
	t.Helper()

	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}

	envelope := make([]byte, 5, 5+len(body))
	binary.BigEndian.PutUint32(envelope[1:], uint32(len(body)))
	envelope = append(envelope, body...)

	hreq, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		f.box.URL+"/process.Process/Start", bytes.NewReader(envelope))
	if err != nil {
		t.Fatal(err)
	}

	hreq.Header.Set("Content-Type", "application/connect+json")
	hreq.Header.Set("Connect-Protocol-Version", "1")

	for k, v := range header {
		hreq.Header[k] = v
	}

	resp, err := http.DefaultClient.Do(hreq)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("start: status %d: %s", resp.StatusCode, b)
	}

	var out result

	r := bufio.NewReader(resp.Body)

	for {
		var head [5]byte

		_, err = io.ReadFull(r, head[:])
		if err != nil {
			break
		}

		msg := make([]byte, binary.BigEndian.Uint32(head[1:]))

		_, err = io.ReadFull(r, msg)
		if err != nil {
			t.Fatalf("short message: %v", err)
		}

		if head[0]&2 != 0 { // end of stream
			var end struct {
				Error *struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}

			_ = json.Unmarshal(msg, &end)

			if end.Error != nil {
				out.streamError = end.Error.Code
			}

			break
		}

		var ev event

		err = json.Unmarshal(msg, &ev)
		if err != nil {
			t.Fatalf("event %s: %v", msg, err)
		}

		switch {
		case ev.Event.Start != nil:
			out.pid = ev.Event.Start.Pid
		case ev.Event.Data != nil:
			out.stdout += unb64(t, ev.Event.Data.Stdout)
			out.stderr += unb64(t, ev.Event.Data.Stderr)
			out.pty += unb64(t, ev.Event.Data.Pty)
		case ev.Event.End != nil:
			out.ended = true
			out.exit = ev.Event.End.ExitCode
			out.endError = ev.Event.End.Error
		}

		if onEvent != nil {
			onEvent(ev)
		}
	}

	return out
}

func unb64(t *testing.T, s string) string {
	t.Helper()

	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("base64: %v", err)
	}

	return string(b)
}

func sh(script string) map[string]any {
	return map[string]any{
		"process": map[string]any{"cmd": "/bin/sh", "args": []string{"-c", script}},
		"stdin":   false,
	}
}

// unary calls a unary Connect method with JSON and returns status and body.
func (f *fixture) unary(t *testing.T, method string, req any) (int, map[string]any) {
	t.Helper()

	body, _ := json.Marshal(req)

	resp, err := http.Post(f.box.URL+"/"+method, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	var out map[string]any

	_ = json.NewDecoder(resp.Body).Decode(&out)

	return resp.StatusCode, out
}

func (f *fixture) upload(t *testing.T, path string, data []byte) int {
	t.Helper()

	resp, err := http.Post(f.box.URL+"/files?path="+url.QueryEscape(path), "application/octet-stream", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	return resp.StatusCode
}

func (f *fixture) download(t *testing.T, path string) (int, []byte) {
	t.Helper()

	resp, err := http.Get(f.box.URL + "/files?path=" + url.QueryEscape(path))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	b, _ := io.ReadAll(resp.Body)

	return resp.StatusCode, b
}

func (f *fixture) ping(t *testing.T) string {
	t.Helper()

	resp, err := http.Get(f.contract.URL + "/ping")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	var out struct {
		Status string `json:"status"`
	}

	_ = json.NewDecoder(resp.Body).Decode(&out)

	return out.Status
}

func TestContract(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	if got := f.ping(t); got != "Healthy" {
		t.Fatalf("ping = %q, want Healthy", got)
	}

	// The initialisation is repeatable.
	for range 2 {
		resp, err := http.Post(f.contract.URL+"/invocations", "application/json", strings.NewReader(`{"action":"init"}`))
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("invocations: status %d", resp.StatusCode)
		}
	}

	resp, err := http.Get(f.box.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("health: status %d", resp.StatusCode)
	}

	// The contract listener does not serve the box protocol.
	resp, err = http.Get(f.contract.URL + "/files?path=x")
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("files on the contract port: status %d", resp.StatusCode)
	}
}

func TestProcessOutputAndExitCode(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	got := f.start(t, sh("echo out; echo err >&2; pwd; exit 3"), nil, nil)

	if got.pid == 0 || !got.ended || got.exit != 3 || got.streamError != "" {
		t.Fatalf("result = %+v", got)
	}

	if got.stdout != "out\n"+f.root+"\n" || got.stderr != "err\n" {
		t.Fatalf("stdout %q stderr %q", got.stdout, got.stderr)
	}
}

func TestProcessWorkingDirAndEnv(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	if err := os.MkdirAll(filepath.Join(f.root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	req := sh("pwd; echo $GREETING; echo ${AGENTBOX_IDENTITY_TOKEN:-none}")
	req["process"].(map[string]any)["cwd"] = "sub"
	req["process"].(map[string]any)["envs"] = map[string]string{"GREETING": "hello"}

	got := f.start(t, req, nil, nil)
	if got.stdout != filepath.Join(f.root, "sub")+"\nhello\nnone\n" {
		t.Fatalf("stdout %q", got.stdout)
	}

	// The identity header reaches the process only when it is sent.
	got = f.start(t, sh("echo $AGENTBOX_IDENTITY_TOKEN"), http.Header{boxd.IdentityHeader: {"tok"}}, nil)
	if got.stdout != "tok\n" {
		t.Fatalf("identity: stdout %q", got.stdout)
	}

	// A working directory outside the workspace is refused.
	for _, cwd := range []string{f.outside, "../outside", "missing"} {
		req = sh("pwd")
		req["process"].(map[string]any)["cwd"] = cwd

		got = f.start(t, req, nil, nil)
		if got.streamError != "invalid_argument" || got.ended {
			t.Fatalf("cwd %q: %+v", cwd, got)
		}
	}
}

func TestProcessTimeoutKillsTheGroup(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	marker := filepath.Join(f.root, "late")

	begin := time.Now()
	got := f.start(t, sh("(sleep 2; touch late) & sleep 30"), http.Header{"Connect-Timeout-Ms": {"300"}}, nil)

	if time.Since(begin) > 10*time.Second {
		t.Fatalf("the timeout did not end the process: %s", time.Since(begin))
	}

	if got.endError != "timed out" && got.streamError != "deadline_exceeded" {
		t.Fatalf("result = %+v", got)
	}

	time.Sleep(2500 * time.Millisecond)

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a child of the timed-out process kept running")
	}
}

func TestProcessBackgroundChildDoesNotHoldTheStream(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	begin := time.Now()
	got := f.start(t, sh("sleep 20 & echo started"), nil, nil)

	if !got.ended || got.exit != 0 || got.stdout != "started\n" {
		t.Fatalf("result = %+v", got)
	}

	if time.Since(begin) > 10*time.Second {
		t.Fatalf("the stream waited for the background child: %s", time.Since(begin))
	}
}

func TestPingIsBusyWhileAProcessRuns(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	var during string

	got := f.start(t, sh("echo go; sleep 1"), nil, func(ev event) {
		if ev.Event.Data != nil {
			during = f.ping(t)
		}
	})

	if !got.ended || during != "HealthyBusy" {
		t.Fatalf("ping during the process = %q, result %+v", during, got)
	}

	deadline := time.Now().Add(5 * time.Second)
	for f.ping(t) != "Healthy" {
		if time.Now().After(deadline) {
			t.Fatal("ping stayed busy after the process ended")
		}

		time.Sleep(20 * time.Millisecond)
	}
}

func TestProcessStdinAndSignal(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	req := map[string]any{"process": map[string]any{"cmd": "/bin/cat"}, "tag": "cat"}

	got := f.start(t, req, nil, func(ev event) {
		switch {
		case ev.Event.Start != nil:
			status, _ := f.unary(t, "process.Process/SendInput", map[string]any{
				"process": map[string]any{"tag": "cat"},
				"input":   map[string]any{"stdin": base64.StdEncoding.EncodeToString([]byte("ping\n"))},
			})
			if status != http.StatusOK {
				t.Errorf("SendInput: status %d", status)
			}

			_, list := f.unary(t, "process.Process/List", map[string]any{})
			if procs, _ := list["processes"].([]any); len(procs) != 1 {
				t.Errorf("List = %v", list)
			}
		case ev.Event.Data != nil:
			status, _ := f.unary(t, "process.Process/CloseStdin", map[string]any{"process": map[string]any{"tag": "cat"}})
			if status != http.StatusOK {
				t.Errorf("CloseStdin: status %d", status)
			}
		}
	})

	if got.stdout != "ping\n" || got.exit != 0 || !got.ended {
		t.Fatalf("result = %+v", got)
	}

	// SIGKILL through the API ends a process.
	got = f.start(t, map[string]any{"process": map[string]any{"cmd": "/bin/sleep", "args": []string{"30"}}, "stdin": false},
		nil, func(ev event) {
			if ev.Event.Start != nil {
				status, _ := f.unary(t, "process.Process/SendSignal", map[string]any{
					"process": map[string]any{"pid": ev.Event.Start.Pid}, "signal": "SIGNAL_SIGKILL",
				})
				if status != http.StatusOK {
					t.Errorf("SendSignal: status %d", status)
				}
			}
		})

	if !got.ended || got.exit != -1 {
		t.Fatalf("killed process: %+v", got)
	}

	if status, _ := f.unary(t, "process.Process/SendSignal", map[string]any{
		"process": map[string]any{"pid": 1}, "signal": "SIGNAL_SIGKILL",
	}); status != http.StatusNotFound {
		t.Fatalf("signal to a process boxd did not start: status %d", status)
	}
}

func TestProcessCommandNotFound(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	got := f.start(t, map[string]any{"process": map[string]any{"cmd": "/no/such/binary"}}, nil, nil)
	if got.streamError != "invalid_argument" {
		t.Fatalf("result = %+v", got)
	}
}

func TestFilesBinaryRoundTrip(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	data := make([]byte, 300_000)
	_, _ = rand.Read(data)

	if status := f.upload(t, "a/b/blob.bin", data); status != http.StatusOK {
		t.Fatalf("upload: status %d", status)
	}

	// Relative and absolute paths name the same file.
	for _, path := range []string{"a/b/blob.bin", filepath.Join(f.root, "a/b/blob.bin")} {
		status, got := f.download(t, path)
		if status != http.StatusOK || !bytes.Equal(got, data) {
			t.Fatalf("download %q: status %d, %d bytes", path, status, len(got))
		}
	}

	// Overwrite.
	if status := f.upload(t, "a/b/blob.bin", []byte("v2")); status != http.StatusOK {
		t.Fatalf("overwrite: status %d", status)
	}

	if _, got := f.download(t, "a/b/blob.bin"); string(got) != "v2" {
		t.Fatalf("after overwrite: %q", got)
	}

	if status, _ := f.download(t, "a/missing"); status != http.StatusNotFound {
		t.Fatalf("missing file: status %d", status)
	}

	if status, _ := f.download(t, "a"); status != http.StatusBadRequest {
		t.Fatalf("directory: status %d", status)
	}

	// No temporary file is left behind.
	entries, _ := os.ReadDir(filepath.Join(f.root, "a/b"))
	if len(entries) != 1 {
		t.Fatalf("entries = %v", entries)
	}
}

func TestFilesMultipartUpload(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	var body bytes.Buffer

	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "hello.txt")
	_, _ = part.Write([]byte("hello"))
	_ = mw.Close()

	resp, err := http.Post(f.box.URL+"/files", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	if _, got := f.download(t, "hello.txt"); string(got) != "hello" {
		t.Fatalf("content %q", got)
	}
}

func TestFilesRefuseTraversal(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	// Links that leave the workspace: to a file, to a directory, and an
	// absolute one.
	for name, target := range map[string]string{
		"link-file": "../outside/secret",
		"link-dir":  "../outside",
		"link-abs":  f.outside,
	} {
		if err := os.Symlink(target, filepath.Join(f.root, name)); err != nil {
			t.Fatal(err)
		}
	}

	secret := filepath.Join(f.outside, "secret")

	for _, path := range []string{
		"../outside/secret",
		"a/../../outside/secret",
		secret,
		"/etc/passwd",
		f.root + "/../outside/secret",
		"link-dir/secret",
		"link-abs/secret",
		"bad\x00name",
	} {
		if status, body := f.download(t, path); status == http.StatusOK || bytes.Contains(body, []byte("secret")) {
			t.Errorf("download %q: status %d body %q", path, status, body)
		}

		if status := f.upload(t, path, []byte("overwritten")); status == http.StatusOK {
			t.Errorf("upload %q succeeded", path)
		}

		for _, method := range []string{"Stat", "ListDir", "Remove", "MakeDir"} {
			status, _ := f.unary(t, "filesystem.Filesystem/"+method, map[string]any{"path": path})
			if status == http.StatusOK && method != "Remove" {
				t.Errorf("%s %q succeeded", method, path)
			}
		}

		if status, _ := f.unary(t, "filesystem.Filesystem/Move", map[string]any{
			"source": "link-file", "destination": path,
		}); status == http.StatusOK {
			t.Errorf("Move to %q succeeded", path)
		}
	}

	// A link is an entry of the workspace: it can be described, but reading
	// through it is refused, and writing to its name replaces the link
	// instead of following it.
	if status, _ := f.unary(t, "filesystem.Filesystem/Stat", map[string]any{"path": "link-file"}); status != http.StatusOK {
		t.Errorf("Stat of a link: status %d", status)
	}

	if status, body := f.download(t, "link-file"); status == http.StatusOK {
		t.Errorf("download through a link: %q", body)
	}

	if status := f.upload(t, "link-file", []byte("mine")); status != http.StatusOK {
		t.Errorf("upload over a link: status %d", status)
	}

	if _, body := f.download(t, "link-file"); string(body) != "mine" {
		t.Errorf("after replacing the link: %q", body)
	}

	got, err := os.ReadFile(secret)
	if err != nil || string(got) != "secret" {
		t.Fatalf("the file outside the workspace changed: %q, %v", got, err)
	}

	if entries, _ := os.ReadDir(f.outside); len(entries) != 1 {
		t.Fatalf("the directory outside the workspace changed: %v", entries)
	}
}

func TestFilesystemService(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	f.upload(t, "dir/one.txt", []byte("1"))
	f.upload(t, "dir/sub/two.txt", []byte("22"))

	status, out := f.unary(t, "filesystem.Filesystem/ListDir", map[string]any{"path": "dir"})
	if status != http.StatusOK {
		t.Fatalf("ListDir: status %d %v", status, out)
	}

	names := map[string]string{}

	for _, e := range out["entries"].([]any) {
		m := e.(map[string]any)
		names[m["name"].(string)] = m["type"].(string)
	}

	if len(names) != 2 || names["one.txt"] != "FILE_TYPE_FILE" || names["sub"] != "FILE_TYPE_DIRECTORY" {
		t.Fatalf("entries = %v", names)
	}

	_, out = f.unary(t, "filesystem.Filesystem/ListDir", map[string]any{"path": "dir", "depth": 2})
	if len(out["entries"].([]any)) != 3 {
		t.Fatalf("depth 2: %v", out)
	}

	status, out = f.unary(t, "filesystem.Filesystem/Stat", map[string]any{"path": "dir/sub/two.txt"})
	entry, _ := out["entry"].(map[string]any)

	if status != http.StatusOK || entry["size"] != "2" || entry["path"] != filepath.Join(f.root, "dir/sub/two.txt") {
		t.Fatalf("Stat: %d %v", status, out)
	}

	if status, _ = f.unary(t, "filesystem.Filesystem/MakeDir", map[string]any{"path": "dir/new/deep"}); status != http.StatusOK {
		t.Fatalf("MakeDir: status %d", status)
	}

	if status, _ = f.unary(t, "filesystem.Filesystem/MakeDir", map[string]any{"path": "dir/new"}); status != http.StatusConflict {
		t.Fatalf("MakeDir of an existing directory: status %d", status)
	}

	if status, _ = f.unary(t, "filesystem.Filesystem/Move", map[string]any{
		"source": "dir/one.txt", "destination": "moved/one.txt",
	}); status != http.StatusOK {
		t.Fatalf("Move: status %d", status)
	}

	if _, got := f.download(t, "moved/one.txt"); string(got) != "1" {
		t.Fatalf("moved content %q", got)
	}

	if status, _ = f.unary(t, "filesystem.Filesystem/Remove", map[string]any{"path": "dir"}); status != http.StatusOK {
		t.Fatalf("Remove: status %d", status)
	}

	if status, _ = f.unary(t, "filesystem.Filesystem/Remove", map[string]any{"path": "dir"}); status != http.StatusNotFound {
		t.Fatalf("Remove of a missing path: status %d", status)
	}

	if status, _ = f.unary(t, "filesystem.Filesystem/Remove", map[string]any{"path": f.root}); status == http.StatusOK {
		t.Fatal("the workspace root was removed")
	}

	if status, _ = f.unary(t, "filesystem.Filesystem/WatchDir", map[string]any{"path": "."}); status == http.StatusOK {
		t.Fatal("WatchDir is outside the implemented subset")
	}
}

func requirePTY(t *testing.T) {
	t.Helper()

	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pseudo-terminal available: %v", err)
	}

	_ = ptmx.Close()
	_ = tty.Close()
}

func TestProcessOnATerminal(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	f := newFixture(t)

	req := sh("stty size; test -t 1 && echo tty")
	req["pty"] = map[string]any{"size": map[string]any{"cols": 100, "rows": 30}}

	got := f.start(t, req, nil, nil)
	if !got.ended || got.exit != 0 || !strings.Contains(got.pty, "30 100") || !strings.Contains(got.pty, "tty") {
		t.Fatalf("result = %+v", got)
	}
}

func TestShellOverWebSocket(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	f := newFixture(t)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.box.URL, "http")+"/shell?cols=90&rows=20", nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.CloseNow() }()

	conn.SetReadLimit(1 << 20)

	for busyBy := time.Now().Add(5 * time.Second); f.ping(t) != "HealthyBusy"; {
		if time.Now().After(busyBy) {
			t.Fatal("an open shell does not keep the session busy")
		}

		time.Sleep(20 * time.Millisecond)
	}

	readUntil := func(want string) string {
		var seen strings.Builder

		for !strings.Contains(seen.String(), want) {
			typ, data, rerr := conn.Read(ctx)
			if rerr != nil {
				t.Fatalf("read (seen %q): %v", seen.String(), rerr)
			}

			if typ != websocket.MessageBinary {
				t.Fatalf("terminal output in a %v frame", typ)
			}

			seen.Write(data)
		}

		return seen.String()
	}

	write := func(s string) {
		if werr := conn.Write(ctx, websocket.MessageBinary, []byte(s)); werr != nil {
			t.Fatal(werr)
		}
	}

	write("stty size; pwd; echo ma''rk1\n")

	out := readUntil("mark1")
	if !strings.Contains(out, "20 90") || !strings.Contains(out, f.root) {
		t.Fatalf("output %q", out)
	}

	// A text frame of another type changes nothing: agentbox sends
	// {"type":"keepalive"} to a silent shell so that the session endpoint
	// does not close the connection as idle.
	if werr := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"keepalive"}`)); werr != nil {
		t.Fatal(werr)
	}

	write("stty size; echo ma''rk2\n")

	if out = readUntil("mark2"); !strings.Contains(out, "20 90") || strings.Contains(out, "keepalive") {
		t.Fatalf("after a keep-alive message: %q", out)
	}

	if werr := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":120,"rows":40}`)); werr != nil {
		t.Fatal(werr)
	}

	// The resize is applied asynchronously to the write that follows.
	deadline := time.Now().Add(10 * time.Second)

	for i := 0; ; i++ {
		write("stty size; echo ma''rk" + string(rune('a'+i)) + "\n")

		if strings.Contains(readUntil("mark"+string(rune('a'+i))), "40 120") {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the terminal was not resized")
		}

		time.Sleep(50 * time.Millisecond)
	}

	// The connection closes when the shell exits.
	write("exit\n")

	for {
		_, _, rerr := conn.Read(ctx)
		if rerr != nil {
			if websocket.CloseStatus(rerr) != websocket.StatusNormalClosure {
				t.Fatalf("close: %v", rerr)
			}

			break
		}
	}
}

// The build warmup hook runs the configured command on the "disk" call only,
// and never fails the runtime.
func TestWarmupHook(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	d, err := boxd.New(boxd.Config{Root: root, Warmup: "echo warmed >> warmup.log; exit 3", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(d.ContractHandler())
	t.Cleanup(srv.Close)

	for _, kind := range []string{"memory", "disk", ""} {
		req, rerr := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+boxd.WarmupPath, nil)
		if rerr != nil {
			t.Fatal(rerr)
		}

		req.Header.Set("X-Amzn-Bedrock-AgentCore-Runtime-Warmup-Type", kind)

		res, derr := http.DefaultClient.Do(req)
		if derr != nil {
			t.Fatal(derr)
		}

		_ = res.Body.Close()

		if res.StatusCode != http.StatusOK {
			t.Errorf("warmup %q: status %d", kind, res.StatusCode)
		}
	}

	got, err := os.ReadFile(filepath.Join(root, "warmup.log"))
	if err != nil || string(got) != "warmed\n" {
		t.Fatalf("the warmup command must run once, on the disk call: %q %v", got, err)
	}
}

// A request that names a session is served only by the daemon that was
// initialised with that session.
func TestSessionCheck(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	health := func(session string) (int, string) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.box.URL+"/health", nil)
		if err != nil {
			t.Fatal(err)
		}

		if session != "" {
			req.Header.Set(boxd.SessionHeader, session)
		}

		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = res.Body.Close()

		return res.StatusCode, res.Header.Get(boxd.ErrorHeader)
	}

	// Never initialised, as a daemon restored from the runtime's snapshot.
	if code, kind := health("box-1"); code != http.StatusGone || kind != boxd.ErrorSessionMismatch {
		t.Fatalf("before the initialisation: %d %q", code, kind)
	}

	if code, _ := health(""); code != http.StatusNoContent {
		t.Fatalf("a request that names no session: %d", code)
	}

	for range 2 { // the initialisation is repeatable
		res, err := http.Post(f.contract.URL+"/invocations", "application/json", //nolint:noctx // a test
			strings.NewReader(`{"action":"init","session":"box-1"}`))
		if err != nil {
			t.Fatal(err)
		}

		_ = res.Body.Close()

		if res.StatusCode != http.StatusOK {
			t.Fatalf("init: %d", res.StatusCode)
		}
	}

	if code, _ := health("box-1"); code != http.StatusNoContent {
		t.Fatalf("the session it was initialised with: %d", code)
	}

	if code, kind := health("box-2"); code != http.StatusGone || kind != boxd.ErrorSessionMismatch {
		t.Fatalf("another session: %d %q", code, kind)
	}
}

// POST /init sets the environment of the processes started afterwards.
func TestInitSetsEnvironment(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	post := func(body string) int {
		res, err := http.Post(f.box.URL+"/init", "application/json", strings.NewReader(body)) //nolint:noctx // a test
		if err != nil {
			t.Fatal(err)
		}

		_ = res.Body.Close()

		return res.StatusCode
	}

	// The fields of envd's /init that boxd has no use for are accepted.
	if code := post(`{"envVars":{"A":"1","B":"two words"},"accessToken":"t","defaultUser":"user"}`); code != http.StatusNoContent {
		t.Fatalf("init: %d", code)
	}

	// Repeatable: a later call overrides what it names and keeps the rest.
	if code := post(`{"envVars":{"A":"3"}}`); code != http.StatusNoContent {
		t.Fatalf("second init: %d", code)
	}

	req := sh(`echo "$A/$B/$C"`)
	req["process"].(map[string]any)["envs"] = map[string]string{"C": "call"}

	if got := f.start(t, req, nil, nil); got.stdout != "3/two words/call\n" {
		t.Fatalf("stdout %q", got.stdout)
	}

	for _, bad := range []string{`{"envVars":{"1A":"x"}}`, `{"envVars":{"A=B":"x"}}`, `{"envVars":{"":"x"}}`, `not json`} {
		if code := post(bad); code != http.StatusBadRequest {
			t.Fatalf("init %s: %d", bad, code)
		}
	}

	if got := f.start(t, sh(`echo "$A"`), nil, nil); got.stdout != "3\n" {
		t.Fatalf("a refused init must change nothing: %q", got.stdout)
	}
}

// A request that carries the no-terminal header can run a process but not
// start one on a terminal, nor open the shell.
func TestNoTerminalHeader(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	deny := http.Header{boxd.NoTerminalHeader: {"1"}}

	if got := f.start(t, sh("echo ok"), deny, nil); got.stdout != "ok\n" {
		t.Fatalf("a plain process: %+v", got)
	}

	req := sh("echo no")
	req["pty"] = map[string]any{"size": map[string]any{"cols": 80, "rows": 24}}

	if got := f.start(t, req, deny, nil); got.streamError != "permission_denied" || got.ended || got.pty != "" {
		t.Fatalf("a process on a terminal: %+v", got)
	}

	hreq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.box.URL+"/shell", nil)
	if err != nil {
		t.Fatal(err)
	}

	hreq.Header = deny.Clone()

	res, err := http.DefaultClient.Do(hreq)
	if err != nil {
		t.Fatal(err)
	}

	_ = res.Body.Close()

	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("shell: %d", res.StatusCode)
	}
}

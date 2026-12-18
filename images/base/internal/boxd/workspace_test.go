package boxd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/aws300/agentbox/images/base/internal/boxd"
	"github.com/aws300/agentbox/images/base/internal/boxinit"
	"github.com/aws300/agentbox/images/base/internal/initwire"
)

const (
	wsSecret = "SECRETsecretSECRETsecretSECRETsecretSECR"
	wsToken  = "TOKENtokenTOKENtokenTOKENtokenTOKENtokenTOKENtoken"
	wsMember = `{"type":"efs","fileSystem":"fs-0123456789abcdef0","accessPoint":"fsap-0123456789abcdef0",` +
		`"region":"us-west-2","credentials":{"accessKeyId":"ASIAEXAMPLEEXAMPLE00","secretAccessKey":"` + wsSecret +
		`","sessionToken":"` + wsToken + `"}}`
)

// fakeInit stands in for boxd-init.
type fakeInit struct {
	mu       sync.Mutex
	requests []string
	reply    initwire.Reply
	// during runs while the request is handled, as the mount would.
	during func()
}

func (f *fakeInit) Do(_ context.Context, request []byte) (*initwire.Reply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// boxd wipes its buffer afterwards: keep a copy.
	f.requests = append(f.requests, string(request))

	if f.during != nil {
		f.during()
	}

	r := f.reply

	return &r, nil
}

func (f *fakeInit) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.requests...)
}

type wsFixture struct {
	contract, box *httptest.Server
	root          string
	logs          *bytes.Buffer
	logMu         sync.Mutex
}

func newWorkspaceFixture(t *testing.T, init boxd.InitClient) *wsFixture {
	t.Helper()

	f := &wsFixture{root: filepath.Join(t.TempDir(), "workspace"), logs: &bytes.Buffer{}}

	d, err := boxd.New(boxd.Config{Root: f.root, Shell: "/bin/sh", Init: init, Warmup: "true", Logf: func(format string, args ...any) {
		f.logMu.Lock()
		defer f.logMu.Unlock()

		_, _ = f.logs.WriteString(strings.TrimSpace(format) + " ")
		_ = json.NewEncoder(f.logs).Encode(args)
	}})
	if err != nil {
		t.Fatal(err)
	}

	f.contract = httptest.NewServer(d.ContractHandler())
	f.box = httptest.NewServer(d.BoxHandler())

	t.Cleanup(func() {
		f.contract.Close()
		f.box.Close()

		_ = d.Close()
	})

	return f
}

func (f *wsFixture) invoke(t *testing.T, body string) (int, map[string]any) {
	t.Helper()

	resp, err := http.Post(f.contract.URL+"/invocations", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	raw, _ := io.ReadAll(resp.Body)

	for _, v := range []string{wsSecret, wsToken, "ASIAEXAMPLEEXAMPLE00"} {
		if bytes.Contains(raw, []byte(v)) {
			t.Fatalf("the answer carries a credential: %s", raw)
		}
	}

	var out map[string]any

	_ = json.Unmarshal(raw, &out)

	return resp.StatusCode, out
}

// health asks the box protocol as agentbox does, naming the session.
func (f *wsFixture) health(t *testing.T, session string) int {
	t.Helper()

	req, _ := http.NewRequest(http.MethodGet, f.box.URL+"/health", nil)
	req.Header.Set(boxd.SessionHeader, session)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	return resp.StatusCode
}

func (f *wsFixture) noSecretLogged(t *testing.T) {
	t.Helper()

	f.logMu.Lock()
	defer f.logMu.Unlock()

	for _, v := range []string{wsSecret, wsToken, "ASIAEXAMPLEEXAMPLE00"} {
		if strings.Contains(f.logs.String(), v) {
			t.Fatalf("a credential was logged: %s", f.logs.String())
		}
	}
}

// TestInitWithoutBoxdInit: an image, or a start, without boxd-init behaves
// as before, and refuses a workspace instead of ignoring it.
func TestInitWithoutBoxdInit(t *testing.T) {
	t.Parallel()

	f := newWorkspaceFixture(t, nil)

	status, out := f.invoke(t, `{"action":"init","session":"s1"}`)
	if status != http.StatusOK || out["status"] != "ready" || out["workspace"] != "local" {
		t.Fatalf("plain init: %d %v", status, out)
	}

	f2 := newWorkspaceFixture(t, nil)

	status, out = f2.invoke(t, `{"action":"init","session":"s1","workspace":`+wsMember+`}`)
	if status != http.StatusOK || out["status"] != "error" || out["code"] != initwire.CodeUnsupported {
		t.Fatalf("workspace without boxd-init: %d %v", status, out)
	}

	if got := f2.health(t, "s1"); got != http.StatusGone {
		t.Fatalf("the box protocol answers %d for a session whose init failed, want 410", got)
	}
}

// TestInitPassesTheWorkspaceOn: boxd hands the workspace member to boxd-init
// as it came, reports what boxd-init answers, and opens the mounted
// directory.
func TestInitPassesTheWorkspaceOn(t *testing.T) {
	t.Parallel()

	fi := &fakeInit{reply: initwire.Reply{OK: true, Workspace: initwire.StateMounted, MountMillis: 1200}}
	f := newWorkspaceFixture(t, fi)

	// What a mount does to the path: another directory is there afterwards.
	fi.during = func() {
		_ = os.Rename(f.root, f.root+".covered")
		_ = os.Mkdir(f.root, 0o755)
		_ = os.WriteFile(filepath.Join(f.root, "from-the-mount.txt"), []byte("mounted"), 0o644)
	}

	status, out := f.invoke(t, `{"action":"init","session":"s1","workspace":`+wsMember+`}`)
	if status != http.StatusOK || out["status"] != "ready" || out["workspace"] != "mounted" {
		t.Fatalf("init: %d %v", status, out)
	}

	seen := fi.seen()
	if len(seen) != 1 || seen[0] != `{"op":"init","session":"s1","workspace":`+wsMember+`}` {
		t.Fatalf("boxd-init got %q", seen)
	}

	// The request boxd sends is one boxd-init accepts.
	if _, err := initwire.Decode([]byte(seen[0])); err != nil {
		t.Fatalf("boxd-init would refuse it: %v", err)
	}

	if got := f.health(t, "s1"); got != http.StatusNoContent {
		t.Fatalf("health %d", got)
	}

	resp, err := http.Get(f.box.URL + "/files?path=from-the-mount.txt")
	if err != nil {
		t.Fatal(err)
	}

	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK || string(raw) != "mounted" {
		t.Fatalf("the file API still reads the covered directory: %d %q", resp.StatusCode, raw)
	}

	// The repeat of a retry: no new mount, nothing reopened.
	fi.mu.Lock()
	fi.during = nil
	fi.reply = initwire.Reply{OK: true, Workspace: initwire.StateMounted}
	fi.mu.Unlock()

	status, out = f.invoke(t, `{"action":"init","session":"s1","workspace":`+wsMember+`}`)
	if status != http.StatusOK || out["workspace"] != "mounted" {
		t.Fatalf("repeat: %d %v", status, out)
	}

	f.noSecretLogged(t)
}

// TestInitFailureIsNotABox: a refused or failed mount is an error with its
// code, and the session is not initialised.
func TestInitFailureIsNotABox(t *testing.T) {
	t.Parallel()

	for _, code := range []string{
		initwire.CodeAccessDenied, initwire.CodeMountFailed, initwire.CodeTimeout, initwire.CodeRefused, initwire.CodeInvalid,
	} {
		fi := &fakeInit{reply: initwire.Reply{Code: code, Message: "no"}}
		f := newWorkspaceFixture(t, fi)

		status, out := f.invoke(t, `{"action":"init","session":"s1","workspace":`+wsMember+`}`)
		if status != http.StatusOK || out["status"] != "error" || out["code"] != code || out["workspace"] != nil {
			t.Fatalf("%s: %d %v", code, status, out)
		}

		if got := f.health(t, "s1"); got != http.StatusGone {
			t.Fatalf("%s: the box protocol answers %d, want 410", code, got)
		}

		f.noSecretLogged(t)
	}
}

// TestInitAlwaysSettlesTheBox: with boxd-init every initialisation is passed
// on, also one without a workspace or without a session, so that the box is
// settled before any of its commands can ask.
func TestInitAlwaysSettlesTheBox(t *testing.T) {
	t.Parallel()

	fi := &fakeInit{reply: initwire.Reply{OK: true, Workspace: initwire.StateLocal}}
	f := newWorkspaceFixture(t, fi)

	for _, body := range []string{`{"action":"init","session":"s1"}`, ``, `not json`, `{"workspace":null}`} {
		status, out := f.invoke(t, body)
		if status != http.StatusOK || out["workspace"] != "local" {
			t.Fatalf("%q: %d %v", body, status, out)
		}
	}

	want := []string{
		`{"op":"init","session":"s1"}`, `{"op":"init","session":"-"}`, `{"op":"init","session":"-"}`, `{"op":"init","session":"-"}`,
	}
	if got := fi.seen(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("boxd-init got %q, want %q", got, want)
	}

	status, out := f.invoke(t, `{"action":"init","workspace":`+wsMember+`}`)
	if status != http.StatusOK || out["code"] != initwire.CodeInvalid {
		t.Fatalf("a workspace without a session: %d %v", status, out)
	}
}

// TestRefreshAction: the refresh is passed on as a refresh and does not
// change the session of the box.
func TestRefreshAction(t *testing.T) {
	t.Parallel()

	fi := &fakeInit{reply: initwire.Reply{OK: true, Workspace: initwire.StateMounted}}
	f := newWorkspaceFixture(t, fi)

	_, _ = f.invoke(t, `{"action":"init","session":"s1","workspace":`+wsMember+`}`)

	status, out := f.invoke(t, `{"action":"workspace-refresh","session":"s2","workspace":`+wsMember+`}`)
	if status != http.StatusOK || out["status"] != "ready" {
		t.Fatalf("refresh: %d %v", status, out)
	}

	seen := fi.seen()
	if !strings.HasPrefix(seen[1], `{"op":"refresh","session":"s2","workspace":`) {
		t.Fatalf("boxd-init got %q", seen[1])
	}

	if got := f.health(t, "s1"); got != http.StatusNoContent {
		t.Fatalf("the session changed with a refresh: health %d", got)
	}

	f.noSecretLogged(t)
}

func TestWarmupReachesBoxdInit(t *testing.T) {
	t.Parallel()

	fi := &fakeInit{reply: initwire.Reply{OK: true}}
	f := newWorkspaceFixture(t, fi)

	for _, kind := range []string{"memory", "disk"} {
		req, _ := http.NewRequest(http.MethodPost, f.contract.URL+boxd.WarmupPath, nil)
		req.Header.Set("X-Amzn-Bedrock-AgentCore-Runtime-Warmup-Type", kind)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()
	}

	if got := fi.seen(); len(got) != 1 || got[0] != `{"op":"warmup"}` {
		t.Fatalf("boxd-init got %q, want one warmup", got)
	}
}

// TestOverTheSocket: boxd and boxd-init's supervisor over a real socket
// pair, as in the image: the descriptor from the environment, one request,
// one reply.
func TestOverTheSocket(t *testing.T) { //nolint:paralleltest // sets an environment variable
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}

	end := os.NewFile(uintptr(pair[0]), "boxd")

	conn, err := net.FileConn(end)
	_ = end.Close()

	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.Close() }()

	m := &socketMounter{}
	sup := boxinit.New(boxinit.Config{Mounter: m})

	go func() {
		buf := make([]byte, initwire.MaxMessage+1)

		for {
			n, rerr := conn.Read(buf)
			if rerr != nil {
				return
			}

			_, _ = conn.Write(sup.Handle(context.Background(), buf[:n]))
		}
	}()

	t.Setenv(initwire.FDEnv, strconv.Itoa(pair[1]))

	client, err := boxd.InitFromEnv()
	if err != nil || client == nil {
		t.Fatalf("InitFromEnv: %v %v", client, err)
	}

	if os.Getenv(initwire.FDEnv) != "" {
		t.Fatal("the descriptor variable stays in the environment of the box's commands")
	}

	f := newWorkspaceFixture(t, client)

	status, out := f.invoke(t, `{"action":"init","session":"s1","workspace":`+wsMember+`}`)
	if status != http.StatusOK || out["workspace"] != "mounted" {
		t.Fatalf("init: %d %v", status, out)
	}

	status, out = f.invoke(t, `{"action":"init","session":"s1","workspace":`+
		strings.Replace(wsMember, "fsap-0123456789abcdef0", "fsap-0fedcba9876543210", 1)+`}`)
	if status != http.StatusOK || out["code"] != initwire.CodeRefused {
		t.Fatalf("another access point: %d %v", status, out)
	}

	status, out = f.invoke(t, `{"action":"init","session":"s1","workspace":{"type":"efs","target":"/etc"}}`)
	if status != http.StatusOK || out["code"] != initwire.CodeInvalid {
		t.Fatalf("a target: %d %v", status, out)
	}

	if m.mounts != 1 {
		t.Fatalf("%d mounts, want one", m.mounts)
	}

	f.noSecretLogged(t)
}

type socketMounter struct{ mounts int }

func (m *socketMounter) Mount(context.Context, *initwire.Workspace) error   { m.mounts++; return nil }
func (m *socketMounter) Refresh(context.Context, *initwire.Workspace) error { return nil }
func (m *socketMounter) Warmup(context.Context)                             {}

func TestInitFromEnvWithoutBoxdInit(t *testing.T) { //nolint:paralleltest // reads the environment
	t.Setenv(initwire.FDEnv, "")

	client, err := boxd.InitFromEnv()
	if client != nil || err != nil {
		t.Fatalf("got %v, %v; want no client and no error", client, err)
	}

	t.Setenv(initwire.FDEnv, "stdin")

	if _, err = boxd.InitFromEnv(); err == nil {
		t.Fatal("a descriptor that is no number was accepted")
	}
}

const wsKey = "refresh-key-refresh-key-refresh-key-0001"

// TestFlushAction: "workspace-flush" is checked by boxd-init first, then
// ends the box, then is passed on with the key undecoded; the answer is
// always 200.
func TestFlushAction(t *testing.T) {
	t.Parallel()

	fi := &fakeInit{reply: initwire.Reply{OK: true, Workspace: initwire.StateMounted, MountMillis: 5}}
	f := newWorkspaceFixture(t, fi)

	status, out := f.invoke(t, `{"action":"init","session":"s1","workspace":`+wsMember+`}`)
	if status != http.StatusOK || out["status"] != "ready" {
		t.Fatalf("init: %d %v", status, out)
	}

	// Refused by boxd-init: nothing ends.
	fi.mu.Lock()
	fi.reply = initwire.Reply{Code: initwire.CodeRefused, Message: "wrong refresh key"}
	fi.mu.Unlock()

	status, out = f.invoke(t, `{"action":"workspace-flush","session":"s1","workspace":{"refreshKey":"`+wsKey+`"}}`)
	if status != http.StatusOK || out["status"] != "error" || out["code"] != initwire.CodeRefused {
		t.Fatalf("refused flush: %d %v", status, out)
	}

	if got := f.health(t, "s1"); got != http.StatusNoContent {
		t.Fatalf("the box answers %d after a refused flush, want 204", got)
	}

	if seen := fi.seen(); !strings.HasPrefix(seen[len(seen)-1], `{"op":"flush-begin"`) {
		t.Fatalf("a refused flush went past the check: %s", strings.ReplaceAll(seen[len(seen)-1], wsKey, "<key>"))
	}

	// Malformed: answered by boxd itself.
	before := len(fi.seen())

	for _, body := range []string{
		`{"action":"workspace-flush","session":"s1"}`,
		`{"action":"workspace-flush","session":"s1","workspace":{"refreshKey":"` + wsKey + `"},"timeoutSeconds":301}`,
		`{"action":"workspace-flush","session":"s1","workspace":{"refreshKey":"` + wsKey + `"},"timeoutSeconds":0}`,
		`{"action":"workspace-flush","session":"s1","workspace":{"refreshKey":"` + wsKey + `"},"timeoutSeconds":"9"}`,
	} {
		status, out = f.invoke(t, body)
		if status != http.StatusOK || out["status"] != "error" || out["code"] != initwire.CodeInvalid {
			t.Fatalf("%s: %d %v", body, status, out)
		}
	}

	if len(fi.seen()) != before {
		t.Fatal("a malformed flush reached boxd-init")
	}

	// Accepted.
	fi.mu.Lock()
	fi.reply = initwire.Reply{OK: true, Workspace: initwire.StateLocal, Flushed: true, FlushMillis: 3200}
	fi.mu.Unlock()

	status, out = f.invoke(t,
		`{"action":"workspace-flush","session":"s1","workspace":{"refreshKey":"`+wsKey+`"},"timeoutSeconds":45}`)
	if status != http.StatusOK || out["status"] != "flushed" || out["seconds"] != 3.2 || out["version"] != boxd.Version {
		t.Fatalf("flush: %d %v", status, out)
	}

	seen := fi.seen()
	begin, flush := seen[len(seen)-2], seen[len(seen)-1]

	if begin != `{"op":"flush-begin","session":"s1","workspace":{"refreshKey":"`+wsKey+`"}}` ||
		flush != `{"op":"flush","session":"s1","timeoutSeconds":45,"workspace":{"refreshKey":"`+wsKey+`"}}` {
		t.Fatalf("passed on: %s / %s", strings.ReplaceAll(begin, wsKey, "<key>"), strings.ReplaceAll(flush, wsKey, "<key>"))
	}

	// The box has ended: with or without the session header.
	for _, session := range []string{"s1", ""} {
		req, _ := http.NewRequest(http.MethodGet, f.box.URL+"/health", nil)
		if session != "" {
			req.Header.Set(boxd.SessionHeader, session)
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusGone || resp.Header.Get(boxd.ErrorHeader) != boxd.ErrorFlushed {
			t.Fatalf("the box protocol after a flush: %d %q", resp.StatusCode, resp.Header.Get(boxd.ErrorHeader))
		}
	}

	// Safe to call twice.
	fi.mu.Lock()
	fi.reply = initwire.Reply{OK: true, Workspace: initwire.StateLocal, Flushed: true}
	fi.mu.Unlock()

	status, out = f.invoke(t, `{"action":"workspace-flush","session":"s1","workspace":{"refreshKey":"`+wsKey+`"}}`)
	if status != http.StatusOK || out["status"] != "flushed" || out["seconds"] != 0.0 {
		t.Fatalf("second flush: %d %v", status, out)
	}

	f.logMu.Lock()
	defer f.logMu.Unlock()

	if strings.Contains(f.logs.String(), wsKey) {
		t.Fatalf("the refresh key was logged: %s", f.logs.String())
	}
}

// TestFlushWithoutBoxdInit: an image without boxd-init has nothing to flush
// and says so.
func TestFlushWithoutBoxdInit(t *testing.T) {
	t.Parallel()

	f := newWorkspaceFixture(t, nil)

	status, out := f.invoke(t, `{"action":"workspace-flush","session":"s1","workspace":{"refreshKey":"`+wsKey+`"}}`)
	if status != http.StatusOK || out["status"] != "error" || out["code"] != initwire.CodeUnsupported {
		t.Fatalf("flush without boxd-init: %d %v", status, out)
	}
}

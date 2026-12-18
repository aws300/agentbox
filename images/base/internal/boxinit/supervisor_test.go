package boxinit_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws300/agentbox/images/base/internal/boxinit"
	"github.com/aws300/agentbox/images/base/internal/initwire"
)

const (
	secret = "SECRETsecretSECRETsecretSECRETsecretSECR"
	token  = "TOKENtokenTOKENtokenTOKENtokenTOKENtokenTOKENtoken"
	keyA   = "refresh-key-refresh-key-refresh-key-0001"
	fsA    = "fs-0123456789abcdef0"
	apA    = "fsap-00000000000000aaa"
	apB    = "fsap-00000000000000bbb"
)

// fakeMounter records what the supervisor asks of it.
type fakeMounter struct {
	mu        sync.Mutex
	mounts    []initwire.Workspace
	refreshes []initwire.Workspace
	warmups   int
	fail      error
	block     bool
}

func (f *fakeMounter) Mount(ctx context.Context, w *initwire.Workspace) error {
	f.mu.Lock()
	f.mounts = append(f.mounts, *w)
	fail, block := f.fail, f.block
	f.mu.Unlock()

	if block {
		<-ctx.Done()

		return ctx.Err()
	}

	return fail
}

func (f *fakeMounter) Refresh(_ context.Context, w *initwire.Workspace) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.refreshes = append(f.refreshes, *w)

	return nil
}

func (f *fakeMounter) Warmup(context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.warmups++
}

func (f *fakeMounter) count() (mounts, refreshes, warmups int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.mounts), len(f.refreshes), f.warmups
}

type request struct {
	op, session, fs, ap, region, key string
	workspace                        bool
}

func (r request) bytes(t *testing.T) []byte {
	t.Helper()

	m := map[string]any{"op": r.op}
	if r.session != "" {
		m["session"] = r.session
	}

	if r.workspace {
		ws := map[string]any{
			"type": "efs", "fileSystem": r.fs, "accessPoint": r.ap, "region": r.region,
			"credentials": map[string]any{"accessKeyId": "ASIAEXAMPLEEXAMPLE00", "secretAccessKey": secret, "sessionToken": token},
		}
		if r.key != "" {
			ws["refreshKey"] = r.key
		}

		m["workspace"] = ws
	}

	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func initA(session string) request {
	return request{op: "init", session: session, workspace: true, fs: fsA, ap: apA, region: "us-west-2", key: keyA}
}

func send(t *testing.T, s *boxinit.Supervisor, r request) initwire.Reply {
	t.Helper()

	raw := s.Handle(context.Background(), r.bytes(t))

	// No answer ever carries a value of the credentials or the key.
	for _, v := range []string{secret, token, keyA, "ASIAEXAMPLEEXAMPLE00"} {
		if strings.Contains(string(raw), v) {
			t.Fatalf("the reply carries a secret: %s", raw)
		}
	}

	var reply initwire.Reply

	err := json.Unmarshal(raw, &reply)
	if err != nil {
		t.Fatalf("reply %q: %v", raw, err)
	}

	return reply
}

func want(t *testing.T, what string, got initwire.Reply, code string) {
	t.Helper()

	switch {
	case code == "" && !got.OK:
		t.Fatalf("%s: refused with %s (%s)", what, got.Code, got.Message)
	case code != "" && (got.OK || got.Code != code):
		t.Fatalf("%s: got ok=%v code=%q, want %s", what, got.OK, got.Code, code)
	}
}

// TestNoWorkspaceStaysLocal: a box that was initialised without a workspace
// never gets one, whoever asks later.
func TestNoWorkspaceStaysLocal(t *testing.T) {
	t.Parallel()

	m := &fakeMounter{}
	s := boxinit.New(boxinit.Config{Mounter: m})

	r := send(t, s, request{op: "init", session: "s1"})
	want(t, "init without a workspace", r, "")

	if r.Workspace != initwire.StateLocal {
		t.Fatalf("workspace %q, want local", r.Workspace)
	}

	want(t, "a workspace afterwards", send(t, s, initA("s1")), initwire.CodeRefused)
	want(t, "a workspace afterwards, another session", send(t, s, initA("s2")), initwire.CodeRefused)
	want(t, "the same init again", send(t, s, request{op: "init", session: "s1"}), "")
	// Without a mount a daemon may serve another session, as before.
	want(t, "another session without a workspace", send(t, s, request{op: "init", session: "s2"}), "")

	if n, _, _ := m.count(); n != 0 {
		t.Fatalf("%d mounts, want none", n)
	}
}

// TestSingleMountOnly: the first initialisation mounts once; nothing later
// mounts again or mounts anything else.
func TestSingleMountOnly(t *testing.T) {
	t.Parallel()

	m := &fakeMounter{}
	s := boxinit.New(boxinit.Config{Mounter: m})

	r := send(t, s, initA("s1"))
	want(t, "first init", r, "")

	if r.Workspace != initwire.StateMounted || r.MountMillis <= 0 {
		t.Fatalf("reply %+v, want mounted with a duration", r)
	}

	// agentbox repeats the initialisation on a retry.
	again := send(t, s, initA("s1"))
	want(t, "the same init again", again, "")

	if again.Workspace != initwire.StateMounted || again.MountMillis != 0 {
		t.Fatalf("repeat %+v, want mounted and no new mount", again)
	}

	other := initA("s1")
	other.ap = apB
	want(t, "another access point", send(t, s, other), initwire.CodeRefused)

	other = initA("s1")
	other.fs = "fs-0fedcba9876543210"
	want(t, "another file system", send(t, s, other), initwire.CodeRefused)

	other = initA("s1")
	other.region = "eu-west-1"
	want(t, "another region", send(t, s, other), initwire.CodeRefused)

	want(t, "another session", send(t, s, initA("s2")), initwire.CodeRefused)
	want(t, "another session without a workspace", send(t, s, request{op: "init", session: "s2"}), initwire.CodeRefused)
	want(t, "the session without its workspace", send(t, s, request{op: "init", session: "s1"}), initwire.CodeRefused)

	mounts, _, _ := m.count()
	if mounts != 1 {
		t.Fatalf("%d mounts, want exactly one", mounts)
	}

	if got := m.mounts[0]; got.AccessPoint != apA || got.FileSystem != fsA || got.Credentials.SecretAccessKey != secret {
		t.Fatalf("mounted %+v", got)
	}
}

// TestMountFailureIsReported: a failed mount is an error with its code, the
// box is not "local" instead, and only the same request may try again.
func TestMountFailureIsReported(t *testing.T) {
	t.Parallel()

	m := &fakeMounter{fail: initwire.Errorf(initwire.CodeAccessDenied, "denied")}
	s := boxinit.New(boxinit.Config{Mounter: m})

	r := send(t, s, initA("s1"))
	want(t, "a denied mount", r, initwire.CodeAccessDenied)

	if r.Workspace != "" {
		t.Fatalf("a failed mount reports the workspace %q", r.Workspace)
	}

	want(t, "falling back to local", send(t, s, request{op: "init", session: "s1"}), initwire.CodeRefused)

	other := initA("s1")
	other.ap = apB
	want(t, "another access point after a failure", send(t, s, other), initwire.CodeRefused)

	m.mu.Lock()
	m.fail = nil
	m.mu.Unlock()

	r = send(t, s, initA("s1"))
	want(t, "the retry", r, "")

	if mounts, _, _ := m.count(); mounts != 2 || r.Workspace != initwire.StateMounted {
		t.Fatalf("mounts=%d workspace=%q, want the second attempt to mount", mounts, r.Workspace)
	}
}

func TestMountTimeout(t *testing.T) {
	t.Parallel()

	s := boxinit.New(boxinit.Config{Mounter: &fakeMounter{block: true}, MountTimeout: 50 * time.Millisecond})

	want(t, "a mount that hangs", send(t, s, initA("s1")), initwire.CodeTimeout)
}

func TestUnsupportedAndPinnedFileSystem(t *testing.T) {
	t.Parallel()

	m := &fakeMounter{}
	s := boxinit.New(boxinit.Config{Mounter: m, Unsupported: "the image has no mount helper"})

	want(t, "an image that cannot mount", send(t, s, initA("s1")), initwire.CodeUnsupported)
	want(t, "and still works without", send(t, boxinit.New(boxinit.Config{Mounter: m, Unsupported: "x"}),
		request{op: "init", session: "s1"}), "")

	pinned := boxinit.New(boxinit.Config{Mounter: m, FileSystem: "fs-0fedcba9876543210"})
	want(t, "not the image's file system", send(t, pinned, initA("s1")), initwire.CodeRefused)

	if n, _, _ := m.count(); n != 0 {
		t.Fatalf("%d mounts, want none", n)
	}
}

// TestRefreshNeedsTheKey: new credentials are accepted only for the mounted
// workspace, its session, and with the key of the first initialisation.
func TestRefreshNeedsTheKey(t *testing.T) {
	t.Parallel()

	m := &fakeMounter{}
	s := boxinit.New(boxinit.Config{Mounter: m})

	refresh := initA("s1")
	refresh.op = "refresh"

	want(t, "a refresh before any init", send(t, s, refresh), initwire.CodeRefused)
	want(t, "init", send(t, s, initA("s1")), "")

	wrong := refresh
	wrong.key = "another-key-another-key-another-key-0002"
	want(t, "a wrong key", send(t, s, wrong), initwire.CodeRefused)

	wrong = refresh
	wrong.session = "s2"
	want(t, "another session", send(t, s, wrong), initwire.CodeRefused)

	wrong = refresh
	wrong.ap = apB
	want(t, "another access point", send(t, s, wrong), initwire.CodeRefused)

	if _, n, _ := m.count(); n != 0 {
		t.Fatalf("%d refreshes after refusals", n)
	}

	want(t, "the right key", send(t, s, refresh), "")

	if _, n, _ := m.count(); n != 1 {
		t.Fatalf("%d refreshes, want one", n)
	}

	// A box whose init carried no key accepts no refresh at all.
	noKey := boxinit.New(boxinit.Config{Mounter: m})
	first := initA("s1")
	first.key = ""
	want(t, "init without a key", send(t, noKey, first), "")
	want(t, "a refresh of a box without a key", send(t, noKey, refresh), initwire.CodeRefused)

	// And a box without a workspace has nothing to refresh.
	local := boxinit.New(boxinit.Config{Mounter: m})
	want(t, "init", send(t, local, request{op: "init", session: "s1"}), "")
	want(t, "a refresh of a local box", send(t, local, refresh), initwire.CodeRefused)
}

// TestWarmupOnlyBeforeASession: the warmup belongs to the preparation of the
// runtime; once a box is initialised its user could ask for it.
func TestWarmupOnlyBeforeASession(t *testing.T) {
	t.Parallel()

	m := &fakeMounter{}
	s := boxinit.New(boxinit.Config{Mounter: m})

	want(t, "warmup", send(t, s, request{op: "warmup"}), "")
	want(t, "init", send(t, s, request{op: "init", session: "s1"}), "")
	want(t, "warmup after init", send(t, s, request{op: "warmup"}), initwire.CodeRefused)

	if _, _, n := m.count(); n != 1 {
		t.Fatalf("%d warmups, want one", n)
	}

	// The warmup does not settle anything: a session after it can mount.
	fresh := boxinit.New(boxinit.Config{Mounter: m})
	want(t, "warmup", send(t, fresh, request{op: "warmup"}), "")
	want(t, "init with a workspace after the warmup", send(t, fresh, initA("s1")), "")
}

func TestInvalidRequestChangesNothing(t *testing.T) {
	t.Parallel()

	m := &fakeMounter{}
	s := boxinit.New(boxinit.Config{Mounter: m})

	bad := initA("s1")
	bad.ap = "fsap-00000000000000aaa,rw"
	want(t, "an invalid request", send(t, s, bad), initwire.CodeInvalid)

	raw := s.Handle(context.Background(), []byte(`{"op":"init","session":"s1","workspace":{"type":"efs","target":"/etc"}}`))
	if !strings.Contains(string(raw), initwire.CodeInvalid) {
		t.Fatalf("a request with a target: %s", raw)
	}

	// Nothing was settled by them.
	want(t, "the first valid init", send(t, s, initA("s1")), "")

	if n, _, _ := m.count(); n != 1 {
		t.Fatalf("%d mounts, want one", n)
	}
}

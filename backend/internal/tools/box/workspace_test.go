package box

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/wsgrant"
	"github.com/aws300/agentbox/backend/internal/wsgrant/wsgranttest"
)

const (
	wsFileSystem = "fs-0123456789abcdef0"
	wsAccount    = "000000000000"
	wsIssuer     = "https://caller.example.com"
	wsAudience   = "https://agentbox.example.com"
	apA          = "arn:aws:elasticfilesystem:us-west-2:000000000000:access-point/fsap-00000000000000aaa"
	apB          = "arn:aws:elasticfilesystem:us-west-2:000000000000:access-point/fsap-00000000000000bbb"
)

// wsBackend is the runtime fake with a workspace: it records what a box was
// handed and answers the mount, the replacement and the flush as told.
type wsBackend struct {
	shellBackend

	wmu sync.Mutex
	// mountCode, when set, is the code the box refuses the mount with;
	// leaveSession then says that the backend could not end the session.
	mountCode    string
	leaveSession bool
	mounts       []*Mount
	refreshes    []*Mount
	refreshErr   error
	flushes      []time.Duration
	// flush answers a flush; nil: flushed at once.
	flush func(n int, wait time.Duration) (FlushResult, error)
	// order is the sequence of flushes and stops.
	order []string
}

func (b *wsBackend) SupportsWorkspace(env *config.Environment) bool { return env.Workspace.Enabled }

func (b *wsBackend) Start(ctx context.Context, s Session) error {
	b.wmu.Lock()
	code, leave := b.mountCode, b.leaveSession

	if s.Workspace != nil {
		m := *s.Workspace
		b.mounts = append(b.mounts, &m)
	}
	b.wmu.Unlock()

	err := b.fakeBackend.Start(ctx, s)
	if err != nil || s.Workspace == nil || code == "" {
		return err
	}

	if leave {
		return &MountError{Code: code}
	}

	return &MountError{Code: code, Stopped: b.fakeBackend.Stop(ctx, s) == nil}
}

func (b *wsBackend) Stop(ctx context.Context, s Session) error {
	b.wmu.Lock()
	b.order = append(b.order, "stop")
	b.wmu.Unlock()

	return b.fakeBackend.Stop(ctx, s)
}

func (b *wsBackend) RefreshWorkspace(_ context.Context, s Session) error {
	b.wmu.Lock()
	defer b.wmu.Unlock()

	if b.refreshErr != nil {
		return b.refreshErr
	}

	m := *s.Workspace
	b.refreshes = append(b.refreshes, &m)

	return nil
}

func (b *wsBackend) FlushWorkspace(ctx context.Context, s Session, wait time.Duration) (FlushResult, error) {
	b.wmu.Lock()
	b.flushes = append(b.flushes, wait)
	b.order = append(b.order, "flush")
	n, fn := len(b.flushes), b.flush
	key := s.Workspace.RefreshKey
	b.wmu.Unlock()

	if key == "" || s.Workspace.Credentials.HasKeys() {
		return FlushResult{}, errors.New("a flush carries the refresh key and no credentials")
	}

	if fn != nil {
		return fn(n, wait)
	}

	return FlushResult{Outcome: FlushDone, Took: 1500 * time.Millisecond}, nil
}

func (b *wsBackend) sequence() string {
	b.wmu.Lock()
	defer b.wmu.Unlock()

	return strings.Join(b.order, ",")
}

func (b *wsBackend) flushCount() int {
	b.wmu.Lock()
	defer b.wmu.Unlock()

	return len(b.flushes)
}

// wsFixture is the fixture with an environment "mnt" that has a workspace,
// a real grant verifier and a signer of grants.
type wsFixture struct {
	*fixture

	ws     *wsBackend
	signer *wsgranttest.Signer
	logs   *lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.String()
}

func newWSFixture(t *testing.T, opts ...Option) *wsFixture {
	t.Helper()

	f := newFixture(t)
	w := &wsFixture{
		fixture: f,
		ws:      &wsBackend{shellBackend: shellBackend{f.rt}},
		signer:  wsgranttest.New(t, wsIssuer, wsAudience),
		logs:    &lockedBuffer{},
	}

	f.cfg.Environments = append(f.cfg.Environments, config.Environment{
		Name: "mnt", Backend: config.BackendRuntime, Version: "1",
		Runtime: config.RuntimeEnv{ARN: "arn:rt-mnt", Daemon: "boxd", DaemonPort: 8000, AllowedPorts: []int{8000}},
		Workspace: config.WorkspaceEnv{
			Enabled: true, Type: "efs", FileSystemID: wsFileSystem, Region: "us-west-2",
			MountRoleARN: "arn:aws:iam::" + wsAccount + ":role/mount", MountPath: "/workspace",
			GrantIssuers: []config.GrantIssuer{{Issuer: wsIssuer, JWKSURI: w.signer.URL, Audience: wsAudience}},
		},
	})

	err := f.cfg.Validate()
	// The fixture's configuration is not a whole one; only the workspace
	// must be valid.
	if err != nil && strings.Contains(err.Error(), "workspace") {
		t.Fatal(err)
	}

	f.aws.MountClock = f.clock.Now

	all := append([]Option{
		WithClock(f.clock.Now), WithPollInterval(5 * time.Millisecond),
		WithLogger(slog.New(slog.NewTextHandler(w.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		WithWorkspaceGrants(wsgrant.New(f.cfg, f.store, wsgrant.WithClock(f.clock.Now))),
	}, opts...)

	f.svc = NewService(f.cfg, f.store, f.authz, f.aws, f.auditor, map[string]Backend{
		config.BackendCodeInterpreter: f.be,
		config.BackendRuntime:         w.ws,
	}, all...)
	f.svc.after = func(time.Duration) <-chan time.Time {
		c := make(chan time.Time, 1)
		c <- time.Time{}

		return c
	}

	t.Cleanup(func() { _ = f.svc.Close(context.Background()) })

	return w
}

func tokenOf(owner string) string { return "access-token-of-" + owner }

// wctx is the context of owner's request, whose principal carries the hash
// of the access token as token verification sets it.
func (w *wsFixture) wctx(owner string) context.Context {
	p := w.principal(owner)
	p.TokenHash = wsgranttest.TokenHash(tokenOf(owner))

	return core.WithPrincipal(context.Background(), p)
}

func (w *wsFixture) grant(t *testing.T, owner, ap string) string {
	t.Helper()

	return w.signer.Sign(t, w.signer.Claims(tokenOf(owner), wsFileSystem, ap, w.clock.Now()))
}

func (w *wsFixture) create(t *testing.T, owner, name, ap string) *Box {
	t.Helper()

	b, err := w.svc.Create(w.wctx(owner), CreateRequest{
		Environment: "mnt", Name: name, WorkspaceGrant: w.grant(t, owner, ap),
	})
	if err != nil {
		t.Fatalf("Create with a grant: %v", err)
	}

	return b
}

// settle waits for the background steps of the service.
func (w *wsFixture) settle() { w.svc.background.Wait() }

func wantWord(t *testing.T, err error, code core.Code, word string) {
	t.Helper()

	if err == nil {
		t.Fatalf("no error, want %s", word)
	}

	e := core.AsError(err)
	if e.Code != code || !strings.HasPrefix(e.Message, word+": ") {
		t.Fatalf("error = code %d %q, want code %d %s", e.Code, e.Message, code, word)
	}

	// The codes a trusted caller does not read as a refusal of the grant.
	switch e.Code {
	case core.CodeUnauthenticated, core.CodeConflict, core.CodeQuota, core.CodeNotFound:
		t.Fatalf("a refusal of the grant must not use code %d", e.Code)
	case core.CodeInternal, core.CodeInvalid, core.CodeForbidden, core.CodeUnavailable, core.CodeUnsupported,
		core.CodeNotImplemented:
	}
}

func wantMounted(t *testing.T, b *Box) {
	t.Helper()

	if b.Workspace == nil || b.Workspace.MountPath != "/workspace" || b.Workspace.Type != "efs" ||
		b.Workspace.Mode != "rw" {
		t.Fatalf("workspace = %+v, want /workspace mounted", b.Workspace)
	}
}

// TestCreateMounted: a creation with a valid grant makes a box that mounted
// the access point of the grant, and says so on CreateBox, GetBox and
// ListBoxes.
func TestCreateMounted(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	b := w.create(t, "a", "", apA)
	wantMounted(t, b)

	if len(w.ws.mounts) != 1 {
		t.Fatalf("%d mounts handed to the box", len(w.ws.mounts))
	}

	m := w.ws.mounts[0]
	if m.Type != "efs" || m.FileSystemID != wsFileSystem || m.AccessPointID != "fsap-00000000000000aaa" ||
		m.Region != "us-west-2" || len(m.RefreshKey) < 32 || !m.Credentials.HasKeys() {
		t.Fatalf("mount = %+v", m)
	}

	// The credentials were asked for that access point and no other.
	got := w.aws.Mounts[0]
	want := core.WorkspaceMount{
		RoleARN:        "arn:aws:iam::" + wsAccount + ":role/mount",
		FileSystemARN:  "arn:aws:elasticfilesystem:us-west-2:" + wsAccount + ":file-system/" + wsFileSystem,
		AccessPointARN: apA,
		Duration:       time.Hour,
	}

	if got != want {
		t.Fatalf("credentials asked for %+v, want %+v", got, want)
	}

	one, err := w.svc.Get(w.wctx("a"), b.ID)
	if err != nil {
		t.Fatal(err)
	}

	wantMounted(t, one)

	list, err := w.svc.List(w.wctx("a"))
	if err != nil || len(list) != 1 {
		t.Fatalf("List: %v, %v", list, err)
	}

	wantMounted(t, list[0])

	// A box without a grant in the same environment is what it always was.
	plain := mustCreate(t, w.fixture, "a", CreateRequest{Environment: "mnt"})
	if plain.Workspace != nil || len(w.ws.mounts) != 1 {
		t.Fatalf("a box without a grant: workspace = %+v", plain.Workspace)
	}

	// The box is ended by agentbox before the runtime's own limits: idle
	// below 15 minutes, lifetime below 8 hours less the flush.
	rec := w.record(t, "a", b.ID)
	if rec.IdleTimeout > 13*time.Minute || rec.ExpiresAt.Sub(rec.CreatedAt) > 8*time.Hour-4*time.Minute {
		t.Fatalf("idle = %s, lifetime = %s", rec.IdleTimeout, rec.ExpiresAt.Sub(rec.CreatedAt))
	}

	// The proto carries it.
	if p := boxToProto(one); p.GetWorkspace().GetMountPath() != "/workspace" {
		t.Fatalf("proto workspace = %v", p.GetWorkspace())
	}

	if p := boxToProto(plain); p.GetWorkspace() != nil {
		t.Fatalf("proto workspace of a plain box = %v", p.GetWorkspace())
	}
}

// TestGrantRefused: a creation with a grant that does not verify creates
// nothing and is answered with the contract's word.
func TestGrantRefused(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	ctx := w.wctx("a")

	create := func(ctx context.Context, env, grant string) error {
		_, err := w.svc.Create(ctx, CreateRequest{Environment: env, Name: "n", WorkspaceGrant: grant})

		return err
	}

	// The environment has no workspace: nothing of the grant is looked at.
	wantWord(t, create(ctx, "tools", w.grant(t, "a", apA)), core.CodeUnsupported, core.WorkspaceNotEnabled)
	wantWord(t, create(ctx, "code", "not.a.grant"), core.CodeUnsupported, core.WorkspaceNotEnabled)

	// Bound to the bearer: owner b's request with a grant issued for a's token.
	wantWord(t, create(w.wctx("b"), "mnt", w.grant(t, "a", apA)), core.CodeForbidden, core.WorkspaceGrantBinding)

	wantWord(t, create(ctx, "mnt", "not.a.grant"), core.CodeInvalid, core.WorkspaceGrantInvalid)

	c := w.signer.Claims(tokenOf("a"), "fs-0fedcba9876543210", apA, w.clock.Now())
	wantWord(t, create(ctx, "mnt", w.signer.Sign(t, c)), core.CodeForbidden, core.WorkspaceGrantScope)

	c = w.signer.Claims(tokenOf("a"), wsFileSystem, apA, w.clock.Now().Add(-10*time.Minute))
	wantWord(t, create(ctx, "mnt", w.signer.Sign(t, c)), core.CodeForbidden, core.WorkspaceGrantExpired)

	c = w.signer.Claims(tokenOf("a"), wsFileSystem, apA, w.clock.Now())
	c["aud"] = "https://another.example.com"
	wantWord(t, create(ctx, "mnt", w.signer.Sign(t, c)), core.CodeForbidden, core.WorkspaceGrantAudience)

	w.signer.Fail(502)
	w.clock.Add(2 * time.Hour)
	wantWord(t, create(ctx, "mnt", w.grant(t, "a", apA)), core.CodeUnavailable, core.WorkspaceGrantKeys)

	if starts, _, _ := w.rt.counts(); starts != 0 || w.held() != 0 || w.aws.MountCalls() != 0 {
		t.Fatalf("a refused grant left something: starts = %d, held = %d, credentials = %d",
			starts, w.held(), w.aws.MountCalls())
	}

	// An unauthenticated request is refused before the grant is looked at.
	_, err := w.svc.Create(context.Background(), CreateRequest{Environment: "mnt", WorkspaceGrant: "x.y.z"})
	wantCode(t, err, core.CodeUnauthenticated)

	// So is one that policy does not let create a box there.
	w.authz.Deny = map[core.Action]bool{core.ActionBoxCreate: true}
	_, err = w.svc.Create(ctx, CreateRequest{Environment: "mnt", WorkspaceGrant: w.grant(t, "a", apA)})
	wantCode(t, err, core.CodeForbidden)

	if strings.Contains(core.AsError(err).Message, "workspace_") {
		t.Fatalf("a policy denial reads like a refusal of the grant: %v", err)
	}
}

// TestGrantReplayed: one grant, one box.
func TestGrantReplayed(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	grant := w.grant(t, "a", apA)

	_, err := w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", WorkspaceGrant: grant})
	if err != nil {
		t.Fatal(err)
	}

	_, err = w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", WorkspaceGrant: grant})
	wantWord(t, err, core.CodeForbidden, core.WorkspaceGrantReplayed)

	_, err = w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", Name: "other", WorkspaceGrant: grant})
	wantWord(t, err, core.CodeForbidden, core.WorkspaceGrantReplayed)

	if starts, _, _ := w.rt.counts(); starts != 1 || w.held() != 1 {
		t.Fatalf("starts = %d, held = %d, want one box", starts, w.held())
	}
}

// TestNameRetry: a repeated named creation returns the box with the
// workspace it really has. A grant for another access point, or for a box
// that has none, is refused and never dropped.
func TestNameRetry(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	first := w.create(t, "a", "conv", apA)

	// The same grant again (a retry of the same request): the box, mounted.
	// The grant was not used up by the retry, and not by the first call
	// twice.
	again := w.create(t, "a", "conv", apA)
	if again.ID != first.ID {
		t.Fatalf("retry returned %s, want %s", again.ID, first.ID)
	}

	wantMounted(t, again)

	// Without a grant: the same box, and it says what it is.
	plain, err := w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", Name: "conv"})
	if err != nil || plain.ID != first.ID {
		t.Fatalf("retry without a grant: %v, %v", plain, err)
	}

	wantMounted(t, plain)

	// Another access point under the same name.
	_, err = w.svc.Create(w.wctx("a"), CreateRequest{
		Environment: "mnt", Name: "conv", WorkspaceGrant: w.grant(t, "a", apB),
	})
	wantWord(t, err, core.CodeUnsupported, core.WorkspaceGrantMismatch)

	// A grant for a name whose box has no workspace.
	bare := mustCreate(t, w.fixture, "a", CreateRequest{Environment: "mnt", Name: "bare"})
	_, err = w.svc.Create(w.wctx("a"), CreateRequest{
		Environment: "mnt", Name: "bare", WorkspaceGrant: w.grant(t, "a", apA),
	})
	wantWord(t, err, core.CodeUnsupported, core.WorkspaceGrantMismatch)

	if got, gerr := w.svc.Get(w.wctx("a"), bare.ID); gerr != nil || got.Workspace != nil {
		t.Fatalf("the bare box: %+v, %v", got, gerr)
	}

	if starts, _, _ := w.rt.counts(); starts != 2 || len(w.ws.mounts) != 1 {
		t.Fatalf("starts = %d, mounts = %d: a retry created or mounted something", starts, len(w.ws.mounts))
	}

	// A grant that met an existing box is still good for one new box: the
	// caller's retry under another name after a conflict.
	grant := w.grant(t, "a", apA)
	if _, err = w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", Name: "conv", WorkspaceGrant: grant}); err != nil {
		t.Fatal(err)
	}

	fresh, err := w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", Name: "conv-2", WorkspaceGrant: grant})
	if err != nil {
		t.Fatalf("the grant after it met an existing box: %v", err)
	}

	wantMounted(t, fresh)
}

// TestMountFailed: a box that was asked to mount and did not is not
// created: its session is ended, its name and its slot are free.
func TestMountFailed(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	w.ws.mountCode = "workspace_access_denied"

	_, err := w.svc.Create(w.wctx("a"), CreateRequest{
		Environment: "mnt", Name: "conv", WorkspaceGrant: w.grant(t, "a", apA),
	})
	wantWord(t, err, core.CodeUnavailable, core.WorkspaceMountFailed)

	if !strings.Contains(err.Error(), "workspace_access_denied") {
		t.Fatalf("the answer does not carry the box's word: %v", err)
	}

	if w.held() != 0 || w.rt.live() != 0 {
		t.Fatalf("held = %d, live sessions = %d: something was left behind", w.held(), w.rt.live())
	}

	list, _ := w.svc.List(w.wctx("a"))
	if len(list) != 0 {
		t.Fatalf("a box that did not mount is listed: %+v", list[0])
	}

	// The name is free at once: the caller creates the box without the
	// workspace under it.
	plain, err := w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", Name: "conv"})
	if err != nil || plain.Workspace != nil {
		t.Fatalf("the same name without a grant: %+v, %v", plain, err)
	}

	// The session could not be ended by the backend: the record goes the
	// way of every stop and is never shown as a box.
	w.ws.leaveSession = true
	w.rt.stopErr = errors.New("stop failed")

	_, err = w.svc.Create(w.wctx("a"), CreateRequest{
		Environment: "mnt", Name: "conv-2", WorkspaceGrant: w.grant(t, "a", apA),
	})
	wantWord(t, err, core.CodeUnavailable, core.WorkspaceMountFailed)

	w.rt.stopErr = nil
	w.clock.Add(2 * time.Minute)
	sweep(t, NewReaper(w.svc))
	w.settle()

	if w.rt.live() != 1 || w.held() != 1 {
		t.Fatalf("live sessions = %d, held = %d: want only the plain box", w.rt.live(), w.held())
	}

	// No credentials: nothing is sent to AgentCore at all.
	w.ws.mountCode = ""
	w.aws.MountErr = core.Unavailable("AWS credentials are unavailable", time.Second, nil)

	starts, _, _ := w.rt.counts()

	_, err = w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", WorkspaceGrant: w.grant(t, "a", apA)})
	wantWord(t, err, core.CodeUnavailable, core.WorkspaceMountFailed)

	if after, _, _ := w.rt.counts(); after != starts || w.held() != 1 {
		t.Fatalf("starts %d -> %d, held = %d", starts, after, w.held())
	}
}

// TestRefresh: the credentials of a mounted box are replaced when half
// their life has passed, for as long as the box runs, by the reaper.
func TestRefresh(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	r := NewReaper(w.svc)
	b := w.create(t, "a", "", apA)
	keep := func() { _ = w.store.Touch(context.Background(), "owner-a", core.RecordBox, b.ID, w.clock.Now()) }

	rec := w.record(t, "a", b.ID)
	if got := rec.WakeAt.Sub(w.clock.Now()); got != 30*time.Minute {
		t.Fatalf("first replacement in %s, want half of one hour", got)
	}

	// Not before.
	for range 5 {
		w.clock.Add(5 * time.Minute)
		keep()
		sweep(t, r)
	}

	if len(w.ws.refreshes) != 0 {
		t.Fatal("replaced before half the life had passed")
	}

	w.clock.Add(6 * time.Minute)
	keep()
	sweep(t, r)
	// A second sweep, or a second replica's, does nothing more.
	sweep(t, r)
	sweep(t, NewReaper(w.svc))

	if len(w.ws.refreshes) != 1 || w.aws.MountCalls() != 2 {
		t.Fatalf("%d replacements, %d credentials", len(w.ws.refreshes), w.aws.MountCalls())
	}

	// The same box, the same access point, its own key, new credentials.
	first, m := w.ws.mounts[0], w.ws.refreshes[0]
	if m.AccessPointID != first.AccessPointID || m.RefreshKey != first.RefreshKey ||
		m.Credentials.SessionToken == first.Credentials.SessionToken {
		t.Fatalf("replacement = %+v", m)
	}

	if w.aws.Mounts[1].AccessPointARN != apA {
		t.Fatalf("credentials asked for %s", w.aws.Mounts[1].AccessPointARN)
	}

	// Again and again, for the life of the box.
	for range 20 {
		w.clock.Add(10 * time.Minute)
		keep()
		sweep(t, r)
	}

	if n := len(w.ws.refreshes); n < 6 || n > 8 {
		t.Fatalf("%d replacements in 3 h 20 min, want one every half hour", n)
	}

	// Never while the box holds credentials that have expired.
	rec = w.record(t, "a", b.ID)
	if exp, _ := time.Parse(time.RFC3339, rec.Meta[metaWSExpires]); !exp.After(w.clock.Now()) {
		t.Fatalf("the credentials of a running box expired at %s", exp)
	}

	// Stopped: no more.
	if _, err := w.svc.Stop(w.wctx("a"), b.ID); err != nil {
		t.Fatal(err)
	}

	w.settle()

	n := len(w.ws.refreshes)

	for range 6 {
		w.clock.Add(10 * time.Minute)
		sweep(t, r)
	}

	if len(w.ws.refreshes) != n {
		t.Fatal("credentials replaced after the box ended")
	}
}

// TestRefreshFails: a replacement that fails is tried again, less and less
// often, and each failure is reported without anything of the credentials.
func TestRefreshFails(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	r := NewReaper(w.svc)
	b := w.create(t, "a", "", apA)
	keep := func() { _ = w.store.Touch(context.Background(), "owner-a", core.RecordBox, b.ID, w.clock.Now()) }

	w.ws.refreshErr = &MountError{Code: "workspace_mount_failed"}
	w.clock.Add(31 * time.Minute)
	keep()
	sweep(t, r)

	rec := w.record(t, "a", b.ID)
	if rec.Meta[metaWSFailures] != "1" || rec.WakeAt.Sub(w.clock.Now()) != time.Minute || rec.State != core.StateReady {
		t.Fatalf("after one failure: failures = %s, next in %s, state = %s",
			rec.Meta[metaWSFailures], rec.WakeAt.Sub(w.clock.Now()), rec.State)
	}

	// Not a storm: one attempt per wait, however often the reaper looks.
	calls := w.aws.MountCalls()

	for range 5 {
		sweep(t, r)
	}

	if w.aws.MountCalls() != calls {
		t.Fatal("retried before the wait was over")
	}

	for range 40 {
		w.clock.Add(time.Minute)
		keep()
		sweep(t, r)
	}

	rec = w.record(t, "a", b.ID)
	if n := w.aws.MountCalls() - calls; n < 4 || n > 9 {
		t.Fatalf("%d attempts in 40 minutes of failures", n)
	}

	logs := w.logs.String()
	if !strings.Contains(logs, "workspace credentials not replaced") || !strings.Contains(logs, "box_id="+b.ID) ||
		!strings.Contains(logs, "class=workspace_mount_failed") ||
		!strings.Contains(logs, "workspace credentials have expired and cannot be replaced") {
		t.Fatalf("failures are not reported:\n%s", logs)
	}

	// It works again: the count starts over.
	w.ws.refreshErr = nil
	w.clock.Add(11 * time.Minute)
	keep()
	sweep(t, r)

	rec = w.record(t, "a", b.ID)
	if rec.Meta[metaWSFailures] != "" || len(w.ws.refreshes) != 1 {
		t.Fatalf("after it worked again: failures = %q, replacements = %d", rec.Meta[metaWSFailures], len(w.ws.refreshes))
	}

	// The session that was mounted has ended by itself: the box is ended.
	w.ws.refreshErr = ErrWorkspaceGone
	w.ws.flush = func(int, time.Duration) (FlushResult, error) { return FlushResult{Outcome: FlushGone}, nil }
	w.clock.Add(31 * time.Minute)
	keep()
	sweep(t, r)
	w.settle()

	if rec = w.record(t, "a", b.ID); rec.State != core.StateStopped || w.held() != 0 {
		t.Fatalf("state = %s, held = %d", rec.State, w.held())
	}
}

// TestStopFlushes: stopping a mounted box answers at once with the box
// stopping; the flush and the stop follow in the background, in that order.
func TestStopFlushes(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	b := w.create(t, "a", "conv", apA)

	release := make(chan struct{})
	w.ws.flush = func(int, time.Duration) (FlushResult, error) {
		<-release

		return FlushResult{Outcome: FlushDone, Took: 3 * time.Second}, nil
	}

	got, err := w.svc.Stop(w.wctx("a"), b.ID)
	if err != nil {
		t.Fatal(err)
	}

	if got.State != core.StateStopping || got.Workspace != nil {
		t.Fatalf("Stop answered state %s, workspace %+v; want stopping at once", got.State, got.Workspace)
	}

	// While it is flushing: no work, no new box under its name, the slot
	// still held, the session still there.
	err = w.svc.ExecuteCommand(w.wctx("a"), b.ID, CommandRequest{Command: "true"}, discard)
	wantCode(t, err, core.CodeUnsupported)

	err = w.svc.WriteFiles(w.wctx("a"), b.ID, []File{{Path: "a", Text: "b"}})
	wantCode(t, err, core.CodeUnsupported)

	_, err = w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", Name: "conv"})
	wantCode(t, err, core.CodeConflict)

	_, err = w.svc.Create(w.wctx("a"), CreateRequest{
		Environment: "mnt", Name: "conv", WorkspaceGrant: w.grant(t, "a", apA),
	})
	wantCode(t, err, core.CodeConflict)

	if w.held() != 1 || w.rt.live() != 1 {
		t.Fatalf("held = %d, live = %d while flushing", w.held(), w.rt.live())
	}

	// A stopping box is not listed as mounted, and is not usable.
	list, _ := w.svc.List(w.wctx("a"))
	for _, l := range list {
		if l.ID == b.ID && (l.State != core.StateStopping || l.Workspace != nil) {
			t.Fatalf("listed as %s with workspace %+v", l.State, l.Workspace)
		}
	}

	// A second stop, and the reaper of this or another replica, start
	// nothing new.
	again, err := w.svc.Stop(w.wctx("a"), b.ID)
	if err != nil || again.State != core.StateStopping {
		t.Fatalf("second stop: %+v, %v", again, err)
	}

	sweep(t, NewReaper(w.svc))

	close(release)
	w.settle()

	if seq := w.ws.sequence(); seq != "flush,stop" {
		t.Fatalf("order = %q, want one flush and then one stop", seq)
	}

	rec := w.record(t, "a", b.ID)
	if rec.State != core.StateStopped || rec.Meta[metaWSFlush] != FlushDone || rec.Meta[metaWSKey] != "" ||
		w.held() != 0 || w.rt.live() != 0 {
		t.Fatalf("state = %s, flush = %q, held = %d, live = %d", rec.State, rec.Meta[metaWSFlush], w.held(), w.rt.live())
	}

	// Stopping a stopped box succeeds and does nothing.
	done, err := w.svc.Stop(w.wctx("a"), b.ID)
	if err != nil || done.State != core.StateStopped || w.ws.sequence() != "flush,stop" {
		t.Fatalf("stop of a stopped box: %+v, %v, %s", done, err, w.ws.sequence())
	}

	var audited bool

	for _, ev := range w.auditor.All() {
		audited = audited || (ev.Background && ev.Action == core.ActionBoxStop && ev.Reason == "workspace_flush: flushed")
	}

	if !audited {
		t.Fatal("the flush is not in the audit trail")
	}
}

// TestUnmountedStopUnchanged: a box without a workspace is stopped as it
// always was: at once, in the call, without a flush.
func TestUnmountedStopUnchanged(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	b := mustCreate(t, w.fixture, "a", CreateRequest{Environment: "mnt"})

	got, err := w.svc.Stop(w.wctx("a"), b.ID)
	if err != nil || got.State != core.StateStopped {
		t.Fatalf("Stop: %+v, %v", got, err)
	}

	if w.ws.sequence() != "stop" || w.held() != 0 {
		t.Fatalf("order = %q, held = %d", w.ws.sequence(), w.held())
	}

	// A box stopped while it was being created has run nothing: no flush.
	w.rt.afterStart = func(int) error { return core.Unavailable("lost", time.Second, nil) }

	_, err = w.svc.Create(w.wctx("a"), CreateRequest{
		Environment: "mnt", Name: "half", WorkspaceGrant: w.grant(t, "a", apA),
	})
	wantCode(t, err, core.CodeUnavailable)

	list, _ := w.svc.List(w.wctx("a"))
	if len(list) != 1 || list[0].Workspace != nil {
		t.Fatalf("a box that is being created: %+v", list)
	}

	if _, err = w.svc.Stop(w.wctx("a"), list[0].ID); err != nil {
		t.Fatal(err)
	}

	w.settle()

	if w.ws.flushCount() != 0 || w.held() != 0 {
		t.Fatalf("flushes = %d, held = %d", w.ws.flushCount(), w.held())
	}
}

// TestFlushTimeout: when the wait for the flush ends first, the session is
// stopped anyway and the record, the log and the audit trail say so.
func TestFlushTimeout(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	b := w.create(t, "a", "", apA)

	w.ws.flush = func(_ int, wait time.Duration) (FlushResult, error) {
		// The box gives up after the wait it was given.
		w.clock.Add(wait)

		return FlushResult{Outcome: FlushTimeout}, nil
	}

	if _, err := w.svc.Stop(w.wctx("a"), b.ID); err != nil {
		t.Fatal(err)
	}

	w.settle()

	if w.ws.flushes[0] != 120*time.Second {
		t.Fatalf("the box was given %s, want the default 120 s", w.ws.flushes[0])
	}

	rec := w.record(t, "a", b.ID)
	if rec.State != core.StateStopped || rec.Meta[metaWSFlush] != core.WorkspaceFlushTimeout ||
		w.ws.sequence() != "flush,stop" || w.rt.live() != 0 {
		t.Fatalf("state = %s, flush = %q, order = %s", rec.State, rec.Meta[metaWSFlush], w.ws.sequence())
	}

	if !strings.Contains(w.logs.String(), "outcome=workspace_flush_timeout") {
		t.Fatalf("the timeout is not logged:\n%s", w.logs.String())
	}

	var audited bool

	for _, ev := range w.auditor.All() {
		audited = audited || ev.Reason == "workspace_flush: "+core.WorkspaceFlushTimeout
	}

	if !audited {
		t.Fatal("the timeout is not in the audit trail")
	}

	// A flush whose result never arrives: asked again until the wait is
	// over, then stopped anyway. The wait is one wait, not one per attempt.
	b = w.create(t, "a", "", apA)
	w.ws.flush = func(int, time.Duration) (FlushResult, error) {
		w.clock.Add(50 * time.Second)

		return FlushResult{}, core.Unavailable("no answer", time.Second, nil)
	}

	before := w.ws.flushCount()

	if _, err := w.svc.Stop(w.wctx("a"), b.ID); err != nil {
		t.Fatal(err)
	}

	w.settle()

	rec = w.record(t, "a", b.ID)
	if n := w.ws.flushCount() - before; n != 3 || rec.State != core.StateStopped ||
		rec.Meta[metaWSFlush] != core.WorkspaceFlushTimeout {
		t.Fatalf("%d attempts, state = %s, flush = %q", n, rec.State, rec.Meta[metaWSFlush])
	}

	// The ceiling: whatever is configured, a box is never given more than
	// five minutes.
	w.cfg.Environments[len(w.cfg.Environments)-1].Workspace.FlushTimeout = config.Duration(10 * time.Minute)
	if err := w.cfg.Validate(); err == nil || !strings.Contains(err.Error(), "flush_timeout") {
		t.Fatalf("a flush wait of 10 minutes was accepted: %v", err)
	}
}

// TestFlushSurvivesRestart: a replica that goes away during the flush
// leaves the record stopping; another replica's reaper takes the step up,
// asks the box again, and there is one stop.
func TestFlushSurvivesRestart(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	b := w.create(t, "a", "", apA)

	started := make(chan struct{})
	w.ws.flush = func(n int, _ time.Duration) (FlushResult, error) {
		if n == 1 {
			close(started)
			// The first replica is asked and never learns the answer.
			<-w.svc.bg.Done()

			return FlushResult{}, context.Canceled
		}

		// The box answers the second request with the result of the flush
		// that was running.
		return FlushResult{Outcome: FlushDone, Took: 42 * time.Second}, nil
	}

	if _, err := w.svc.Stop(w.wctx("a"), b.ID); err != nil {
		t.Fatal(err)
	}

	<-started

	// The other replica: same store, same backends.
	other := NewService(w.cfg, w.store, w.authz, w.aws, w.auditor, map[string]Backend{
		config.BackendCodeInterpreter: w.be,
		config.BackendRuntime:         w.ws,
	}, WithClock(w.clock.Now),
		WithLogger(slog.New(slog.NewTextHandler(w.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		WithWorkspaceGrants(wsgrant.New(w.cfg, w.store)))
	t.Cleanup(func() { _ = other.Close(context.Background()) })

	// While the first replica works, the other one leaves the box alone.
	reaper := NewReaper(other)
	sweep(t, reaper)
	other.background.Wait()

	if w.ws.flushCount() != 1 || w.record(t, "a", b.ID).State != core.StateStopping {
		t.Fatalf("flushes = %d: the other replica did not wait", w.ws.flushCount())
	}

	// The first replica shuts down in the middle of the flush.
	if err := w.svc.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	rec := w.record(t, "a", b.ID)
	if rec.State != core.StateStopping || rec.Meta[metaWSFlush] != "" || !rec.QuotaHeld || w.rt.live() != 1 {
		t.Fatalf("after the shutdown: state = %s, flush = %q, live = %d", rec.State, rec.Meta[metaWSFlush], w.rt.live())
	}

	sweep(t, reaper)
	other.background.Wait()

	rec = w.record(t, "a", b.ID)
	if rec.State != core.StateStopped || rec.Meta[metaWSFlush] != FlushDone || w.ws.sequence() != "flush,flush,stop" ||
		w.held() != 0 {
		t.Fatalf("state = %s, flush = %q, order = %s, held = %d\n%s",
			rec.State, rec.Meta[metaWSFlush], w.ws.sequence(), w.held(), w.logs.String())
	}

	// A replica that died without a word: its lease runs out.
	b = w.create(t, "a", "", apA)
	got, err := w.store.AcquireLease(context.Background(), finishLeaseKey(b.ID), "a-dead-replica", finishLeaseTTL)
	if err != nil || !got {
		t.Fatal(err)
	}

	if _, err = other.Stop(w.wctx("a"), b.ID); err != nil {
		t.Fatal(err)
	}

	other.background.Wait()

	if w.record(t, "a", b.ID).State != core.StateStopping {
		t.Fatal("stopped under another replica's lease")
	}

	w.clock.Add(finishLeaseTTL + time.Second)
	sweep(t, reaper)
	other.background.Wait()

	if rec = w.record(t, "a", b.ID); rec.State != core.StateStopped || rec.Meta[metaWSFlush] != FlushDone {
		t.Fatalf("after the lease ran out: state = %s, flush = %q", rec.State, rec.Meta[metaWSFlush])
	}
}

// TestIdleAndExpiryFlush: the reaper ends a mounted box that is idle or
// past its lifetime the same way: flushed first.
func TestIdleAndExpiryFlush(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	r := NewReaper(w.svc)
	idle := w.create(t, "a", "", apA)

	// The idle limit of a mounted box is below the runtime's own 15
	// minutes, whatever was asked for.
	long, err := w.svc.Create(w.wctx("b"), CreateRequest{
		Environment: "mnt", IdleTimeout: 2 * time.Hour, WorkspaceGrant: w.grant(t, "b", apB),
	})
	if err != nil || long.IdleTimeout != 13*time.Minute {
		t.Fatalf("idle timeout = %s, %v; want 13 minutes", long.IdleTimeout, err)
	}

	w.clock.Add(13*time.Minute + time.Second)
	_ = w.store.Touch(context.Background(), "owner-b", core.RecordBox, long.ID, w.clock.Now())
	sweep(t, r)
	w.settle()

	rec := w.record(t, "a", idle.ID)
	if rec.State != core.StateStopped || rec.Meta[metaWSFlush] != FlushDone || rec.Meta[metaStopReason] != "idle" ||
		w.ws.sequence() != "flush,stop" {
		t.Fatalf("idle box: state = %s, flush = %q, reason = %q, order = %s",
			rec.State, rec.Meta[metaWSFlush], rec.Meta[metaStopReason], w.ws.sequence())
	}

	// The lifetime: ended, flushed, before the runtime's 8 hours.
	rec = w.record(t, "b", long.ID)
	end := rec.ExpiresAt

	if left := rec.CreatedAt.Add(8 * time.Hour).Sub(end); left < 4*time.Minute {
		t.Fatalf("the box expires %s before the runtime's limit, want room for the flush", left)
	}

	for w.clock.Now().Before(end) {
		w.clock.Add(10 * time.Minute)
		_ = w.store.Touch(context.Background(), "owner-b", core.RecordBox, long.ID, w.clock.Now())
		sweep(t, r)
	}

	w.settle()

	rec = w.record(t, "b", long.ID)
	if rec.State != core.StateStopped || rec.Meta[metaWSFlush] != FlushDone || rec.Meta[metaStopReason] != "expired" {
		t.Fatalf("expired box: state = %s, flush = %q, reason = %q", rec.State, rec.Meta[metaWSFlush], rec.Meta[metaStopReason])
	}

	// An operation that finds the box over ends it the same way.
	b := w.create(t, "a", "", apA)
	w.clock.Add(14 * time.Minute)

	err = w.svc.ExecuteCommand(w.wctx("a"), b.ID, CommandRequest{Command: "true"}, discard)
	wantCode(t, err, core.CodeUnsupported)
	w.settle()

	if rec = w.record(t, "a", b.ID); rec.State != core.StateStopped || rec.Meta[metaWSFlush] != FlushDone {
		t.Fatalf("box found idle by a call: state = %s, flush = %q", rec.State, rec.Meta[metaWSFlush])
	}

	// SetIdleTimeout cannot push a mounted box past the runtime's limit.
	b = w.create(t, "a", "", apA)

	got, err := w.svc.SetIdleTimeout(w.wctx("a"), b.ID, 4*time.Hour)
	if err != nil || got.IdleTimeout != 13*time.Minute {
		t.Fatalf("SetIdleTimeout: %s, %v", got.IdleTimeout, err)
	}
}

// TestNoSecrets: nothing a mounted box's life writes — logs, audit records,
// errors, the public view — holds the grant, the credentials or the refresh
// key.
func TestNoSecrets(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	r := NewReaper(w.svc)

	var said []string

	grants := []string{w.grant(t, "a", apA), w.grant(t, "a", apA), w.grant(t, "a", apB)}

	b, err := w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", Name: "n", WorkspaceGrant: grants[0]})
	if err != nil {
		t.Fatal(err)
	}

	// Every kind of refusal and failure.
	w.ws.mountCode = "workspace_access_denied"
	_, err = w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", WorkspaceGrant: grants[1]})
	said = append(said, err.Error())
	_, err = w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", WorkspaceGrant: grants[1]})
	said = append(said, err.Error())
	_, err = w.svc.Create(w.wctx("a"), CreateRequest{Environment: "mnt", Name: "n", WorkspaceGrant: grants[2]})
	said = append(said, err.Error())
	_, err = w.svc.Create(w.wctx("b"), CreateRequest{Environment: "mnt", WorkspaceGrant: grants[2]})
	said = append(said, err.Error())
	w.ws.mountCode = ""

	w.ws.refreshErr = &MountError{Code: "workspace_refused"}
	w.clock.Add(31 * time.Minute)
	_ = w.store.Touch(context.Background(), "owner-a", core.RecordBox, b.ID, w.clock.Now())
	sweep(t, r)

	w.ws.refreshErr = nil
	w.clock.Add(2 * time.Minute)
	_ = w.store.Touch(context.Background(), "owner-a", core.RecordBox, b.ID, w.clock.Now())
	sweep(t, r)

	w.ws.flush = func(n int, _ time.Duration) (FlushResult, error) {
		if n == 1 {
			return FlushResult{}, core.Unavailable("no answer", time.Second, errors.New("cause"))
		}

		return FlushResult{Outcome: FlushFailed, Code: "workspace_flush_failed"}, nil
	}

	one, err := w.svc.Stop(w.wctx("a"), b.ID)
	if err != nil {
		t.Fatal(err)
	}

	w.settle()

	list, _ := w.svc.List(w.wctx("a"))
	said = append(said, fmt.Sprintf("%+v %+v %+v", one, list, boxToProto(one)), w.logs.String())

	for _, ev := range w.auditor.All() {
		said = append(said, fmt.Sprintf("%+v", ev))
	}

	if len(w.ws.mounts) < 2 || len(w.ws.refreshes) != 1 {
		t.Fatalf("mounts = %d, replacements = %d: the test did not exercise what it checks",
			len(w.ws.mounts), len(w.ws.refreshes))
	}

	secrets := append([]string{}, grants...)
	secrets = append(secrets, tokenOf("a"), wsgranttest.TokenHash(tokenOf("a")), "SECRETSECRET")

	for _, g := range grants {
		secrets = append(secrets, strings.Split(g, ".")...)
	}

	for _, m := range append(w.ws.mounts, w.ws.refreshes...) {
		secrets = append(secrets, m.RefreshKey, m.Credentials.AccessKeyID, m.Credentials.SecretAccessKey,
			m.Credentials.SessionToken)
	}

	text := strings.Join(said, "\n")

	for _, secret := range secrets {
		if len(secret) >= 12 && strings.Contains(text, secret) {
			t.Fatalf("a secret (%d characters, begins %q) appears in what was written:\n%s",
				len(secret), secret[:4], text)
		}
	}

	// What may be said is said: the access point id and the outcome.
	if !strings.Contains(text, "fsap-00000000000000aaa") || !strings.Contains(text, "workspace_flush: workspace_flush_failed") {
		t.Fatalf("the access point or the flush outcome is missing from the records:\n%s", text)
	}
}

// TestToolsTakeNoGrant: the MCP tools create boxes without a workspace. The
// creation tool has no argument for a grant and refuses one that is sent.
func TestToolsTakeNoGrant(t *testing.T) {
	t.Parallel()

	w := newWSFixture(t)
	ctx := w.wctx("a")

	var create *core.Tool

	p, _ := core.PrincipalFrom(ctx)
	tools := w.svc.Tools(ctx, p, core.Binding{})
	for i := range tools {
		if tools[i].Name == ToolCreate {
			create = &tools[i]
		}

		if strings.Contains(strings.ToLower(string(tools[i].InputSchema)), "grant") {
			t.Fatalf("tool %s has an argument for a grant: %s", tools[i].Name, tools[i].InputSchema)
		}
	}

	if create == nil {
		t.Fatal("no creation tool")
	}

	grant := w.grant(t, "a", apA)

	for _, arg := range []string{"workspace_grant", "workspaceGrant"} {
		_, err := create.Call(ctx, fmt.Appendf(nil, `{"environment":"mnt",%q:%q}`, arg, grant))
		wantCode(t, err, core.CodeInvalid)
	}

	res, err := create.Call(ctx, []byte(`{"environment":"mnt"}`))
	if err != nil {
		t.Fatal(err)
	}

	list, _ := w.svc.List(ctx)
	if len(list) != 1 || list[0].Workspace != nil || len(w.ws.mounts) != 0 {
		t.Fatalf("a box created by the tool: %+v (%s)", list, res.Text)
	}
}

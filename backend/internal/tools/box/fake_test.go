package box

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
)

const (
	keyToken   = "token"
	keySession = "session"
)

// fakeBackend is a Backend with the semantics the service relies on: a
// creation is idempotent by the token from Prepare, and a session can be
// looked up by that token when its id was never recorded.
type fakeBackend struct {
	mu       sync.Mutex
	caps     Capabilities
	sessions map[string]string // token -> session id
	stopped  map[string]bool   // session id -> stopped
	starts   int
	stops    int
	probes   int
	calls    int // executions and file operations

	// startHook runs inside Start, before the session is created. A
	// non-nil error is returned and no session is created.
	startHook func(n int) error
	// afterStart runs after the session was created. A non-nil error is
	// returned although the session exists: a lost response.
	afterStart func(n int) error
	probeErr   error
	opErr      error
	// stopErr fails every stop: the session keeps running.
	stopErr error
	// opHook runs inside an execution or a file operation.
	opHook func()
	// command, when set, answers ExecuteCommand instead of the fixed output.
	command func(req CommandRequest, emit func(Event))
	// commandCtx, when set, answers ExecuteCommand with the context of the call.
	commandCtx func(ctx context.Context, req CommandRequest, emit func(Event)) error
	// shell, when set, is the shell a shellBackend opens.
	shell func() ShellConn

	// vars are the environment variables of the last Start.
	vars map[string]string
	// daemon answers the requests of a daemon target; daemonOpts are the
	// options of the last one.
	daemon     http.RoundTripper
	daemonOpts DaemonOptions
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		caps:     Capabilities{ExecuteCode: true, ExecuteCommand: true, Files: true},
		sessions: map[string]string{},
		stopped:  map[string]bool{},
	}
}

func (f *fakeBackend) Capabilities(*config.Environment) Capabilities { return f.caps }

func (f *fakeBackend) Prepare(_ *config.Environment, rec *core.Record) {
	rec.Downstream[keyToken] = core.NewID()
}

func (f *fakeBackend) Start(_ context.Context, s Session) error {
	f.mu.Lock()
	f.starts++
	n := f.starts
	hook, after := f.startHook, f.afterStart
	f.mu.Unlock()

	if hook != nil {
		err := hook(n)
		if err != nil {
			return err
		}
	}

	f.mu.Lock()

	token := s.Record.Downstream[keyToken]
	f.vars = s.Vars

	id, ok := f.sessions[token]
	if !ok {
		id = "sess-" + core.NewID()
		f.sessions[token] = id
	}

	f.mu.Unlock()

	if after != nil {
		err := after(n)
		if err != nil {
			return err
		}
	}

	s.Record.Downstream[keySession] = id

	return nil
}

func (f *fakeBackend) lookup(s Session) string {
	if id := s.Record.Downstream[keySession]; id != "" {
		return id
	}

	id := f.sessions[s.Record.Downstream[keyToken]]
	if id != "" {
		s.Record.Downstream[keySession] = id
	}

	return id
}

func (f *fakeBackend) Stop(_ context.Context, s Session) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.stops++

	if f.stopErr != nil {
		return f.stopErr
	}

	if id := f.lookup(s); id != "" {
		f.stopped[id] = true
	}

	return nil
}

func (f *fakeBackend) Probe(_ context.Context, s Session) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.probes++

	if f.probeErr != nil {
		return false, f.probeErr
	}

	id := f.lookup(s)

	return id != "" && !f.stopped[id], nil
}

func (f *fakeBackend) op() error {
	f.mu.Lock()
	hook := f.opHook
	f.mu.Unlock()

	if hook != nil {
		hook()
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++

	return f.opErr
}

func (f *fakeBackend) ExecuteCode(_ context.Context, _ Session, req CodeRequest, emit func(Event)) error {
	err := f.op()
	if err != nil {
		return err
	}

	emit(Event{Stdout: "ran " + req.Language + "\n"})
	emit(Event{Exit: &Exit{}})

	return nil
}

func (f *fakeBackend) ExecuteCommand(ctx context.Context, _ Session, req CommandRequest, emit func(Event)) error {
	err := f.op()
	if err != nil {
		return err
	}

	f.mu.Lock()
	command, commandCtx := f.command, f.commandCtx
	f.mu.Unlock()

	if commandCtx != nil {
		return commandCtx(ctx, req, emit)
	}

	if command != nil {
		command(req, emit)

		return nil
	}

	emit(Event{Stdout: "$ " + req.Command + "\n"})
	emit(Event{Stderr: "warn\n"})
	emit(Event{Exit: &Exit{Code: 3}})

	return nil
}

func (f *fakeBackend) WriteFiles(context.Context, Session, []File) error { return f.op() }

func (f *fakeBackend) ReadFiles(_ context.Context, _ Session, paths []string) ([]File, error) {
	err := f.op()
	if err != nil {
		return nil, err
	}

	out := make([]File, 0, len(paths))
	for _, p := range paths {
		out = append(out, File{Path: p, Text: "content of " + p})
	}

	return out, nil
}

func (f *fakeBackend) ListFiles(context.Context, Session, string) ([]FileInfo, error) {
	err := f.op()
	if err != nil {
		return nil, err
	}

	return []FileInfo{{Path: "src", Directory: true}, {Path: "a.txt", Size: 3}}, nil
}

func (f *fakeBackend) RemoveFiles(context.Context, Session, []string) error { return f.op() }

// live returns the sessions that were created and not stopped.
func (f *fakeBackend) live() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	n := 0

	for _, id := range f.sessions {
		if !f.stopped[id] {
			n++
		}
	}

	return n
}

func (f *fakeBackend) counts() (starts, created, calls int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.starts, len(f.sessions), f.calls
}

// shellBackend adds the optional interfaces to fakeBackend.
type shellBackend struct {
	*fakeBackend
}

type fakeShell struct{ io.ReadWriter }

func (fakeShell) Resize(TermSize) error { return nil }
func (fakeShell) Close() error          { return nil }

func (b shellBackend) Shell(context.Context, Session, TermSize) (ShellConn, error) {
	b.mu.Lock()
	shell := b.shell
	b.mu.Unlock()

	if shell != nil {
		return shell(), nil
	}

	return fakeShell{}, nil
}

func (shellBackend) Port(_ context.Context, _ Session, port int) (*PortTarget, error) {
	if port == 0 {
		return nil, errors.New("no port")
	}

	return &PortTarget{BaseURL: "https://port.invalid", Transport: http.DefaultTransport}, nil
}

func (shellBackend) SupportsEnv(*config.Environment) bool { return true }

func (b shellBackend) Daemon(_ context.Context, _ Session, opts DaemonOptions) (*PortTarget, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.daemonOpts = opts

	return &PortTarget{BaseURL: "https://daemon.invalid", Transport: b.daemon}, nil
}

// clock is a settable time source shared by the service and the store.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.t = c.t.Add(d)
}

// hookStore lets a test fail one kind of write.
type hookStore struct {
	*coretest.Store

	mu         sync.Mutex
	failUpdate func(rec *core.Record) error
}

func (h *hookStore) Update(ctx context.Context, rec *core.Record) error {
	h.mu.Lock()
	hook := h.failUpdate
	h.mu.Unlock()

	if hook != nil {
		err := hook(rec)
		if err != nil {
			return err
		}
	}

	return h.Store.Update(ctx, rec)
}

func (h *hookStore) setFailUpdate(f func(rec *core.Record) error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.failUpdate = f
}

// fixture is a service on fakes.
type fixture struct {
	svc     *Service
	store   *hookStore
	be      *fakeBackend
	rt      *fakeBackend
	authz   *coretest.Authorizer
	aws     *coretest.AWS
	auditor *coretest.Auditor
	clock   *clock
	cfg     *config.Config
}

var boxActionScopes = map[core.Action]string{
	core.ActionBoxCreate: core.ScopeBoxUse,
	core.ActionBoxStop:   core.ScopeBoxUse,
	core.ActionBoxExec:   core.ScopeBoxUse,
	core.ActionBoxFiles:  core.ScopeBoxUse,
	core.ActionBoxShell:  core.ScopeBoxUse,
	core.ActionBoxPort:   core.ScopeBoxUse,
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	cl := &clock{t: time.Now()}
	mem := coretest.NewStore()
	mem.Now = cl.Now

	f := &fixture{
		store:   &hookStore{Store: mem},
		be:      newFakeBackend(),
		rt:      newFakeBackend(),
		authz:   &coretest.Authorizer{Scopes: boxActionScopes},
		aws:     &coretest.AWS{},
		auditor: &coretest.Auditor{},
		clock:   cl,
		cfg: &config.Config{
			Server: config.Server{PublicURL: "https://agentbox.example.com", SandboxDomain: "sandbox.example.net"},
			AWS:    config.AWS{Region: "us-west-2", DataPlaneRoleARN: "arn:data", MaintenanceRoleARN: "arn:maint"},
			Environments: []config.Environment{
				{
					Name: "code", Backend: config.BackendCodeInterpreter, Version: "1", Description: "Python and shell.",
					MaxSessionTTL: config.Duration(time.Hour), DefaultIdleTimeout: config.Duration(10 * time.Minute),
					MaxIdleTimeout: config.Duration(30 * time.Minute),
				},
				{
					Name: "tools", Backend: config.BackendRuntime, Version: "1",
					Runtime: config.RuntimeEnv{ARN: "arn:rt", Ports: []int{8080}, AllowedPorts: []int{8080}},
				},
				{Name: "browser", Backend: config.BackendBrowser},
			},
			Quotas: config.Quotas{
				MaxBoxes: 5, NameRetention: config.Duration(10 * time.Minute),
				CreateWait: config.Duration(5 * time.Second),
			},
		},
	}

	f.rt.caps = Capabilities{ExecuteCommand: true, Files: true, BinaryFiles: true, Shell: true, Ports: []int{8080}}

	f.svc = NewService(f.cfg, f.store, f.authz, f.aws, f.auditor, map[string]Backend{
		config.BackendCodeInterpreter: f.be,
		config.BackendRuntime:         shellBackend{f.rt},
	}, WithClock(cl.Now), WithPollInterval(5*time.Millisecond),
		WithLogger(slog.New(slog.DiscardHandler)))

	return f
}

// principal returns a principal whose token outlives every clock change a
// test makes.
func (f *fixture) principal(owner string, scopes ...string) *core.Principal {
	p := coretest.Principal(owner, scopes...)
	p.ExpiresAt = f.clock.Now().Add(24 * time.Hour)

	return p
}

func (f *fixture) ctx(owner string) context.Context {
	return coretest.Ctx(f.principal(owner))
}

func (f *fixture) held() int { return f.store.Held("quota-p1", core.RecordBox) }

func (f *fixture) record(t *testing.T, owner, id string) *core.Record {
	t.Helper()

	rec, err := f.store.Get(context.Background(), "owner-"+owner, core.RecordBox, id)
	if err != nil {
		t.Fatalf("record %s: %v", id, err)
	}

	return rec
}

func mustCreate(t *testing.T, f *fixture, owner string, req CreateRequest) *Box {
	t.Helper()

	b, err := f.svc.Create(f.ctx(owner), req)
	if err != nil {
		t.Fatalf("Create(%+v): %v", req, err)
	}

	return b
}

func wantCode(t *testing.T, err error, code core.Code) {
	t.Helper()

	if !core.IsCode(err, code) {
		t.Fatalf("error = %v, want code %d", err, code)
	}
}

func discard(Event) {}

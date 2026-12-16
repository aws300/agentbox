package e2b

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// fakeAPI is a box.API over the coretest store: enough of the box
// capability for the control plane.
type fakeAPI struct {
	mu      sync.Mutex
	store   *coretest.Store
	cfg     *config.Config
	created []box.CreateRequest
	stopped []string
	set     []time.Duration

	// daemon answers the requests of a daemon target; daemons lists the
	// targets handed out as "<owner key> <action>".
	daemon    http.RoundTripper
	daemons   []string
	daemonErr error
}

var errNotInFake = errors.New("not in the fake")

func (f *fakeAPI) toBox(rec *core.Record) *box.Box {
	env, _ := f.cfg.Environment(rec.Environment)

	var caps box.Capabilities
	if env != nil {
		caps.Ports = env.Runtime.Ports
	}

	return &box.Box{
		ID: rec.ID, Name: rec.Name, Environment: rec.Environment, State: rec.State,
		CreatedAt: rec.CreatedAt, ExpiresAt: rec.ExpiresAt, IdleTimeout: rec.IdleTimeout, Capabilities: caps,
	}
}

func (f *fakeAPI) Create(ctx context.Context, req box.CreateRequest) (*box.Box, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	f.mu.Lock()
	f.created = append(f.created, req)
	f.mu.Unlock()

	now := time.Now()
	rec := &core.Record{
		ID: core.NewID(), Kind: core.RecordBox, OwnerKey: p.OwnerKey, QuotaKey: p.QuotaKey, Name: req.Name,
		Environment: req.Environment, State: core.StateReady, CreatedAt: now, UpdatedAt: now,
		ExpiresAt: now.Add(8 * time.Hour), IdleTimeout: req.IdleTimeout, LastActive: now,
	}

	existing, created, err := f.store.Reserve(ctx, rec, 0)
	if err != nil {
		return nil, err
	}

	if !created {
		return f.toBox(existing), nil
	}

	rec.State = core.StateReady

	err = f.store.Update(ctx, rec)
	if err != nil {
		return nil, err
	}

	return f.toBox(rec), nil
}

func (f *fakeAPI) Get(ctx context.Context, boxID string) (*box.Box, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	rec, err := f.store.Get(ctx, p.OwnerKey, core.RecordBox, boxID)
	if err != nil {
		return nil, err
	}

	return f.toBox(rec), nil
}

func (f *fakeAPI) List(ctx context.Context) ([]*box.Box, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	recs, err := f.store.List(ctx, p.OwnerKey, core.RecordBox)
	if err != nil {
		return nil, err
	}

	out := make([]*box.Box, 0, len(recs))
	for _, r := range recs {
		out = append(out, f.toBox(r))
	}

	return out, nil
}

func (f *fakeAPI) Stop(ctx context.Context, boxID string) (*box.Box, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	rec, err := f.store.Get(ctx, p.OwnerKey, core.RecordBox, boxID)
	if err != nil {
		return nil, err
	}

	rec.State = core.StateStopped

	err = f.store.Update(ctx, rec)
	if err != nil {
		return nil, err
	}

	f.mu.Lock()
	f.stopped = append(f.stopped, boxID)
	f.mu.Unlock()

	return f.toBox(rec), nil
}

func (f *fakeAPI) ExecuteCode(context.Context, string, box.CodeRequest, func(box.Event)) error {
	return errNotInFake
}

func (f *fakeAPI) ExecuteCommand(context.Context, string, box.CommandRequest, func(box.Event)) error {
	return errNotInFake
}
func (f *fakeAPI) WriteFiles(context.Context, string, []box.File) error { return errNotInFake }
func (f *fakeAPI) ReadFiles(context.Context, string, []string) ([]box.File, error) {
	return nil, errNotInFake
}

func (f *fakeAPI) ListFiles(context.Context, string, string) ([]box.FileInfo, error) {
	return nil, errNotInFake
}
func (f *fakeAPI) RemoveFiles(context.Context, string, []string) error { return errNotInFake }
func (f *fakeAPI) Shell(context.Context, string, box.TermSize) (box.ShellConn, error) {
	return nil, errNotInFake
}

func (f *fakeAPI) Port(context.Context, string, int) (*box.PortTarget, error) {
	return nil, errNotInFake
}

func (f *fakeAPI) SetIdleTimeout(ctx context.Context, boxID string, d time.Duration) (*box.Box, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	rec, err := f.store.Get(ctx, p.OwnerKey, core.RecordBox, boxID)
	if err != nil {
		return nil, err
	}

	rec.IdleTimeout = d

	err = f.store.Update(ctx, rec)
	if err != nil {
		return nil, err
	}

	f.mu.Lock()
	f.set = append(f.set, d)
	f.mu.Unlock()

	return f.toBox(rec), nil
}

// Daemon checks ownership and state like the box capability and returns the
// fake daemon as the target.
func (f *fakeAPI) Daemon(ctx context.Context, boxID string, action core.Action) (*box.PortTarget, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	rec, err := f.store.Get(ctx, p.OwnerKey, core.RecordBox, boxID)
	if err != nil {
		return nil, err
	}

	if rec.State != core.StateReady {
		return nil, core.Unsupported("box has ended")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.daemonErr != nil {
		return nil, f.daemonErr
	}

	f.daemons = append(f.daemons, p.OwnerKey+" "+string(action))

	return &box.PortTarget{BaseURL: "https://daemon.invalid", Transport: f.daemon}, nil
}

const sandboxDomain = "sandbox.example.test"

func testConfig() *config.Config {
	return &config.Config{
		Server: config.Server{PublicURL: "https://agentbox.example.com", SandboxDomain: sandboxDomain},
		Environments: []config.Environment{
			{Name: "dev", Backend: config.BackendRuntime, Runtime: config.RuntimeEnv{
				ARN: "arn:aws:bedrock-agentcore:us-west-2:000000000000:runtime/dev", Daemon: "boxd",
				DaemonPort: 8080, AllowedPorts: []int{8080, 8081}, Ports: []int{8081},
			}},
			{Name: "quiet", Backend: config.BackendRuntime, Runtime: config.RuntimeEnv{
				ARN: "arn:aws:bedrock-agentcore:us-west-2:000000000000:runtime/quiet", Daemon: "boxd",
				DaemonPort: 8080, AllowedPorts: []int{8080},
			}},
			{Name: "code", Backend: config.BackendCodeInterpreter},
			{Name: "plain", Backend: config.BackendRuntime, Runtime: config.RuntimeEnv{
				ARN: "arn:aws:bedrock-agentcore:us-west-2:000000000000:runtime/plain",
			}},
		},
		E2B: config.E2B{
			Enabled:     true,
			Templates:   map[string]string{"base": "dev", "quiet": "quiet", "py": "code", "cmd": "plain"},
			EnvdVersion: "0.5.7",
		},
	}
}

type fixture struct {
	cfg   *config.Config
	store *coretest.Store
	api   *fakeAPI
	authz *coretest.Authorizer
	h     http.Handler
}

func newFixture(t *testing.T, mutate func(*config.Config), wrap func(*fakeAPI) box.API) *fixture {
	t.Helper()

	cfg := testConfig()
	if mutate != nil {
		mutate(cfg)
	}

	f := &fixture{cfg: cfg, store: coretest.NewStore(), authz: &coretest.Authorizer{}}
	f.api = &fakeAPI{store: f.store, cfg: cfg}

	var api box.API = f.api
	if wrap != nil {
		api = wrap(f.api)
	}

	f.h = NewHandler(cfg, api, WithStore(f.store), WithAuthorizer(f.authz))

	return f
}

// do sends a request as p (nil: no principal) and returns the response.
func (f *fixture) do(t *testing.T, p *core.Principal, method, path, body string) *http.Response {
	t.Helper()

	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}

	req := httptest.NewRequest(method, "https://api."+sandboxDomain+path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	if p != nil {
		req = req.WithContext(core.WithPrincipal(req.Context(), p))
	}

	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)

	return rec.Result()
}

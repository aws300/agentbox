package box

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

func TestCreateWithEnv(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	vars := map[string]string{"API_URL": "https://example.com", "_x1": ""}

	b := mustCreate(t, f, "a", CreateRequest{Environment: "tools", Name: "n", Env: vars})

	if got := f.rt.vars; len(got) != 2 || got["API_URL"] != "https://example.com" {
		t.Fatalf("Start saw %v", got)
	}

	// Once the box is ready the record keeps the hash, not the values.
	rec := f.record(t, "a", b.ID)
	if _, kept := rec.Meta[metaEnv]; kept || rec.ParamsHash != paramsHash("tools", 0, vars) {
		t.Fatalf("record meta = %v", rec.Meta)
	}

	// The variables are creation parameters: the same ones are the same
	// box, other ones are a conflict.
	again := mustCreate(t, f, "a", CreateRequest{Environment: "tools", Name: "n", Env: vars})
	if again.ID != b.ID {
		t.Fatalf("a repeated creation made another box")
	}

	_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "tools", Name: "n", Env: map[string]string{"API_URL": "x"}})
	wantCode(t, err, core.CodeConflict)

	_, err = f.svc.Create(f.ctx("a"), CreateRequest{Environment: "tools", Name: "n"})
	wantCode(t, err, core.CodeConflict)

	// A backend that cannot set variables refuses them; no variables are
	// accepted everywhere and hash as before.
	_, err = f.svc.Create(f.ctx("a"), CreateRequest{Environment: "code", Env: vars})
	wantCode(t, err, core.CodeUnsupported)

	mustCreate(t, f, "a", CreateRequest{Environment: "code", Env: map[string]string{}})

	if paramsHash("code", time.Minute, nil) != paramsHash("code", time.Minute, map[string]string{}) {
		t.Fatal("an empty map must hash like no map")
	}

	if paramsHash("e", 0, map[string]string{"A": "1", "B": "2"}) == paramsHash("e", 0, map[string]string{"A": "1B", "": "2"}) {
		t.Fatal("the hash must separate names from values")
	}
}

func TestCreateEnvIsValidated(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	many := map[string]string{}
	for i := range MaxEnvVars + 1 {
		many[fmt.Sprintf("V%d", i)] = ""
	}

	for name, vars := range map[string]map[string]string{
		"digit first": {"1A": "x"},
		"empty name":  {"": "x"},
		"equals":      {"A=B": "x"},
		"space":       {"A B": "x"},
		"nul":         {"A": "x\x00y"},
		"too many":    many,
		"too large":   {"A": strings.Repeat("x", MaxEnvBytes)},
	} {
		_, err := f.svc.Create(f.ctx("a"), CreateRequest{Environment: "tools", Env: vars})
		if !core.IsCode(err, core.CodeInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}

	if starts, _, _ := f.rt.counts(); starts != 0 || f.held() != 0 {
		t.Fatalf("a refused creation started something: %d starts, %d held", starts, f.held())
	}
}

func TestSetIdleTimeout(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	b := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	ctx := f.ctx("a")

	// Longer, within the environment's maximum (30 minutes).
	got, err := f.svc.SetIdleTimeout(ctx, b.ID, 20*time.Minute)
	if err != nil || got.IdleTimeout != 20*time.Minute {
		t.Fatalf("SetIdleTimeout = %+v, %v", got, err)
	}

	f.clock.Add(15 * time.Minute)

	if err = f.svc.WriteFiles(ctx, b.ID, []File{{Path: "a", Text: "b"}}); err != nil {
		t.Fatalf("the box must still run after 15 idle minutes: %v", err)
	}

	// Capped, like at creation.
	got, err = f.svc.SetIdleTimeout(ctx, b.ID, 5*time.Hour)
	if err != nil || got.IdleTimeout != 30*time.Minute {
		t.Fatalf("capped = %+v, %v", got, err)
	}

	// Shorter, and counted from now.
	f.clock.Add(10 * time.Minute)

	got, err = f.svc.SetIdleTimeout(ctx, b.ID, time.Minute)
	if err != nil || got.IdleTimeout != time.Minute {
		t.Fatalf("shorter = %+v, %v", got, err)
	}

	f.clock.Add(30 * time.Second)

	if err = f.svc.WriteFiles(ctx, b.ID, []File{{Path: "a", Text: "b"}}); err != nil {
		t.Fatalf("within the new limit: %v", err)
	}

	_, err = f.svc.SetIdleTimeout(ctx, b.ID, 0)
	wantCode(t, err, core.CodeInvalid)

	// It needs box:exec.
	f.authz.Deny = map[core.Action]bool{core.ActionBoxExec: true}
	_, err = f.svc.SetIdleTimeout(ctx, b.ID, time.Hour)
	wantCode(t, err, core.CodeForbidden)

	f.authz.Deny = nil

	// A box that is over cannot be revived.
	f.clock.Add(2 * time.Minute)

	_, err = f.svc.SetIdleTimeout(ctx, b.ID, time.Hour)
	wantCode(t, err, core.CodeUnsupported)

	if f.record(t, "a", b.ID).State != core.StateStopped {
		t.Fatal("the idle box was not stopped")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDaemonTarget(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	var paths []string

	f.rt.daemon = roundTrip(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)

		return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
	})

	code := mustCreate(t, f, "a", CreateRequest{Environment: "code"})
	tools := mustCreate(t, f, "a", CreateRequest{Environment: "tools"})
	ctx := f.ctx("a")

	// Only box:exec and box:files; only backends with a daemon.
	_, err := f.svc.Daemon(ctx, tools.ID, core.ActionBoxShell)
	wantCode(t, err, core.CodeInternal)

	_, err = f.svc.Daemon(ctx, code.ID, core.ActionBoxExec)
	wantCode(t, err, core.CodeUnsupported)

	send := func(pt *PortTarget, path string) error {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, pt.BaseURL+path, nil)
		if rerr != nil {
			t.Fatal(rerr)
		}

		resp, rerr := pt.Transport.RoundTrip(req)
		if rerr == nil {
			_ = resp.Body.Close()
		}

		return rerr
	}

	exec, err := f.svc.Daemon(ctx, tools.ID, core.ActionBoxExec)
	if err != nil || f.rt.daemonOpts.NoTerminal {
		t.Fatalf("Daemon: %v, options %+v", err, f.rt.daemonOpts)
	}

	files, err := f.svc.Daemon(ctx, tools.ID, core.ActionBoxFiles)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		pt   *PortTarget
		path string
		ok   bool
	}{
		{exec, "/process.Process/Start", true},
		{exec, "/health", true},
		{exec, "/files", false},
		{exec, "/filesystem.Filesystem/Remove", false},
		{files, "/files", true},
		{files, "/filesystem.Filesystem/ListDir", true},
		{files, "/health", true},
		{files, "/process.Process/Start", false},
		// What the daemon serves beyond the two actions is unreachable.
		{exec, "/shell", false},
		{exec, "/init", false},
		{files, "/init", false},
		{exec, "/process.Process", false},
		{exec, "/", false},
		{exec, "/health/", false},
		{exec, "/process.Process/../init", false},
		{exec, "/process.Process//Start", false},
		{files, "/files/../shell", false},
	} {
		err = send(tc.pt, tc.path)
		if tc.ok != (err == nil) || (!tc.ok && !core.IsCode(err, core.CodeNotFound)) {
			t.Errorf("%s: %v", tc.path, err)
		}
	}

	if len(paths) != 5 {
		t.Fatalf("the daemon saw %v", paths)
	}

	// Without box:shell, or without permission for the action, no target.
	f.authz.Deny = map[core.Action]bool{core.ActionBoxShell: true}

	if _, err = f.svc.Daemon(ctx, tools.ID, core.ActionBoxExec); err != nil || !f.rt.daemonOpts.NoTerminal {
		t.Fatalf("without box:shell: %v, options %+v", err, f.rt.daemonOpts)
	}

	f.authz.Deny = map[core.Action]bool{core.ActionBoxFiles: true}
	_, err = f.svc.Daemon(ctx, tools.ID, core.ActionBoxFiles)
	wantCode(t, err, core.CodeForbidden)

	f.authz.Deny = nil

	// A session that has ended ends the box.
	f.rt.daemon = roundTrip(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("replaced: %w", ErrSessionGone)
	})

	gone, err := f.svc.Daemon(ctx, tools.ID, core.ActionBoxExec)
	if err != nil {
		t.Fatal(err)
	}

	wantCode(t, send(gone, "/health"), core.CodeUnsupported)

	if f.record(t, "a", tools.ID).State != core.StateStopped {
		t.Fatal("the box was not recorded as ended")
	}

	_, err = f.svc.Daemon(ctx, tools.ID, core.ActionBoxExec)
	wantCode(t, err, core.CodeUnsupported)
}

package box_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/tools/box"
	"github.com/aws300/agentbox/backend/internal/tools/box/codeinterpreter"
	"github.com/aws300/agentbox/backend/internal/tools/box/runtime"
)

// liveBoxes is a box service on real AWS with the process's credentials and
// a store in memory.
type liveBoxes struct {
	svc   *box.Service
	store *coretest.Store
	api   *bedrockagentcore.Client
	p     *core.Principal
	ctx   context.Context
	// runtimeARN is "" when no runtime was named.
	runtimeARN string
}

// newLiveBoxes skips unless AGENTBOX_LIVE=1. The environment "code" is the
// AWS-managed Code Interpreter; "tools" is the runtime named by
// AGENTBOX_LIVE_RUNTIME_ARN (IAM inbound authentication, command mode), when
// that is set.
//
// Whatever a test leaves behind is stopped when it ends: the cleanup is
// registered before anything is created, stops every box of the test's
// principal and fails the test if a quota slot is still held.
func newLiveBoxes(t *testing.T) *liveBoxes {
	t.Helper()

	if os.Getenv("AGENTBOX_LIVE") != "1" {
		t.Skip("set AGENTBOX_LIVE=1 to run against AWS")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		t.Fatalf("load AWS config: %v", err)
	}

	if awsCfg.Region == "" {
		t.Fatal("AWS_REGION is not set")
	}

	l := &liveBoxes{
		store:      coretest.NewStore(),
		api:        bedrockagentcore.NewFromConfig(awsCfg),
		p:          coretest.Principal("live-" + core.NewID()[:8]),
		runtimeARN: os.Getenv("AGENTBOX_LIVE_RUNTIME_ARN"),
	}
	l.p.ExpiresAt = time.Now().Add(time.Hour)
	l.ctx = core.WithPrincipal(ctx, l.p)

	cfg := &config.Config{
		AWS: config.AWS{Region: awsCfg.Region, CredentialMode: config.CredentialAmbient},
		Environments: []config.Environment{{
			Name: "code", Backend: config.BackendCodeInterpreter, Version: "1",
			MaxSessionTTL: config.Duration(10 * time.Minute),
		}},
	}

	if l.runtimeARN != "" {
		cfg.Environments = append(cfg.Environments, config.Environment{
			Name: "tools", Backend: config.BackendRuntime, Version: "1",
			MaxSessionTTL: config.Duration(10 * time.Minute),
			Runtime:       config.RuntimeEnv{ARN: l.runtimeARN, Qualifier: "DEFAULT", Auth: "iam", Daemon: "command"},
		})
	}

	l.svc = box.NewService(cfg, l.store, &coretest.Authorizer{}, ambient{cfg: awsCfg}, &coretest.Auditor{},
		map[string]box.Backend{
			config.BackendCodeInterpreter: codeinterpreter.New(),
			config.BackendRuntime:         runtime.New(&coretest.Relay{}),
		})

	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(core.WithPrincipal(context.Background(), l.p), 2*time.Minute)
		defer ccancel()

		left, lerr := l.svc.List(cctx)
		if lerr != nil {
			t.Errorf("cleanup: list boxes: %v", lerr)
		}

		for _, b := range left {
			_, serr := l.svc.Stop(cctx, b.ID)
			if serr != nil {
				t.Errorf("cleanup: stop box %s: %v", b.ID, serr)
			}
		}

		if n := l.store.Held(l.p.QuotaKey, core.RecordBox); n != 0 {
			t.Errorf("cleanup: %d quota slots still held", n)
		}
	})

	return l
}

func (l *liveBoxes) record(t *testing.T, id string) *core.Record {
	t.Helper()

	rec, err := l.store.Get(context.Background(), l.p.OwnerKey, core.RecordBox, id)
	if err != nil {
		t.Fatalf("record %s: %v", id, err)
	}

	return rec
}

// codeSessionEnded asks AWS whether a Code Interpreter session is over.
func (l *liveBoxes) codeSessionEnded(t *testing.T, sessionID string) bool {
	t.Helper()

	out, err := l.api.GetCodeInterpreterSession(l.ctx, &bedrockagentcore.GetCodeInterpreterSessionInput{
		CodeInterpreterIdentifier: aws.String(codeinterpreter.DefaultIdentifier),
		SessionId:                 aws.String(sessionID),
	})
	if err != nil {
		var gone *types.ResourceNotFoundException
		if errors.As(err, &gone) {
			return true
		}

		t.Fatalf("GetCodeInterpreterSession: %v", err)
	}

	t.Logf("code interpreter session status: %s", out.Status)

	return out.Status == types.CodeInterpreterSessionStatusTerminated
}

// runtimeSessionEnded asks AWS whether a runtime session is over. There is
// no operation that looks one up; a stop of a session that does not exist
// answers ResourceNotFoundException, and stopping one that does is what the
// test wants anyway.
func (l *liveBoxes) runtimeSessionEnded(t *testing.T, sessionID string) bool {
	t.Helper()

	_, err := l.api.StopRuntimeSession(l.ctx, &bedrockagentcore.StopRuntimeSessionInput{
		AgentRuntimeArn:  aws.String(l.runtimeARN),
		Qualifier:        aws.String("DEFAULT"),
		RuntimeSessionId: aws.String(sessionID),
	})

	var gone *types.ResourceNotFoundException

	t.Logf("StopRuntimeSession of a reaped session: %v", err)

	return errors.As(err, &gone)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(2 * time.Second)
	}
}

// TestLiveReaperStopsIdleBoxes: a box left idle past its idle timeout is
// stopped by one reaper sweep, with the maintenance credentials, the session
// is over at AWS and the quota slot is free. For the Code Interpreter always;
// for a runtime when AGENTBOX_LIVE_RUNTIME_ARN names one.
//
//	AGENTBOX_LIVE=1 AWS_REGION=us-west-2 AGENTBOX_LIVE_RUNTIME_ARN=arn:... \
//	  go test -run TestLiveReaper -v ./internal/tools/box/
func TestLiveReaperStopsIdleBoxes(t *testing.T) { //nolint:paralleltest // real AWS sessions; keep them few and sequential
	l := newLiveBoxes(t)
	reaper := box.NewReaper(l.svc)

	// Long enough for the slower of the two creations.
	const idle = 20 * time.Second

	var (
		runtimeSession string
		err            error
	)

	tools := &box.Box{}
	if l.runtimeARN != "" {
		tools, err = l.svc.Create(l.ctx, box.CreateRequest{Environment: "tools", IdleTimeout: idle})
		if err != nil {
			t.Fatalf("create runtime box: %v", err)
		}

		runtimeSession = l.record(t, tools.ID).Downstream["runtime_session_id"]
	}

	code, err := l.svc.Create(l.ctx, box.CreateRequest{Environment: "code", IdleTimeout: idle})
	if err != nil {
		t.Fatalf("create code box: %v", err)
	}

	codeSession := l.record(t, code.ID).Downstream[codeinterpreter.KeySessionID]
	if codeSession == "" || l.codeSessionEnded(t, codeSession) {
		t.Fatalf("the session of a new box is not running (id %q)", codeSession)
	}

	// In use: the reaper leaves them alone.
	err = l.svc.ExecuteCommand(l.ctx, code.ID, box.CommandRequest{Command: "true"}, func(box.Event) {})
	if err != nil {
		t.Fatalf("command: %v", err)
	}

	n, err := reaper.Sweep(l.ctx)
	if err != nil || n != 0 {
		t.Fatalf("sweep of boxes in use handled %d, %v", n, err)
	}

	time.Sleep(idle + 2*time.Second)

	n, err = reaper.Sweep(l.ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}

	t.Logf("the sweep handled %d records", n)

	for _, id := range []string{code.ID, tools.ID} {
		if id == "" {
			continue
		}

		if rec := l.record(t, id); rec.State != core.StateStopped || rec.QuotaHeld {
			t.Fatalf("box %s after the sweep: state %s, quota held %v", id, rec.State, rec.QuotaHeld)
		}
	}

	if held := l.store.Held(l.p.QuotaKey, core.RecordBox); held != 0 {
		t.Fatalf("%d quota slots held after the sweep", held)
	}

	waitFor(t, "the code interpreter session to be terminated", func() bool { return l.codeSessionEnded(t, codeSession) })

	if runtimeSession != "" {
		waitFor(t, "the runtime session to be gone", func() bool { return l.runtimeSessionEnded(t, runtimeSession) })
	}

	// The box is reported as ended, not replaced.
	err = l.svc.ExecuteCommand(l.ctx, code.ID, box.CommandRequest{Command: "true"}, func(box.Event) {})
	if !core.IsCode(err, core.CodeUnsupported) {
		t.Fatalf("a command on a reaped box: %v, want Unsupported (ended)", err)
	}
}

// TestLiveCodeSessionEndedAtAWSIsNoticed: a Code Interpreter session that
// ended behind agentbox's back (here: stopped directly at AWS, as its own
// timeout would) is noticed by the next call, which reports the box as ended
// and frees its slot.
func TestLiveCodeSessionEndedAtAWSIsNoticed(t *testing.T) { //nolint:paralleltest // real AWS sessions; keep them few and sequential
	l := newLiveBoxes(t)

	b, err := l.svc.Create(l.ctx, box.CreateRequest{Environment: "code"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	session := l.record(t, b.ID).Downstream[codeinterpreter.KeySessionID]

	_, err = l.api.StopCodeInterpreterSession(l.ctx, &bedrockagentcore.StopCodeInterpreterSessionInput{
		CodeInterpreterIdentifier: aws.String(codeinterpreter.DefaultIdentifier),
		SessionId:                 aws.String(session),
	})
	if err != nil {
		t.Fatalf("stop the session at AWS: %v", err)
	}

	waitFor(t, "the session to be terminated", func() bool { return l.codeSessionEnded(t, session) })

	err = l.svc.ExecuteCode(l.ctx, b.ID, box.CodeRequest{Language: box.LangPython, Code: "print(1)"}, func(box.Event) {})
	if !core.IsCode(err, core.CodeUnsupported) {
		t.Fatalf("code on a session that ended at AWS: %v, want Unsupported (ended)", err)
	}

	if rec := l.record(t, b.ID); rec.State != core.StateStopped || rec.QuotaHeld {
		t.Fatalf("record: state %s, quota held %v", rec.State, rec.QuotaHeld)
	}

	// An explicit stop of it is a success.
	got, err := l.svc.Stop(l.ctx, b.ID)
	if err != nil || got.State != core.StateStopped {
		t.Fatalf("stop: %+v, %v", got, err)
	}
}

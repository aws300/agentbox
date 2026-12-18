package box_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/tools/box"
	"github.com/aws300/agentbox/backend/internal/tools/box/codeinterpreter"
)

// ambient hands out the process's own AWS credentials. Live tests only: in a
// deployment every session is a role session carrying the caller's identity.
type ambient struct {
	cfg aws.Config
}

func (a ambient) Config(context.Context, *core.Principal) (aws.Config, error) { return a.cfg, nil }
func (a ambient) Maintenance(context.Context, string) (aws.Config, error)     { return a.cfg, nil }
func (ambient) SourceIdentity(p *core.Principal) string                       { return p.OwnerKey }
func (ambient) Workspace(context.Context, string, core.WorkspaceMount) (aws.Credentials, error) {
	return aws.Credentials{}, core.Unsupported("no workspace")
}
func (a ambient) Region() string { return a.cfg.Region }

// TestLiveCodeBox creates a real box on the AWS-managed Code Interpreter,
// runs code, a command and the file operations in it, and stops it.
//
//	AGENTBOX_LIVE=1 AWS_REGION=us-west-2 go test -run TestLive -v ./internal/tools/box/
func TestLiveCodeBox(t *testing.T) {
	t.Parallel()

	if os.Getenv("AGENTBOX_LIVE") != "1" {
		t.Skip("set AGENTBOX_LIVE=1 to run against AWS")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		t.Fatalf("load AWS config: %v", err)
	}

	if awsCfg.Region == "" {
		t.Fatal("AWS_REGION is not set")
	}

	cfg := &config.Config{
		AWS: config.AWS{Region: awsCfg.Region, CredentialMode: config.CredentialAmbient},
		Environments: []config.Environment{{
			Name: "code", Backend: config.BackendCodeInterpreter, Version: "1",
			MaxSessionTTL: config.Duration(10 * time.Minute),
		}},
	}

	store := coretest.NewStore()
	svc := box.NewService(cfg, store, &coretest.Authorizer{}, ambient{cfg: awsCfg}, &coretest.Auditor{},
		map[string]box.Backend{config.BackendCodeInterpreter: codeinterpreter.New()})

	p := coretest.Principal("live")
	p.ExpiresAt = time.Now().Add(time.Hour)
	ctx = core.WithPrincipal(ctx, p)

	// Registered before anything is created, and for every box of the
	// principal, so that a creation that fails half way leaves no session.
	t.Cleanup(func() {
		cctx := core.WithPrincipal(context.Background(), p)

		left, lerr := svc.List(cctx)
		if lerr != nil {
			t.Errorf("list boxes: %v", lerr)
		}

		for _, b := range left {
			_, serr := svc.Stop(cctx, b.ID)
			if serr != nil {
				t.Errorf("Stop: %v", serr)
			}
		}

		if n := store.Held(p.QuotaKey, core.RecordBox); n != 0 {
			t.Errorf("slots held after stop = %d", n)
		}
	})

	name := "live-" + core.NewID()[:8]

	b, err := svc.Create(ctx, box.CreateRequest{Environment: "code", Name: name})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// A repeated named creation returns the same box.
	again, err := svc.Create(ctx, box.CreateRequest{Environment: "code", Name: name})
	if err != nil || again.ID != b.ID {
		t.Fatalf("repeated Create = %+v, %v", again, err)
	}

	run := func(what string, f func(emit func(box.Event)) error) (string, *box.Exit) {
		var (
			out  strings.Builder
			exit *box.Exit
		)

		rerr := f(func(ev box.Event) {
			out.WriteString(ev.Stdout)
			out.WriteString(ev.Stderr)

			if ev.Exit != nil {
				exit = ev.Exit
			}
		})
		if rerr != nil || exit == nil {
			t.Fatalf("%s: %v (exit %v)", what, rerr, exit)
		}

		t.Logf("%s: exit %+v\n%s", what, *exit, out.String())

		return out.String(), exit
	}

	out, exit := run("python", func(emit func(box.Event)) error {
		return svc.ExecuteCode(ctx, b.ID, box.CodeRequest{Language: box.LangPython, Code: "print(1+1)"}, emit)
	})
	if strings.TrimSpace(out) != "2" || exit.Code != 0 {
		t.Fatalf("print(1+1) = %q, exit %+v", out, exit)
	}

	err = svc.WriteFiles(ctx, b.ID, []box.File{{Path: "hello.txt", Text: "hello from agentbox\n"}})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}

	files, err := svc.ReadFiles(ctx, b.ID, []string{"hello.txt"})
	if err != nil || len(files) != 1 || !strings.Contains(files[0].Text, "hello from agentbox") {
		t.Fatalf("ReadFiles = %+v, %v", files, err)
	}

	infos, err := svc.ListFiles(ctx, b.ID, "")
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}

	t.Logf("listing: %+v", infos)

	var listed bool

	for _, fi := range infos {
		listed = listed || strings.HasSuffix(fi.Path, "hello.txt")
	}

	if !listed {
		t.Fatalf("hello.txt is not in the listing: %+v", infos)
	}

	out, _ = run("command", func(emit func(box.Event)) error {
		return svc.ExecuteCommand(ctx, b.ID, box.CommandRequest{Command: "cat hello.txt"}, emit)
	})
	if !strings.Contains(out, "hello from agentbox") {
		t.Fatalf("cat = %q", out)
	}

	err = svc.RemoveFiles(ctx, b.ID, []string{"hello.txt"})
	if err != nil {
		t.Fatalf("RemoveFiles: %v", err)
	}
}

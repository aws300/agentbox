package awscreds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

const (
	mountRole = "arn:aws:iam::111122223333:role/agentbox-workspace-mount"
	fsARN     = "arn:aws:elasticfilesystem:us-west-2:111122223333:file-system/fs-0123456789abcdef0"
	apARN     = "arn:aws:elasticfilesystem:us-west-2:111122223333:access-point/fsap-0123456789abcdef0"
)

func testMount(d time.Duration) core.WorkspaceMount {
	return core.WorkspaceMount{RoleARN: mountRole, FileSystemARN: fsARN, AccessPointARN: apARN, Duration: d}
}

// wantPolicy checks the session policy: the mount session on the file
// system, and the client actions for the one access point only.
func wantPolicy(t *testing.T, raw *string) {
	t.Helper()

	if raw == nil {
		t.Fatal("no session policy: the session would open every access point the role allows")
	}

	var doc struct {
		Statement []struct {
			Effect    string
			Action    any
			Resource  string
			Condition map[string]map[string]string
		}
	}

	if err := json.Unmarshal([]byte(*raw), &doc); err != nil || len(doc.Statement) != 2 {
		t.Fatalf("policy = %s (%v)", *raw, err)
	}

	session, client := doc.Statement[0], doc.Statement[1]

	if session.Effect != "Allow" || session.Action != "elasticfilesystem:CreateMountSession" ||
		session.Resource != fsARN || session.Condition != nil {
		t.Fatalf("mount session statement = %+v", session)
	}

	if client.Effect != "Allow" || client.Resource != fsARN ||
		len(client.Condition) != 1 || len(client.Condition["ArnEquals"]) != 1 ||
		client.Condition["ArnEquals"]["elasticfilesystem:AccessPointArn"] != apARN {
		t.Fatalf("client statement = %+v", client)
	}

	actions := fmt.Sprint(client.Action)
	for _, a := range []string{
		"elasticfilesystem:ClientMount", "elasticfilesystem:ClientWrite",
		"elasticfilesystem-endpoint:ClientMount", "elasticfilesystem-endpoint:ClientWrite",
	} {
		if !strings.Contains(actions, a) {
			t.Fatalf("client actions = %s, missing %s", actions, a)
		}
	}

	if strings.Contains(*raw, "ClientRootAccess") || strings.Contains(*raw, "*") {
		t.Fatalf("the policy allows too much: %s", *raw)
	}
}

func TestWorkspaceWebIdentity(t *testing.T) {
	t.Parallel()

	f := newFixture(t, config.CredentialWebIdentity)
	f.sts.lifetime = 4 * time.Hour

	creds, err := f.s.Workspace(context.Background(), "owner-a", testMount(4*time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	// As STS gave them: the box holds them until the real expiry.
	if !creds.HasKeys() || !creds.Expires.Equal(f.now().Add(4*time.Hour)) {
		t.Fatalf("credentials expire at %s", creds.Expires)
	}

	if len(f.sts.web) != 1 || len(f.sts.assume) != 0 {
		t.Fatalf("web = %d, assume = %d", len(f.sts.web), len(f.sts.assume))
	}

	in := f.sts.web[0]
	if *in.RoleArn != mountRole || *in.DurationSeconds != 4*3600 || *in.WebIdentityToken != "sts-token-background" ||
		!strings.HasPrefix(*in.RoleSessionName, "agentbox-ws-") {
		t.Fatalf("request = role %s, %d s, session %s", *in.RoleArn, *in.DurationSeconds, *in.RoleSessionName)
	}

	wantPolicy(t, in.Policy)

	// The relay token is the background one, and names the owner of the box.
	if len(f.tokens.seen) != 1 || !strings.HasPrefix(f.tokens.seen[0], "background:ws_") {
		t.Fatalf("tokens = %v", f.tokens.seen)
	}

	// Never cached: every box, and every replacement, is a session of its own.
	if _, err = f.s.Workspace(context.Background(), "owner-a", testMount(4*time.Hour)); err != nil || f.sts.calls() != 2 {
		t.Fatalf("second call: %v, %d exchanges", err, f.sts.calls())
	}

	// Audited by role and outcome; nothing of the credentials.
	ev := f.audit.All()[0]
	if ev.Action != ActionMountRole || ev.Resource.ID != mountRole || ev.Outcome != core.OutcomeOK ||
		ev.OwnerKey != "owner-a" || !strings.HasPrefix(ev.SourceIdentity, "ws_") {
		t.Fatalf("audit = %+v", ev)
	}

	if text := fmt.Sprintf("%+v", f.audit.All()); strings.Contains(text, creds.SecretAccessKey+"\x00") ||
		strings.Contains(text, creds.SessionToken) || strings.Contains(text, "fsap-") {
		t.Fatalf("audit holds a credential or the policy: %s", text)
	}
}

// TestWorkspaceAssumeRole: a role assumed from the pod role is role
// chaining, which STS limits to one hour whatever is asked for.
func TestWorkspaceAssumeRole(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{config.CredentialAssumeRole, config.CredentialAmbient} {
		f := newFixture(t, mode)

		_, err := f.s.Workspace(context.Background(), "owner-a", testMount(4*time.Hour))
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}

		if len(f.sts.assume) != 1 || len(f.sts.web) != 0 {
			t.Fatalf("%s: web = %d, assume = %d", mode, len(f.sts.web), len(f.sts.assume))
		}

		in := f.sts.assume[0]
		if *in.RoleArn != mountRole || *in.DurationSeconds != 3600 || len(in.Tags) != 0 {
			t.Fatalf("%s: request = role %s, %d s, tags %v", mode, *in.RoleArn, *in.DurationSeconds, in.Tags)
		}

		wantPolicy(t, in.Policy)

		if (in.SourceIdentity != nil) != (mode == config.CredentialAssumeRole) {
			t.Fatalf("%s: source identity = %v", mode, in.SourceIdentity)
		}
	}
}

func TestWorkspaceRefusals(t *testing.T) {
	t.Parallel()

	f := newFixture(t, config.CredentialWebIdentity)
	ctx := context.Background()

	bad := []core.WorkspaceMount{
		{FileSystemARN: fsARN, AccessPointARN: apARN},
		{RoleARN: mountRole, AccessPointARN: apARN},
		{RoleARN: mountRole, FileSystemARN: fsARN},
		{RoleARN: mountRole, FileSystemARN: fsARN, AccessPointARN: fsARN},
	}

	for _, m := range bad {
		if _, err := f.s.Workspace(ctx, "owner-a", m); !core.IsCode(err, core.CodeInternal) {
			t.Fatalf("%+v: %v", m, err)
		}
	}

	if _, err := f.s.Workspace(ctx, "", testMount(time.Hour)); !core.IsCode(err, core.CodeInternal) {
		t.Fatalf("without an owner: %v", err)
	}

	if f.sts.calls() != 0 {
		t.Fatal("STS was called for a mount that names nothing")
	}

	// STS refuses: no credentials, and no way round to other ones.
	f.sts.err = errors.New("AccessDenied")

	creds, err := f.s.Workspace(ctx, "owner-a", testMount(time.Hour))
	if !core.IsCode(err, core.CodeUnavailable) || creds.HasKeys() {
		t.Fatalf("a refused exchange: %v, %+v", err, creds)
	}

	if ev := f.audit.All()[0]; ev.Outcome != core.OutcomeError {
		t.Fatalf("audit = %+v", ev)
	}

	// The shortest session STS grants is asked for at least.
	f.sts.err = nil

	if _, err = f.s.Workspace(ctx, "owner-a", testMount(time.Minute)); err != nil {
		t.Fatal(err)
	}

	if got := *f.sts.web[len(f.sts.web)-1].DurationSeconds; got != 900 {
		t.Fatalf("duration = %d s, want 900", got)
	}
}

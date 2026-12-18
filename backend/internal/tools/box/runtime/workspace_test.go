package runtime

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

func testMount() *box.Mount {
	return &box.Mount{
		Type: "efs", FileSystemID: "fs-0123456789abcdef0", AccessPointID: "fsap-0123456789abcdef0", Region: "us-west-2",
		RefreshKey: strings.Repeat("k", 43),
		Credentials: aws.Credentials{
			AccessKeyID: "ASIAEXAMPLEEXAMPLE00", SecretAccessKey: strings.Repeat("s", 40),
			SessionToken: strings.Repeat("t", 200), CanExpire: true,
			Expires: time.Date(2026, 12, 18, 2, 30, 0, 0, time.UTC),
		},
	}
}

func answerWith(body string) func([]byte) []byte {
	return func([]byte) []byte { return []byte(body) }
}

// TestStartMounts: the initialisation of a box with a workspace carries the
// mount exactly as the image's contract has it, and the box counts as
// created only when it says "ready" and "mounted".
func TestStartMounts(t *testing.T) {
	t.Parallel()

	b, ac, _, s, _ := newBoxd(t, nil)
	s.Workspace = testMount()
	ac.answer = answerWith(`{"status":"ready","daemon":"boxd","version":"0.7.0","workdir":"/workspace","workspace":"mounted"}`)

	if err := b.Start(t.Context(), s); err != nil {
		t.Fatalf("Start: %v", err)
	}

	var got map[string]any

	if err := json.Unmarshal(ac.payloads[0], &got); err != nil {
		t.Fatal(err)
	}

	want := map[string]any{
		"action":  "init",
		"session": s.Record.Downstream[keySessionID],
		"workspace": map[string]any{
			"type": "efs", "fileSystem": "fs-0123456789abcdef0", "accessPoint": "fsap-0123456789abcdef0",
			"region": "us-west-2", "refreshKey": strings.Repeat("k", 43),
			"credentials": map[string]any{
				"accessKeyId": "ASIAEXAMPLEEXAMPLE00", "secretAccessKey": strings.Repeat("s", 40),
				"sessionToken": strings.Repeat("t", 200), "expiration": "2026-12-18T02:30:00Z",
			},
		},
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("payload = %v\nwant %v", got, want)
	}

	if len(ac.stops) != 0 {
		t.Fatal("a mounted box was stopped")
	}

	// Without a workspace the payload is what it always was.
	plain, plainAC, _, ps, _ := newBoxd(t, nil)
	if err := plain.Start(t.Context(), ps); err != nil {
		t.Fatal(err)
	}

	if string(plainAC.payloads[0]) != `{"action":"init","session":"`+ps.Record.Downstream[keySessionID]+`"}` {
		t.Fatalf("plain payload = %s", plainAC.payloads[0])
	}
}

// TestStartNotMounted: every answer but "ready" with "mounted" is a box
// that did not mount. Its session is ended and the error carries the
// image's word.
func TestStartNotMounted(t *testing.T) {
	t.Parallel()

	cases := map[string]struct{ answer, code string }{
		"refused by the file system": {`{"status":"error","code":"workspace_access_denied","message":"x"}`, "workspace_access_denied"},
		"timeout":                    {`{"status":"error","code":"workspace_mount_timeout"}`, "workspace_mount_timeout"},
		"image without boxd-init":    {`{"status":"error","code":"workspace_unsupported"}`, "workspace_unsupported"},
		"a daemon older than 0.6.0":  {`{"status":"ready","daemon":"boxd","version":"0.5.0"}`, "workspace_not_mounted"},
		"ready on the local disk":    {`{"status":"ready","workspace":"local"}`, "workspace_not_mounted"},
		"no answer":                  {``, "workspace_no_answer"},
		"not JSON":                   {`<html>`, "workspace_no_answer"},
		"a code of another form":     {`{"status":"error","code":"rm -rf / ; AKIA…"}`, "workspace_no_answer"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b, ac, _, s, _ := newBoxd(t, nil)
			s.Workspace = testMount()
			ac.answer = answerWith(tc.answer)

			err := b.Start(t.Context(), s)

			var merr *box.MountError
			if !errors.As(err, &merr) || merr.Code != tc.code || !merr.Stopped {
				t.Fatalf("Start = %v, want a mount error %s with the session stopped", err, tc.code)
			}

			if len(ac.stops) != 1 {
				t.Fatalf("stops = %d: the session was left behind", len(ac.stops))
			}

			if s.Record.Downstream[keyEndpoint] != "" {
				t.Fatal("an endpoint was recorded for a box that did not mount")
			}

			for _, secret := range []string{strings.Repeat("s", 40), strings.Repeat("t", 200), strings.Repeat("k", 43)} {
				if strings.Contains(err.Error(), secret) {
					t.Fatal("the error quotes a secret")
				}
			}
		})
	}

	// The session could not be ended: the error says so.
	b, ac, _, s, _ := newBoxd(t, nil)
	s.Workspace = testMount()
	ac.answer = answerWith(`{"status":"error","code":"workspace_mount_failed"}`)
	ac.stopErr = errors.New("stop failed")

	var merr *box.MountError
	if err := b.Start(t.Context(), s); !errors.As(err, &merr) || merr.Stopped {
		t.Fatalf("Start = %v, want a mount error that is not stopped", err)
	}
}

// TestNoPlainInitForAMountedBox: a box with a workspace is never
// initialised without it. An initialisation without the workspace would
// settle a new session as a box on its own disk.
func TestNoPlainInitForAMountedBox(t *testing.T) {
	t.Parallel()

	b, ac, _, s, _ := newBoxd(t, nil)
	s.Record.Meta = map[string]string{"ws_access_point": "arn:aws:elasticfilesystem:us-west-2:1:access-point/fsap-0123456789abcdef0"}

	if !box.HasWorkspace(s.Record) {
		t.Fatal("the record is not one with a workspace")
	}

	err := b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "true"}, nil)
	if !core.IsCode(err, core.CodeUnavailable) || len(ac.payloads) != 0 {
		t.Fatalf("ExecuteCommand = %v with %d invocations", err, len(ac.payloads))
	}
}

func TestRefreshWorkspace(t *testing.T) {
	t.Parallel()

	b, ac, _, s, _ := newBoxd(t, nil)
	s.Workspace = testMount()
	s.Principal = nil // the reaper
	ac.answer = answerWith(`{"status":"ready","workspace":"mounted"}`)

	if err := b.RefreshWorkspace(t.Context(), s); err != nil {
		t.Fatalf("RefreshWorkspace: %v", err)
	}

	var got struct {
		Action    string `json:"action"`
		Session   string `json:"session"`
		Workspace struct {
			AccessPoint string `json:"accessPoint"`
			RefreshKey  string `json:"refreshKey"`
			Credentials struct {
				SessionToken string `json:"sessionToken"`
			} `json:"credentials"`
		} `json:"workspace"`
	}

	if err := json.Unmarshal(ac.payloads[0], &got); err != nil {
		t.Fatal(err)
	}

	if got.Action != "workspace-refresh" || got.Session != s.Record.Downstream[keySessionID] ||
		got.Workspace.AccessPoint != "fsap-0123456789abcdef0" || got.Workspace.RefreshKey != strings.Repeat("k", 43) ||
		got.Workspace.Credentials.SessionToken != strings.Repeat("t", 200) {
		t.Fatalf("payload = %+v", got)
	}

	// The session that was mounted is gone: what answers is a new one.
	ac.answer = answerWith(`{"status":"error","code":"workspace_refused","message":"no workspace is mounted"}`)
	if err := b.RefreshWorkspace(t.Context(), s); !errors.Is(err, box.ErrWorkspaceGone) {
		t.Fatalf("RefreshWorkspace = %v, want ErrWorkspaceGone", err)
	}

	ac.answer = answerWith(`{"status":"error","code":"workspace_mount_failed"}`)

	var merr *box.MountError
	if err := b.RefreshWorkspace(t.Context(), s); !errors.As(err, &merr) || merr.Code != "workspace_mount_failed" {
		t.Fatalf("RefreshWorkspace = %v", err)
	}

	s.Workspace = nil
	if err := b.RefreshWorkspace(t.Context(), s); !core.IsCode(err, core.CodeInternal) {
		t.Fatalf("without a mount: %v", err)
	}
}

func TestFlushWorkspace(t *testing.T) {
	t.Parallel()

	b, ac, _, s, _ := newBoxd(t, nil)
	s.Workspace = &box.Mount{RefreshKey: strings.Repeat("k", 43)}
	s.Principal = nil

	cases := []struct {
		answer string
		want   box.FlushResult
	}{
		{`{"status":"flushed","daemon":"boxd","version":"0.7.0","seconds":3.5}`,
			box.FlushResult{Outcome: box.FlushDone, Took: 3500 * time.Millisecond}},
		{`{"status":"error","code":"workspace_flush_timeout"}`, box.FlushResult{Outcome: box.FlushTimeout}},
		{`{"status":"error","code":"workspace_refused"}`, box.FlushResult{Outcome: box.FlushGone}},
		{`{"status":"error","code":"workspace_flush_failed"}`,
			box.FlushResult{Outcome: box.FlushFailed, Code: "workspace_flush_failed"}},
		// A daemon older than 0.7.0 takes the action for an initialisation.
		{`{"status":"ready","daemon":"boxd","version":"0.6.0","workspace":"mounted"}`,
			box.FlushResult{Outcome: box.FlushUnsupported}},
		{``, box.FlushResult{Outcome: box.FlushFailed, Code: "workspace_no_answer"}},
	}

	for _, tc := range cases {
		ac.answer = answerWith(tc.answer)

		got, err := b.FlushWorkspace(t.Context(), s, 90*time.Second)
		if err != nil || got != tc.want {
			t.Fatalf("answer %s: %+v, %v; want %+v", tc.answer, got, err, tc.want)
		}
	}

	want := `{"action":"workspace-flush","session":"` + s.Record.Downstream[keySessionID] +
		`","workspace":{"refreshKey":"` + strings.Repeat("k", 43) + `"},"timeoutSeconds":90}`
	if string(ac.payloads[0]) != want {
		t.Fatalf("payload = %s\nwant %s", ac.payloads[0], want)
	}

	// A call that fails says nothing about the flush: the result is unknown.
	ac.err = errors.New("connection reset")
	if _, err := b.FlushWorkspace(t.Context(), s, time.Second); !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("a failed call: %v", err)
	}
}

func TestSupportsWorkspace(t *testing.T) {
	t.Parallel()

	b, _ := New(nil).(*Backend)

	if !b.SupportsWorkspace(testEnv(daemonBoxd)) {
		t.Fatal("boxd with IAM")
	}

	if b.SupportsWorkspace(testEnv(daemonCommand)) {
		t.Fatal("the command mode has no boxd-init")
	}

	jwt := testEnv(daemonBoxd)
	jwt.Runtime.Auth = "jwt"

	if b.SupportsWorkspace(jwt) {
		t.Fatal("a JWT runtime cannot be called by the background steps")
	}

}

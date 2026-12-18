package app_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockagentcore"

	"github.com/aws300/agentbox/backend/internal/awscreds"
	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/wsgrant/wsgranttest"
)

// The live tests of the shared workspace run the real server against a real
// runtime whose image has boxd-init (images/base 0.7.0 or later), a real EFS
// file system and two of its access points. They are skipped unless
// AGENTBOX_LIVE=1 and all of these are set:
//
//	AGENTBOX_LIVE_WS_RUNTIME_ARN   the runtime (allowedPorts 8000 and 8081, IAM)
//	AGENTBOX_LIVE_WS_FILE_SYSTEM   fs-…
//	AGENTBOX_LIVE_WS_MOUNT_ROLE    the mount role's ARN; the process's
//	                               credentials must be allowed to assume it
//	AGENTBOX_LIVE_WS_AP_A          the ARN of an access point ("project a")
//	AGENTBOX_LIVE_WS_AP_B          the ARN of another one ("project b")
//
// Optional: AGENTBOX_LIVE_WS_HEAVY_MIB (how much the fast writer has written
// when its box is stopped, default 2000: by then the box holds as much
// unwritten data as its kernel allows), AGENTBOX_LIVE_LONG=1 (the test that
// outlives the first credentials, 20 minutes).
//
// Grants are signed by a local signer the environment is configured to
// trust, exactly as a caller product signs them. AWS credentials are the
// process's own (credential_mode: ambient). Every box a test creates is
// stopped, and the test waits until it is.

type wsLive struct {
	t      *testing.T
	base   string
	is     *issuer
	signer *wsgranttest.Signer
	fs     string
	role   string
	apA    string
	apB    string
	arn    string
	logs   *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.b.String()
}

// startWSLive runs the server with three environments on the one runtime:
// "ws" (a workspace, credentials for 15 minutes so that a replacement
// happens within a test), "ws-short" (the same with a flush wait of 5 s) and
// "plain" (no workspace).
func startWSLive(t *testing.T) *wsLive {
	t.Helper()

	w := &wsLive{
		t:    t,
		arn:  liveSkip(t, "AGENTBOX_LIVE_WS_RUNTIME_ARN"),
		fs:   os.Getenv("AGENTBOX_LIVE_WS_FILE_SYSTEM"),
		role: os.Getenv("AGENTBOX_LIVE_WS_MOUNT_ROLE"),
		apA:  os.Getenv("AGENTBOX_LIVE_WS_AP_A"),
		apB:  os.Getenv("AGENTBOX_LIVE_WS_AP_B"),
		logs: &syncBuffer{},
	}

	if w.fs == "" || w.role == "" || w.apA == "" || w.apB == "" {
		t.Skip("set AGENTBOX_LIVE_WS_FILE_SYSTEM, _MOUNT_ROLE, _AP_A and _AP_B")
	}

	// What the service logs is part of what is checked: outcomes, and that
	// no secret is in it.
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, w.logs), nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	w.is = newIssuer(t)
	w.signer = wsgranttest.New(t, "https://caller.live.test", "https://agentbox.live.test")

	env := func(name, workspace string) string {
		return fmt.Sprintf(`
  - name: %s
    backend: runtime
    version: "1"
    runtime:
      arn: %q
      qualifier: DEFAULT
      auth: iam
      daemon: boxd
      daemon_port: 8000
      allowed_ports: [8000, %d]
    max_session_ttl: 1h%s
`, name, w.arn, livePreviewPort, workspace)
	}

	workspace := func(extra string) string {
		return fmt.Sprintf(`
    workspace:
      enabled: true
      file_system_id: %s
      mount_role_arn: %s
      credential_duration: 15m
      grant_issuers:
        - {issuer: %q, jwks_uri: %q, audience: %q}%s`,
			w.fs, w.role, w.signer.Issuer, w.signer.URL, w.signer.Audience, extra)
	}

	w.base = startLive(t, w.is, env("ws", workspace(""))+env("ws-short", workspace("\n      flush_timeout: 5s"))+env("plain", ""))

	return w
}

func (w *wsLive) token(sub string) string { return w.is.token(w.t, w.base, sub, "box:use") }

// wsBox is a box as CreateBox, GetBox and ListBoxes show it.
type wsBox struct {
	BoxID     string `json:"boxId"`
	Name      string `json:"name"`
	State     string `json:"state"`
	Workspace *struct {
		Type      string `json:"type"`
		MountPath string `json:"mountPath"`
		Mode      string `json:"mode"`
	} `json:"workspace"`
	IdleTimeout string `json:"idleTimeout"`
}

func (b *wsBox) mounted() bool { return b.Workspace != nil && b.Workspace.MountPath == "/workspace" }

// connectError is the error body of the Connect protocol.
type connectError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// create calls CreateBox over Connect, as a caller product does.
func (w *wsLive) create(token string, body map[string]any) (*wsBox, connectError, time.Duration) {
	w.t.Helper()

	raw, _ := json.Marshal(body)
	begin := time.Now()
	r := call(w.t, http.MethodPost, w.base+"/agentbox.v1.BoxService/CreateBox", token, string(raw))
	took := time.Since(begin)

	if r.status != http.StatusOK {
		var e connectError

		_ = json.Unmarshal(r.body, &e)

		if e.Code == "" {
			w.t.Fatalf("CreateBox: status %d: %s", r.status, r.body)
		}

		return nil, e, took
	}

	var out struct {
		Box wsBox `json:"box"`
	}

	if err := json.Unmarshal(r.body, &out); err != nil || out.Box.BoxID == "" {
		w.t.Fatalf("CreateBox: %s", r.body)
	}

	return &out.Box, connectError{}, took
}

// box creates a box that must exist afterwards, and registers its stop: the
// test waits until the box is stopped, so that nothing is left running.
func (w *wsLive) box(sub, env, name, accessPoint string, extra map[string]any) (*liveBox, *wsBox) {
	w.t.Helper()

	token := w.token(sub)
	body := map[string]any{"environment": env}

	if name != "" {
		body["name"] = name
	}

	if accessPoint != "" {
		body["workspaceGrant"] = w.signer.Grant(w.t, token, w.fs, accessPoint)
	}

	for k, v := range extra {
		body[k] = v
	}

	b, e, took := w.create(token, body)
	if b == nil {
		w.t.Fatalf("CreateBox in %q: %s: %s", env, e.Code, e.Message)
	}

	w.t.Logf("MEASURE create box in %q (grant: %v): %s", env, accessPoint != "", took.Round(time.Millisecond))

	lb := &liveBox{t: w.t, base: w.base, token: token, id: b.BoxID, mint: func() string { return w.token(sub) }}
	w.t.Cleanup(func() { w.stopAndWait(lb) })

	return lb, b
}

func (w *wsLive) get(b *liveBox) *wsBox {
	w.t.Helper()

	r := call(w.t, http.MethodGet, w.base+"/v1/boxes/"+b.id, b.mint(), "")
	if r.status != http.StatusOK {
		w.t.Fatalf("GetBox: status %d: %s", r.status, r.body)
	}

	var out struct {
		Box wsBox `json:"box"`
	}

	_ = json.Unmarshal(r.body, &out)

	return &out.Box
}

// stop calls StopBox and returns the state it answers and how long the call
// took.
func (w *wsLive) stop(b *liveBox) (string, time.Duration) {
	w.t.Helper()

	begin := time.Now()
	r := call(w.t, http.MethodPost, w.base+"/v1/boxes/"+b.id+":stop", b.mint(), "{}")

	if r.status != http.StatusOK {
		w.t.Fatalf("StopBox: status %d: %s", r.status, r.body)
	}

	var out struct {
		Box wsBox `json:"box"`
	}

	_ = json.Unmarshal(r.body, &out)

	return out.Box.State, time.Since(begin)
}

// waitStopped polls until the box is stopped and returns how long that took.
func (w *wsLive) waitStopped(b *liveBox, limit time.Duration) time.Duration {
	w.t.Helper()

	begin := time.Now()

	for time.Since(begin) < limit {
		if w.get(b).State == "BOX_STATE_STOPPED" {
			return time.Since(begin)
		}

		time.Sleep(250 * time.Millisecond)
	}

	w.t.Fatalf("box %s was not stopped within %s", b.id, limit)

	return 0
}

func (w *wsLive) stopAndWait(b *liveBox) {
	if w.get(b).State == "BOX_STATE_STOPPED" {
		return
	}

	w.stop(b)
	w.waitStopped(b, 6*time.Minute)
}

// flushLine finds what the service logged about the flush of a box.
var flushLine = regexp.MustCompile(`msg="box: workspace flush[^"]*" box_id=(\S+) environment=\S+ outcome=(\S+) seconds=(\S+) reason=(\S+)`)

func (w *wsLive) flushOf(b *liveBox) (outcome string, seconds float64, reason string) {
	for _, m := range flushLine.FindAllStringSubmatch(w.logs.String(), -1) {
		if m[1] == b.id {
			seconds, _ = strconv.ParseFloat(m[3], 64)

			return m[2], seconds, m[4]
		}
	}

	return "", 0, ""
}

// noSecretsLogged checks everything the service logged in this test.
func (w *wsLive) noSecretsLogged(more ...string) {
	w.t.Helper()

	logs := w.logs.String()

	for _, pattern := range []string{
		`ASIA[A-Z0-9]{12,}`, `(?i)secretAccessKey`, `(?i)sessionToken`, `(?i)refreshKey`, `eyJ[A-Za-z0-9_-]{20,}\.`,
	} {
		if m := regexp.MustCompile(pattern).FindString(logs); m != "" {
			w.t.Errorf("the log holds what looks like a secret (%s…)", m[:min(len(m), 8)])
		}
	}

	for _, s := range more {
		if s != "" && strings.Contains(logs, s) {
			w.t.Errorf("the log holds a grant or a token")
		}
	}
}

func liveName(prefix string) string { return prefix + "-" + core.NewID()[:12] }

// TestLiveWorkspaceMount: a box created with a grant has the access point
// of the grant at /workspace, as the box user; a second box of the same
// project sees its files at once; a box of another project does not; the
// same environment without a grant is a box on its own disk.
func TestLiveWorkspaceMount(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	w := startWSLive(t)
	file := liveName("live") + ".txt"

	a1, view := w.box("alice", "ws", liveName("a1"), w.apA, nil)
	if !view.mounted() || view.Workspace.Type != "efs" || view.Workspace.Mode != "rw" {
		t.Fatalf("CreateBox does not say the box is mounted: %+v", view)
	}

	if got := w.get(a1); !got.mounted() || got.State != "BOX_STATE_READY" {
		t.Fatalf("GetBox: %+v", got)
	}

	r := call(t, http.MethodGet, w.base+"/v1/boxes", a1.token, "")
	if !strings.Contains(string(r.body), `"mountPath":"/workspace"`) {
		t.Fatalf("ListBoxes does not show the mount: %s", r.body)
	}

	out := a1.mustExec("id -u; stat -f -c %T /workspace; grep -c ' /workspace ' /proc/self/mountinfo; " +
		"echo from-a1 > /workspace/" + file + " && cat /workspace/" + file)
	if !strings.HasPrefix(out, "1000\nnfs\n1\nfrom-a1") {
		t.Fatalf("in the mounted box: %q", out)
	}

	// The box user can neither unmount nor read the credentials.
	deny := a1.exec("umount /workspace; cat /root/.aws/credentials; echo done", 0)
	if !strings.Contains(deny.stderr+deny.stdout, "ermission denied") && !strings.Contains(deny.stderr, "must be superuser") {
		t.Fatalf("the box user was not refused: %q %q", deny.stdout, deny.stderr)
	}

	if got := a1.mustExec("cat /workspace/" + file); got != "from-a1\n" {
		t.Fatalf("after the attempt to unmount: %q", got)
	}

	// The file API of the box works on the mount.
	if wr := a1.write("/workspace/api-"+file, []byte("via the file api")); wr.status != http.StatusOK {
		t.Fatalf("WriteFiles: %d %s", wr.status, wr.body)
	}

	// Another box of the same project, by another principal: the same files.
	a2, view2 := w.box("bob", "ws", liveName("a2"), w.apA, nil)
	if !view2.mounted() {
		t.Fatalf("the second box: %+v", view2)
	}

	if got := a2.mustExec("cat /workspace/" + file + " /workspace/api-" + file); got != "from-a1\nvia the file api" {
		t.Fatalf("the second box of the project reads %q", got)
	}

	a2.mustExec("echo from-a2 >> /workspace/" + file)

	if got := a1.mustExec("cat /workspace/" + file); got != "from-a1\nfrom-a2\n" {
		t.Fatalf("the first box reads %q after the second wrote", got)
	}

	// A box of project b: its own directory, nothing of project a.
	b1, viewB := w.box("alice", "ws", liveName("b1"), w.apB, nil)
	if !viewB.mounted() {
		t.Fatalf("the box of project b: %+v", viewB)
	}

	if got := b1.mustExec("ls -A /workspace; test -e /workspace/" + file + " && echo LEAK || echo absent"); !strings.HasSuffix(got, "absent\n") {
		t.Fatalf("project b sees project a's file: %q", got)
	}

	b1.mustExec("echo from-b > /workspace/b-" + file)

	if got := a1.mustExec("test -e /workspace/b-" + file + " && echo LEAK || echo absent"); got != "absent\n" {
		t.Fatalf("project a sees project b's file: %q", got)
	}

	// Without a grant: a box on its own disk, and it says so.
	p1, viewP := w.box("alice", "ws", liveName("p1"), "", nil)
	if viewP.Workspace != nil {
		t.Fatalf("a box without a grant says it is mounted: %+v", viewP)
	}

	if got := p1.mustExec("stat -f -c %T /workspace; test -e /workspace/" + file + " && echo LEAK || echo absent"); strings.Contains(got, "nfs") || !strings.HasSuffix(got, "absent\n") {
		t.Fatalf("a box without a grant: %q", got)
	}

	// Clean up the files of the test.
	a1.mustExec("rm -f /workspace/" + file + " /workspace/api-" + file)
	b1.mustExec("rm -f /workspace/b-" + file)

	w.noSecretsLogged(a1.token)
}

// TestLiveWorkspaceRefusals: what a caller product is answered when the
// grant is not accepted or the box cannot mount, against the real runtime.
func TestLiveWorkspaceRefusals(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	w := startWSLive(t)
	token, other := w.token("alice"), w.token("bob")
	name := liveName("conv")

	want := func(what string, e connectError, code, word string) {
		t.Helper()

		if e.Code != code || !strings.HasPrefix(e.Message, word+": ") {
			t.Fatalf("%s: %s %q, want %s %s", what, e.Code, e.Message, code, word)
		}

		t.Logf("REFUSAL %s: %s %q", what, e.Code, e.Message)
	}

	_, e, _ := w.create(token, map[string]any{"environment": "plain", "workspaceGrant": w.signer.Grant(t, token, w.fs, w.apA)})
	want("an environment without a workspace", e, "failed_precondition", "workspace_not_enabled")

	stolen := w.signer.Grant(t, token, w.fs, w.apA)
	_, e, _ = w.create(other, map[string]any{"environment": "ws", "workspaceGrant": stolen})
	want("another principal presents the grant", e, "permission_denied", "workspace_grant_binding")

	_, e, _ = w.create(token, map[string]any{"environment": "ws", "workspaceGrant": "aaaa.bbbb.cccc"})
	want("not a grant", e, "invalid_argument", "workspace_grant_invalid")

	// An access point that does not exist: valid as a grant, refused by
	// the file system. The box is not created and nothing is left.
	ghost := w.apA[:strings.LastIndex(w.apA, "/")+1] + "fsap-0123456789abcdef0"
	_, e, took := w.create(token, map[string]any{
		"environment": "ws", "name": name, "workspaceGrant": w.signer.Grant(t, token, w.fs, ghost),
	})
	want("an access point the credentials cannot open", e, "unavailable", "workspace_mount_failed")
	t.Logf("MEASURE refused mount answered in %s", took.Round(time.Millisecond))

	if r := call(t, http.MethodGet, w.base+"/v1/boxes", token, ""); strings.Contains(string(r.body), "boxId") {
		t.Fatalf("a box is left after the failed mount: %s", r.body)
	}

	// The name is free at once: the caller's box without the workspace.
	plain, view := w.box("alice", "ws", name, "", nil)
	if view.Workspace != nil {
		t.Fatalf("the fallback box: %+v", view)
	}

	// A grant for a name whose box has no workspace is refused, not dropped.
	_, e, _ = w.create(token, map[string]any{
		"environment": "ws", "name": name, "workspaceGrant": w.signer.Grant(t, token, w.fs, w.apA),
	})
	want("a grant for the name of a box without a workspace", e, "failed_precondition", "workspace_grant_mismatch")
	w.stopAndWait(plain)

	// One grant, one box; a retry by name returns the box, mounted; another
	// access point under the name is refused.
	name = liveName("conv")
	grant := w.signer.Grant(t, token, w.fs, w.apA)

	first, e, _ := w.create(token, map[string]any{"environment": "ws", "name": name, "workspaceGrant": grant})
	if first == nil || !first.mounted() {
		t.Fatalf("the mounted box: %+v %+v", first, e)
	}

	lb := &liveBox{t: t, base: w.base, token: token, id: first.BoxID, mint: func() string { return w.token("alice") }}
	t.Cleanup(func() { w.stopAndWait(lb) })

	_, e, _ = w.create(token, map[string]any{"environment": "ws", "workspaceGrant": grant})
	want("the same grant for a second box", e, "permission_denied", "workspace_grant_replayed")

	again, e, _ := w.create(token, map[string]any{
		"environment": "ws", "name": name, "workspaceGrant": w.signer.Grant(t, token, w.fs, w.apA),
	})
	if again == nil || again.BoxID != first.BoxID || !again.mounted() {
		t.Fatalf("a retry by name: %+v %+v", again, e)
	}

	_, e, _ = w.create(token, map[string]any{
		"environment": "ws", "name": name, "workspaceGrant": w.signer.Grant(t, token, w.fs, w.apB),
	})
	want("another access point under the name", e, "failed_precondition", "workspace_grant_mismatch")

	w.noSecretsLogged(token, other, stolen, grant)
}

// TestLiveWorkspaceIsolation: the credentials agentbox obtains for one
// access point do not open another. A new session of the runtime is asked,
// by hand, to mount project a with the credentials of project b: the file
// system refuses.
func TestLiveWorkspaceIsolation(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	arn := liveSkip(t, "AGENTBOX_LIVE_WS_RUNTIME_ARN")
	fs, role := os.Getenv("AGENTBOX_LIVE_WS_FILE_SYSTEM"), os.Getenv("AGENTBOX_LIVE_WS_MOUNT_ROLE")
	apA, apB := os.Getenv("AGENTBOX_LIVE_WS_AP_A"), os.Getenv("AGENTBOX_LIVE_WS_AP_B")

	if fs == "" || role == "" || apA == "" || apB == "" {
		t.Skip("set AGENTBOX_LIVE_WS_FILE_SYSTEM, _MOUNT_ROLE, _AP_A and _AP_B")
	}

	ctx := context.Background()
	region := strings.Split(arn, ":")[3]

	ab := &config.Config{AWS: config.AWS{Region: region, CredentialMode: config.CredentialAmbient}}
	ws := config.WorkspaceEnv{Enabled: true, FileSystemID: fs, Region: region, MountRoleARN: role}

	sessions, err := awscreds.New(ctx, ab, nil, discardAudit{})
	if err != nil {
		t.Fatal(err)
	}

	// Exactly what the box service asks for a box of project b.
	creds, err := sessions.Workspace(ctx, "live-test-owner", core.WorkspaceMount{
		RoleARN: role, FileSystemARN: ws.FileSystemARN(), AccessPointARN: apB, Duration: 15 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		t.Fatal(err)
	}

	api := bedrockagentcore.NewFromConfig(awsCfg)
	id := func(arn string) string { return arn[strings.LastIndex(arn, "/")+1:] }

	mount := func(accessPoint string) string {
		session := "box-" + core.NewID()

		payload, _ := json.Marshal(map[string]any{
			"action": "init", "session": session,
			"workspace": map[string]any{
				"type": "efs", "fileSystem": fs, "accessPoint": id(accessPoint), "region": region,
				"credentials": map[string]string{
					"accessKeyId": creds.AccessKeyID, "secretAccessKey": creds.SecretAccessKey,
					"sessionToken": creds.SessionToken,
				},
			},
		})

		out, ierr := api.InvokeAgentRuntime(ctx, &bedrockagentcore.InvokeAgentRuntimeInput{
			AgentRuntimeArn: aws.String(arn), Qualifier: aws.String("DEFAULT"), RuntimeSessionId: aws.String(session),
			ContentType: aws.String("application/json"), Accept: aws.String("application/json"), Payload: payload,
		})
		if ierr != nil {
			t.Fatal(ierr)
		}

		defer func() {
			_, _ = api.StopRuntimeSession(ctx, &bedrockagentcore.StopRuntimeSessionInput{
				AgentRuntimeArn: aws.String(arn), Qualifier: aws.String("DEFAULT"), RuntimeSessionId: aws.String(session),
			})
		}()

		answer, _ := io.ReadAll(io.LimitReader(out.Response, 1<<16))
		_ = out.Response.Close()

		var a struct {
			Status    string `json:"status"`
			Workspace string `json:"workspace"`
			Code      string `json:"code"`
		}

		_ = json.Unmarshal(answer, &a)

		return strings.TrimSpace(a.Status + " " + a.Workspace + a.Code)
	}

	if got := mount(apB); got != "ready mounted" {
		t.Fatalf("project b's credentials on project b's access point: %q", got)
	}

	if got := mount(apA); got != "error workspace_access_denied" {
		t.Fatalf("project b's credentials on project a's access point: %q, want the file system to refuse", got)
	}
}

type discardAudit struct{}

func (discardAudit) Record(context.Context, core.AuditEvent) {}

// writer runs a command whose standard output is a series of numbers and
// follows it while it runs: last is the last number seen.
type writer struct {
	mu   sync.Mutex
	last int64
	done chan struct{}
	raw  string
}

func (wr *writer) seen() int64 {
	wr.mu.Lock()
	defer wr.mu.Unlock()

	return wr.last
}

func (b *liveBox) follow(command string) *writer {
	b.t.Helper()

	raw, _ := json.Marshal(map[string]any{"command": command, "timeout": "900s"})

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		b.base+"/v1/boxes/"+b.id+":executeCommand", bytes.NewReader(raw))
	if err != nil {
		b.t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.token)

	res, err := http.DefaultClient.Do(req) //nolint:bodyclose // closed by the goroutine below
	if err != nil {
		b.t.Fatal(err)
	}

	wr := &writer{done: make(chan struct{})}

	go func() {
		defer close(wr.done)
		defer func() { _ = res.Body.Close() }()

		var pending string

		dec := json.NewDecoder(bufio.NewReader(res.Body))

		for {
			var msg struct {
				Result struct {
					Event struct {
						Stdout string `json:"stdout"`
						Stderr string `json:"stderr"`
					} `json:"event"`
				} `json:"result"`
			}

			if dec.Decode(&msg) != nil {
				return
			}

			pending += msg.Result.Event.Stdout

			for {
				line, rest, ok := strings.Cut(pending, "\n")
				if !ok {
					break
				}

				pending = rest

				if n, perr := strconv.ParseInt(strings.TrimSpace(line), 10, 64); perr == nil {
					wr.mu.Lock()
					wr.last = n
					wr.mu.Unlock()
				}
			}

			if s := msg.Result.Event.Stderr; s != "" {
				wr.mu.Lock()
				wr.raw += s
				wr.mu.Unlock()
			}
		}
	}()

	return wr
}

// The writers. Each holds one descriptor open for its whole life and never
// calls fsync; after every write that returned it prints how much it has
// handed to the kernel so far. What it printed last, as the test received
// it, is the least the file must hold afterwards.
const (
	// fastWriter is one process that writes 1 MiB per write, as fast as
	// the kernel takes it (several times faster than the file system
	// does), up to 8 GiB, and prints the mebibytes handed over after every
	// fourth write. It must be one process with one descriptor: on NFS
	// every close writes the file out, so a loop of short-lived writers
	// would be flushing all the time.
	fastWriter = `exec python3 -u -c 'import os
fd = os.open("/workspace/%s", os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o644)
block = bytes(1 << 20)
total = 0
for i in range(8192):
    total += os.write(fd, block)
    if i %% 4 == 3:
        print(total >> 20)
'`
	// notingWriter is fastWriter for a process nobody listens to: after
	// every 16 writes it adds a line with the mebibytes handed over to a
	// second file, which it keeps open and never syncs either.
	notingWriter = `import os
fd = os.open("/workspace/%[1]s", os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o644)
note = os.open("/workspace/%[1]s.count", os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o644)
block = bytes(1 << 20)
total = 0
for i in range(8192):
    total += os.write(fd, block)
    if i %% 16 == 15:
        os.write(note, b"%%d\n" %% (total >> 20))
`
	// slowWriter writes one line of 64 bytes five times a second and
	// prints lines.
	slowWriter = `exec 3>/workspace/%s; i=0; while :; do printf '%%063d\n' $i >&3 || exit 3; i=$((i+1)); echo $i; sleep 0.2; done`
)

func heavyMiB() int64 {
	if n, err := strconv.ParseInt(os.Getenv("AGENTBOX_LIVE_WS_HEAVY_MIB"), 10, 64); err == nil && n > 0 {
		return n
	}

	return 2000
}

// TestLiveWorkspaceStopFlushes: a box that is stopped in the middle of
// writing loses nothing it had handed to the kernel. StopBox answers at
// once; the flush and the stop follow; another box of the project then
// reads at least what the writer had reported.
func TestLiveWorkspaceStopFlushes(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	w := startWSLive(t)
	reader, _ := w.box("carol", "ws", liveName("reader"), w.apA, nil)

	sizeOf := func(file string) int64 {
		t.Helper()

		// A new open in another box: what the file system holds.
		n, err := strconv.ParseInt(strings.TrimSpace(reader.mustExec("stat -c %s /workspace/"+file)), 10, 64)
		if err != nil {
			t.Fatal(err)
		}

		return n
	}

	run := func(label, env, command string, unit, until int64) {
		t.Helper()

		file := liveName("flush") + ".bin"
		b, view := w.box("alice", env, liveName("writer"), w.apA, nil)

		if !view.mounted() {
			t.Fatalf("%s: the writer's box is not mounted", label)
		}

		wr := b.follow(fmt.Sprintf(command, file))
		begin := time.Now()

		for wr.seen() < until {
			select {
			case <-wr.done:
				t.Fatalf("%s: the writer ended by itself at %d: %s", label, wr.seen(), wr.raw)
			case <-time.After(20 * time.Millisecond):
			}

			if time.Since(begin) > 5*time.Minute {
				t.Fatalf("%s: the writer is too slow: %d", label, wr.seen())
			}
		}

		rate := float64(wr.seen()*unit) / time.Since(begin).Seconds() / (1 << 20)

		state, answered := w.stop(b)
		atStop := wr.seen()
		stopped := w.waitStopped(b, 6*time.Minute)

		<-wr.done

		reported := wr.seen() * unit
		survived := sizeOf(file)
		outcome, seconds, reason := w.flushOf(b)

		t.Logf("MEASURE %s: writer %.1f MiB/s; StopBox answered %q in %s; stopped %s later; flush outcome=%s %.2fs reason=%s; "+
			"writer reported %d bytes when StopBox was called, %d bytes at its end; file holds %d bytes (%+d against the last report)",
			label, rate, state, answered.Round(time.Millisecond), stopped.Round(10*time.Millisecond), outcome, seconds, reason,
			atStop*unit, reported, survived, survived-reported)

		if state != "BOX_STATE_STOPPING" {
			t.Errorf("%s: StopBox answered %s, want the box stopping at once", label, state)
		}

		if answered > 5*time.Second {
			t.Errorf("%s: StopBox took %s; the caller must not wait for the flush", label, answered)
		}

		if env == "ws-short" && outcome != "workspace_flush_timeout" {
			t.Errorf("%s: flush outcome %q, want the wait to run out", label, outcome)
		}

		if env == "ws" {
			if outcome != "flushed" {
				t.Errorf("%s: flush outcome %q", label, outcome)
			}

			if survived < reported {
				t.Errorf("%s: LOSS: the file holds %d bytes, the writer had handed over at least %d", label, survived, reported)
			}
		}

		// The box takes no work while or after it is stopped.
		if r := b.exec("true", 0); r.status == http.StatusOK && r.exited && r.exit == 0 {
			t.Errorf("%s: a command ran in a box that was stopped", label)
		}

		reader.mustExec("rm -f /workspace/" + file)
	}

	run("slow writer", "ws", slowWriter, 64, 60)

	for i := range 3 {
		run(fmt.Sprintf("fast writer %d", i+1), "ws", fastWriter, 1<<20, heavyMiB())
	}

	// A wait that is too short for what the writer has outstanding: the
	// session is stopped anyway, and the service says workspace_flush_timeout.
	if os.Getenv("AGENTBOX_LIVE_WS_TIMEOUT") == "1" {
		run("fast writer, 5 s wait", "ws-short", fastWriter, 1<<20, heavyMiB())
	}

	w.noSecretsLogged()
}

// TestLiveWorkspaceIdleFlushes: a mounted box that agentbox ends as idle is
// flushed first. The box writes without fsync and is left alone.
func TestLiveWorkspaceIdleFlushes(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	w := startWSLive(t)
	file := liveName("idle") + ".bin"

	b, view := w.box("alice", "ws", liveName("idle"), w.apA, map[string]any{"idleTimeout": "45s"})
	if !view.mounted() {
		t.Fatal("not mounted")
	}

	// A process that nobody waits for: it writes at full speed, without
	// fsync, for longer than the idle limit, and notes after every 16 MiB
	// how much it has handed over. The last note that survived is the
	// least the file must hold.
	b.mustExec("cat > /tmp/writer.py <<'PY'\n" + fmt.Sprintf(notingWriter, file) + "PY\n" +
		"nohup python3 /tmp/writer.py >/dev/null 2>&1 & echo started")

	begin := time.Now()
	took := w.waitStopped(b, 5*time.Minute)
	outcome, seconds, reason := w.flushOf(b)

	reader, _ := w.box("carol", "ws", liveName("reader"), w.apA, nil)

	// The last complete line of the note.
	fields := strings.Fields(reader.mustExec(fmt.Sprintf(
		"stat -c %%s /workspace/%[1]s; grep -E '^[0-9]+$' /workspace/%[1]s.count | tail -n 1", file)))
	if len(fields) != 2 {
		t.Fatalf("the file and the writer's note: %q", fields)
	}

	got, _ := strconv.ParseInt(fields[0], 10, 64)
	noted, _ := strconv.ParseInt(fields[1], 10, 64)
	noted <<= 20

	t.Logf("MEASURE idle: box left alone at %s, stopped %s later; flush outcome=%s %.2fs reason=%s; "+
		"the writer noted %d bytes, file holds %d (%+d)",
		begin.Format(time.TimeOnly), took.Round(time.Second), outcome, seconds, reason, noted, got, got-noted)

	if outcome != "flushed" || reason != "idle" || noted == 0 || got < noted {
		t.Errorf("idle path: outcome %q, reason %q, the file holds %d bytes, the writer noted %d", outcome, reason, got, noted)
	}

	reader.mustExec(fmt.Sprintf("rm -f /workspace/%[1]s /workspace/%[1]s.count", file))
	w.noSecretsLogged()
}

// TestLiveWorkspaceRefresh: the credentials of a mounted box are replaced
// while it runs. With credentials of 15 minutes the first replacement is
// due after 7.5; with AGENTBOX_LIVE_LONG=1 the test goes on until the first
// credentials have expired and checks that the box still reads and writes.
func TestLiveWorkspaceRefresh(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	w := startWSLive(t)

	b, view := w.box("alice", "ws", liveName("refresh"), w.apA, map[string]any{"idleTimeout": "780s"})
	if !view.mounted() {
		t.Fatal("not mounted")
	}

	file := liveName("refresh") + ".txt"
	begin := time.Now()
	replaced := func() int {
		return strings.Count(w.logs.String(), `msg="box: workspace credentials replaced" box_id=`+b.id)
	}

	use := func() {
		t.Helper()

		b.token = b.mint()
		if got := b.mustExec("date +%s >> /workspace/" + file + " && wc -l < /workspace/" + file); strings.TrimSpace(got) == "" {
			t.Fatalf("the box does not read and write: %q", got)
		}
	}

	limit := 9 * time.Minute
	if os.Getenv("AGENTBOX_LIVE_LONG") == "1" {
		limit = 20 * time.Minute
	}

	for time.Since(begin) < limit {
		use()
		time.Sleep(30 * time.Second)

		if replaced() >= 1 && limit < 10*time.Minute {
			break
		}
	}

	n := replaced()
	t.Logf("MEASURE refresh: %d replacement(s) in %s", n, time.Since(begin).Round(time.Second))

	if n < 1 {
		t.Fatalf("the credentials were not replaced in %s", limit)
	}

	if limit > 10*time.Minute && n < 2 {
		t.Errorf("%d replacements in %s, want one every 7.5 minutes", n, limit)
	}

	// After the replacement (and, in the long run, after the first
	// credentials expired at 15 minutes): the mount still works, also for a
	// file opened anew.
	use()
	b.mustExec("dd if=/dev/zero of=/workspace/" + file + ".bin bs=1M count=32 conv=fsync status=none && rm -f /workspace/" + file + " /workspace/" + file + ".bin")

	w.noSecretsLogged()
}

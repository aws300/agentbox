package app_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/ti/common-go/grpcmux"

	"github.com/aws300/agentbox/backend/internal/app"
	"github.com/aws300/agentbox/backend/internal/config"
)

// The live tests of custom environments run the real server against real
// Amazon Bedrock AgentCore Runtime v2 resources. They are skipped unless
// AGENTBOX_LIVE=1 and the ARN of a runtime is given:
//
//	AGENTBOX_LIVE_RUNTIME_ARN   a runtime built from images/base (with
//	                            python3), allowedPorts 8000 and 8081, IAM
//	                            inbound authentication. Optional:
//	AGENTBOX_LIVE_RUNTIME_IDLE  the runtime's idleRuntimeSessionTimeout in
//	                            seconds; when set, the tests that wait for an
//	                            idle session to be reaped run too.
//	AGENTBOX_LIVE_LONG=1        run the command that lasts 150 s.
//	AGENTBOX_LIVE_IDENTITY=1    the runtime allows the identity header
//	                            (pass_identity).
//	AGENTBOX_LIVE_BLENDER_ARN   a runtime built from images/blender,
//	                            allowedPorts 8000 and 8081.
//	AGENTBOX_LIVE_BLENDER_PNG   where to save the rendered image.
//
// AWS credentials are the process's own (credential_mode: ambient). Every box
// a test creates is stopped when the test ends.

const (
	liveSandboxDomain = "boxes.test"
	// liveSandboxSuffix is the other form of sandbox host names: one label
	// in front of a parent domain.
	liveSandboxSuffix = "-abx.boxes.test"
	livePreviewPort   = 8081
)

const livePolicy = `
permit (principal,
        action in [Action::"box:create", Action::"box:stop", Action::"box:exec", Action::"box:files",
                   Action::"box:shell", Action::"box:port"],
        resource);
`

// liveRuntimeEnv is one environment entry of agentbox.yaml.
func liveRuntimeEnv(name, arn, daemon string, passIdentity bool) string {
	if daemon == "command" {
		return fmt.Sprintf(`
  - name: %s
    backend: runtime
    version: "1"
    runtime: {arn: %q, qualifier: DEFAULT, auth: iam, daemon: command}
    max_session_ttl: 1h
`, name, arn)
	}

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
      ports: [%d]
      pass_identity: %v
    max_session_ttl: 1h
`, name, arn, livePreviewPort, livePreviewPort, passIdentity)
}

// startLive runs the server with the given environments and returns its base
// URL.
func startLive(t *testing.T, is *issuer, environments string) string {
	t.Helper()

	return startLiveWith(t, is, environments, fmt.Sprintf("sandbox_domain: %q", liveSandboxDomain))
}

// startLiveWith is startLive with the given sandbox host setting, one line of
// the server section.
func startLiveWith(t *testing.T, is *issuer, environments, sandbox string) string {
	t.Helper()

	httpAddr := freeAddr(t)
	base := "http://" + strings.Replace(httpAddr, "127.0.0.1", "localhost", 1)

	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-west-2"
	}

	ab, err := config.Parse(fmt.Appendf(nil, `
server:
  public_url: %q
  %s
issuers:
  - name: local
    issuer: %q
    discovery: %q
    algorithms: [ES256]
    max_token_ttl: 1h
    access_token: {typ: [at+jwt], absent: [at_hash, cnf.jkt]}
    partition: [project_id]
    owner: {subject: sub, actor: act.sub}
    principal_kinds:
      user: {absent: [act]}
      delegated: {equals: {act.kind: agent}, required: [act.sub]}
    aws_tags: {Project: project_id}
policy: {inline: %q}
relay: {dev_key: true, algorithm: RS256}
aws: {region: %q, credential_mode: ambient}
environments:%s
quotas: {max_boxes: 10}
`, base, sandbox, is.URL, is.URL+"/.well-known/openid-configuration", livePolicy, region, environments))
	if err != nil {
		t.Fatal(err)
	}

	cfg := app.DefaultConfig()

	gs, err := app.New(context.Background(), &cfg, ab,
		grpcmux.WithHTTPAddr(httpAddr), grpcmux.WithGrpcAddr(freeAddr(t)), grpcmux.WithMetricsAddr(freeAddr(t)))
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = gs.Run() }()

	for range 100 {
		res, err := http.Get(base + "/healthz") //nolint:noctx // a probe in a test
		if err == nil {
			_ = res.Body.Close()

			if res.StatusCode == http.StatusOK {
				return base
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatal("the server did not become healthy")

	return ""
}

// liveBox drives one box over REST as one principal.
type liveBox struct {
	t     *testing.T
	base  string
	token string
	// mint signs a new access token of the same principal; the tests that
	// wait outlive one token.
	mint func() string
	id   string
	// tail is what follows <port>-<box id> in the host name of a port:
	// "." and the sandbox domain (the default) or the sandbox suffix.
	tail string
}

// portHost is the host name of the box's preview port.
func (b *liveBox) portHost() string {
	tail := b.tail
	if tail == "" {
		tail = "." + liveSandboxDomain
	}

	return fmt.Sprintf("%d-%s%s", livePreviewPort, b.id, tail)
}

// createLiveBox creates a box and registers its stop.
func createLiveBox(t *testing.T, base, token, env, name string) *liveBox {
	t.Helper()

	begin := time.Now()

	r := call(t, http.MethodPost, base+"/v1/boxes", token, fmt.Sprintf(`{"environment":%q,"name":%q}`, env, name))
	if r.status != http.StatusOK {
		t.Fatalf("create %s: status %d: %s", env, r.status, r.body)
	}

	var created struct {
		Box struct {
			BoxID string `json:"boxId"`
		} `json:"box"`
	}

	err := json.Unmarshal(r.body, &created)
	if err != nil || created.Box.BoxID == "" {
		t.Fatalf("create %s: %s", env, r.body)
	}

	t.Logf("MEASURE create box in %q: %s", env, time.Since(begin).Round(time.Millisecond))

	b := &liveBox{t: t, base: base, token: token, id: created.Box.BoxID}

	t.Cleanup(func() {
		if b.mint != nil {
			b.token = b.mint()
		}

		r := call(t, http.MethodPost, base+"/v1/boxes/"+b.id+":stop", b.token, "{}")
		if r.status != http.StatusOK {
			t.Errorf("stop %s: status %d: %s", b.id, r.status, r.body)
		}
	})

	return b
}

// execResult is a finished command.
type execResult struct {
	status   int
	stdout   string
	stderr   string
	exit     int
	exitErr  string
	exited   bool
	raw      string
	firstOut time.Duration // when the first output arrived
	total    time.Duration
}

// exec runs a command and reads the stream of events to its end.
func (b *liveBox) exec(command string, timeout time.Duration) execResult {
	b.t.Helper()

	body := map[string]any{"command": command}
	if timeout > 0 {
		body["timeout"] = fmt.Sprintf("%ds", int(timeout.Seconds()))
	}

	raw, _ := json.Marshal(body)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		b.base+"/v1/boxes/"+b.id+":executeCommand", bytes.NewReader(raw))
	if err != nil {
		b.t.Fatal(err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.token)

	begin := time.Now()

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}

	defer func() { _ = res.Body.Close() }()

	out := execResult{status: res.StatusCode}

	var all bytes.Buffer

	dec := json.NewDecoder(io.TeeReader(res.Body, &all))

	for {
		var msg struct {
			Result struct {
				Event struct {
					Stdout string `json:"stdout"`
					Stderr string `json:"stderr"`
					Exit   *struct {
						ExitCode int    `json:"exitCode"`
						Error    string `json:"error"`
					} `json:"exit"`
				} `json:"event"`
			} `json:"result"`
		}

		if dec.Decode(&msg) != nil {
			break
		}

		ev := msg.Result.Event
		if (ev.Stdout != "" || ev.Stderr != "") && out.firstOut == 0 {
			out.firstOut = time.Since(begin)
		}

		out.stdout += ev.Stdout
		out.stderr += ev.Stderr

		if ev.Exit != nil {
			out.exited, out.exit, out.exitErr = true, ev.Exit.ExitCode, ev.Exit.Error
		}
	}

	_, _ = io.Copy(&all, res.Body)
	out.raw = all.String()
	out.total = time.Since(begin)

	return out
}

// mustExec runs a command that must exit 0 and returns its standard output.
func (b *liveBox) mustExec(command string) string {
	b.t.Helper()

	r := b.exec(command, 0)
	if r.status != http.StatusOK || !r.exited || r.exit != 0 {
		b.t.Fatalf("%q: status %d, exit %d (%v) %q, stderr %q, raw %s",
			command, r.status, r.exit, r.exited, r.exitErr, r.stderr, r.raw)
	}

	return r.stdout
}

func (b *liveBox) write(path string, data []byte) reply {
	b.t.Helper()

	raw, _ := json.Marshal(map[string]any{"files": []map[string]any{{"path": path, "data": data}}})

	return call(b.t, http.MethodPost, b.base+"/v1/boxes/"+b.id+"/files:write", b.token, string(raw))
}

func (b *liveBox) read(path string) ([]byte, reply) {
	b.t.Helper()

	raw, _ := json.Marshal(map[string]any{"paths": []string{path}})

	r := call(b.t, http.MethodPost, b.base+"/v1/boxes/"+b.id+"/files:read", b.token, string(raw))
	if r.status != http.StatusOK {
		return nil, r
	}

	var out struct {
		Files []struct {
			Text string `json:"text"`
			Data []byte `json:"data"`
		} `json:"files"`
	}

	err := json.Unmarshal(r.body, &out)
	if err != nil || len(out.Files) != 1 {
		b.t.Fatalf("read %s: %.300s", path, r.body)
	}

	if out.Files[0].Data != nil {
		return out.Files[0].Data, r
	}

	return []byte(out.Files[0].Text), r
}

func (b *liveBox) list(path string) string {
	b.t.Helper()

	r := call(b.t, http.MethodGet, b.base+"/v1/boxes/"+b.id+"/files?path="+url.QueryEscape(path), b.token, "")
	if r.status != http.StatusOK {
		b.t.Fatalf("list %s: status %d: %s", path, r.status, r.body)
	}

	return string(r.body)
}

// ticketURL issues a one-time ticket and returns the address it is for.
func (b *liveBox) ticketURL(purpose string, port int) *url.URL {
	b.t.Helper()

	r := call(b.t, http.MethodPost, b.base+"/v1/boxes/"+b.id+":ticket", b.token,
		fmt.Sprintf(`{"purpose":%q,"port":%d}`, purpose, port))
	if r.status != http.StatusOK {
		b.t.Fatalf("ticket: status %d: %s", r.status, r.body)
	}

	var out struct {
		URL string `json:"url"`
	}

	_ = json.Unmarshal(r.body, &out)

	u, err := url.Parse(out.URL)
	if err != nil || u.Query().Get("ticket") == "" {
		b.t.Fatalf("ticket: no usable address in the answer")
	}

	return u
}

// common covers what both daemon modes must do alike.
func (b *liveBox) common(env, name, other string) {
	t := b.t
	t.Helper()

	// A named creation is idempotent; another principal sees nothing.
	again := call(t, http.MethodPost, b.base+"/v1/boxes", b.token, fmt.Sprintf(`{"environment":%q,"name":%q}`, env, name))
	if again.status != http.StatusOK || !bytes.Contains(again.body, []byte(b.id)) {
		t.Errorf("the same name must return the same box: status %d: %s", again.status, again.body)
	}

	for _, r := range []reply{
		call(t, http.MethodGet, b.base+"/v1/boxes/"+b.id, other, ""),
		call(t, http.MethodPost, b.base+"/v1/boxes/"+b.id+":executeCommand", other, `{"command":"id"}`),
		call(t, http.MethodPost, b.base+"/v1/boxes/"+b.id+":stop", other, "{}"),
	} {
		if r.status != http.StatusNotFound {
			t.Errorf("another principal must get 404: status %d: %s", r.status, r.body)
		}
	}

	// Output, exit code, working directory, user.
	r := b.exec(`echo out-$((40+2)); echo err-1 >&2; exit 7`, 0)
	if !r.exited || r.exit != 7 || !strings.Contains(r.stdout, "out-42") || !strings.Contains(r.stderr, "err-1") {
		t.Errorf("exec: %+v", r)
	}

	t.Logf("MEASURE first command round trip: %s", r.total.Round(time.Millisecond))
	t.Logf("box: %s", strings.TrimSpace(b.mustExec(`echo "pwd=$(pwd) user=$(id -un) uid=$(id -u) arch=$(uname -m) kernel=$(uname -r) cpus=$(nproc) mem_kb=$(awk '/MemTotal/{print $2}' /proc/meminfo)"; df -k /workspace | tail -1`)))

	// A command that outlives its timeout is ended and reported.
	r = b.exec(`echo started; sleep 30; echo not-reached`, 3*time.Second)
	if !r.exited || r.exitErr == "" || strings.Contains(r.stdout, "not-reached") || r.total > 20*time.Second {
		t.Errorf("timeout: %+v", r)
	}

	t.Logf("timeout: exit %d %q after %s", r.exit, r.exitErr, r.total.Round(time.Millisecond))

	// Output arrives while the command runs.
	r = b.exec(`for i in 1 2 3 4; do echo tick-$i; sleep 1; done`, 0)
	if !r.exited || r.exit != 0 || !strings.Contains(r.stdout, "tick-4") {
		t.Errorf("stream: %+v", r)
	}

	t.Logf("MEASURE streaming: first output after %s, end after %s", r.firstOut.Round(time.Millisecond), r.total.Round(time.Millisecond))

	if r.firstOut > 3*time.Second {
		t.Errorf("output is not streamed: first output after %s of %s", r.firstOut, r.total)
	}

	// Files: text, a binary file of a few MB, list, remove, a missing file.
	if w := b.write("notes/hello.txt", []byte("hello box\n")); w.status != http.StatusOK {
		t.Fatalf("write text: status %d: %s", w.status, w.body)
	}

	if got, rr := b.read("notes/hello.txt"); string(got) != "hello box\n" {
		t.Errorf("read text: status %d: %q", rr.status, got)
	}

	blob := make([]byte, 3<<20)
	_, _ = rand.Read(blob)
	sum := sha256.Sum256(blob)

	begin := time.Now()

	if w := b.write("data/blob.bin", blob); w.status != http.StatusOK {
		t.Fatalf("write binary: status %d: %.300s", w.status, w.body)
	}

	wrote := time.Since(begin)

	if got := strings.Fields(b.mustExec(`sha256sum data/blob.bin`)); len(got) == 0 || got[0] != fmt.Sprintf("%x", sum) {
		t.Errorf("the binary file arrived changed: %v", got)
	}

	begin = time.Now()

	got, rr := b.read("data/blob.bin")
	if !bytes.Equal(got, blob) {
		t.Errorf("read binary: status %d, %d bytes: %.200s", rr.status, len(got), rr.body)
	}

	t.Logf("MEASURE 3 MiB binary file: write %s, read %s", wrote.Round(time.Millisecond), time.Since(begin).Round(time.Millisecond))

	if l := b.list("data"); !strings.Contains(l, "blob.bin") || !strings.Contains(l, "3145728") {
		t.Errorf("list: %s", l)
	}

	if l := b.list("."); !strings.Contains(l, "notes") || !strings.Contains(l, `"directory":true`) {
		t.Errorf("list root: %s", l)
	}

	rm := call(t, http.MethodPost, b.base+"/v1/boxes/"+b.id+"/files:remove", b.token, `{"paths":["data/blob.bin","notes"]}`)
	if rm.status != http.StatusOK {
		t.Errorf("remove: status %d: %s", rm.status, rm.body)
	}

	if _, rr := b.read("data/blob.bin"); rr.status != http.StatusNotFound {
		t.Errorf("a removed file must be 404: status %d: %s", rr.status, rr.body)
	}

	if l := b.list("."); strings.Contains(l, "notes") {
		t.Errorf("list after remove: %s", l)
	}
}

// long runs a command of 150 s and checks that the box is the same box
// afterwards (architecture §12 item 8).
func (b *liveBox) long() {
	t := b.t
	t.Helper()

	b.token = b.mint()
	b.mustExec(`echo before > /tmp/long-marker`)

	r := b.exec(`for i in $(seq 1 15); do sleep 10; echo t=$((i*10)); done; echo finished`, 5*time.Minute)
	if !r.exited || r.exit != 0 || !strings.Contains(r.stdout, "finished") {
		t.Errorf("long command: status %d exited=%v exit=%d %q: stdout %q raw tail %.300s",
			r.status, r.exited, r.exit, r.exitErr, r.stdout, r.raw)
	}

	t.Logf("MEASURE long command: %s, output %d bytes", r.total.Round(time.Second), len(r.stdout))

	b.token = b.mint()

	if got := strings.TrimSpace(b.mustExec(`cat /tmp/long-marker`)); got != "before" {
		t.Errorf("the session was replaced during the long command: %q", got)
	}
}

// idleGone waits past the runtime's idle timeout and checks that the box is
// then reported as ended, not silently replaced by an empty one.
func (b *liveBox) idleGone(idle time.Duration) {
	t := b.t
	t.Helper()

	b.mustExec(`echo here > /tmp/idle-marker`)
	t.Logf("waiting %s for the idle session to be reaped", idle+45*time.Second)
	time.Sleep(idle + 45*time.Second)

	b.token = b.mint()

	r := b.exec(`cat /tmp/idle-marker`, 0)
	t.Logf("after the idle timeout: status %d exited=%v exit=%d stdout %q raw %.300s", r.status, r.exited, r.exit, r.stdout, r.raw)

	if strings.Contains(r.stdout, "here") {
		t.Errorf("the session survived %s without requests; is the runtime's idle timeout %s?", idle+45*time.Second, idle)

		return
	}

	// AgentCore starts a new, empty session under the same address. The
	// box must be reported as ended, never continued in that session.
	if r.exited || r.status == http.StatusOK {
		t.Errorf("a command ran in the session that replaced the box's")
	}

	g := call(t, http.MethodGet, b.base+"/v1/boxes/"+b.id, b.token, "")
	if !bytes.Contains(g.body, []byte("BOX_STATE_STOPPED")) {
		t.Errorf("box after its session was reaped: status %d: %s", g.status, g.body)
	}
}

func liveSkip(t *testing.T, arnVar string) string {
	t.Helper()

	if os.Getenv("AGENTBOX_LIVE") != "1" {
		t.Skip("set AGENTBOX_LIVE=1 to run against real AgentCore Runtime v2 resources")
	}

	arn := os.Getenv(arnVar)
	if arn == "" {
		t.Skipf("set %s to the ARN of the runtime", arnVar)
	}

	return arn
}

func liveIdle() time.Duration {
	var seconds int

	_, _ = fmt.Sscanf(os.Getenv("AGENTBOX_LIVE_RUNTIME_IDLE"), "%d", &seconds)

	return time.Duration(seconds) * time.Second
}

// TestLiveRuntimeCommand covers a custom environment whose image has no
// daemon agentbox talks to: everything goes through InvokeAgentRuntimeCommand.
func TestLiveRuntimeCommand(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	arn := liveSkip(t, "AGENTBOX_LIVE_RUNTIME_ARN")
	is := newIssuer(t)
	base := startLive(t, is, liveRuntimeEnv("tools-command", arn, "command", false))

	alice := is.token(t, base, "alice", "box:use")
	bob := is.token(t, base, "bob", "box:use")
	name := fmt.Sprintf("cmd-%d", time.Now().Unix())

	b := createLiveBox(t, base, alice, "tools-command", name)
	b.mint = func() string { return is.token(t, base, "alice", "box:use") }
	b.common("tools-command", name, bob)

	// No shell and no ports in this mode.
	if r := call(t, http.MethodPost, base+"/v1/boxes/"+b.id+":ticket", alice, `{"purpose":"BOX_TICKET_PURPOSE_SHELL"}`); r.status == http.StatusOK {
		t.Errorf("a shell ticket was issued in command mode: %s", r.body)
	}

	if os.Getenv("AGENTBOX_LIVE_LONG") == "1" {
		b.long()
	}

	if idle := liveIdle(); idle > 0 {
		b.idleGone(idle)
	}
}

// TestLiveRuntimeBoxd covers a custom environment with the boxd daemon: the
// session endpoint, the interactive shell and a declared port.
func TestLiveRuntimeBoxd(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	arn := liveSkip(t, "AGENTBOX_LIVE_RUNTIME_ARN")
	is := newIssuer(t)
	identity := os.Getenv("AGENTBOX_LIVE_IDENTITY") == "1"
	base := startLive(t, is, liveRuntimeEnv("tools", arn, "boxd", false)+liveRuntimeEnv("tools-identity", arn, "boxd", true))

	alice := is.token(t, base, "alice", "box:use")
	bob := is.token(t, base, "bob", "box:use")
	name := fmt.Sprintf("boxd-%d", time.Now().Unix())

	b := createLiveBox(t, base, alice, "tools", name)
	b.mint = func() string { return is.token(t, base, "alice", "box:use") }
	b.common("tools", name, bob)

	t.Run("shell", func(t *testing.T) { //nolint:paralleltest // shares the box
		liveShell(t, b, bob)
	})

	t.Run("port", func(t *testing.T) { //nolint:paralleltest // shares the box
		livePort(t, b, bob)
	})

	t.Run("sizes", func(t *testing.T) { //nolint:paralleltest // shares the box
		liveSizes(t, b)
	})

	t.Run("identity", func(t *testing.T) { //nolint:paralleltest // its own box
		if !identity {
			t.Skip("set AGENTBOX_LIVE_IDENTITY=1 when the runtime allows the identity header")
		}

		ib := createLiveBox(t, base, alice, "tools-identity", "")

		token := strings.TrimSpace(ib.mustExec(`printf %s "${AGENTBOX_IDENTITY_TOKEN:-}" | wc -c; printf %s "${AGENTBOX_IDENTITY_TOKEN:-}" | cut -d. -f2`))
		lines := strings.Fields(token)

		if len(lines) != 2 || lines[0] == "0" {
			t.Fatalf("the identity token did not reach the box: %q", token)
		}

		claims, _ := base64.RawURLEncoding.DecodeString(lines[1])
		if !bytes.Contains(claims, []byte(arn)) {
			t.Errorf("the identity token is not for the runtime: %s", claims)
		}

		// A box without pass_identity holds no token.
		if got := strings.TrimSpace(b.mustExec(`printf %s "${AGENTBOX_IDENTITY_TOKEN:-}" | wc -c`)); got != "0" {
			t.Errorf("a box without pass_identity holds a token of %s bytes", got)
		}
	})

	if os.Getenv("AGENTBOX_LIVE_LONG") == "1" {
		t.Run("long", func(t *testing.T) { //nolint:paralleltest // shares the box
			lb := *b
			lb.t = t
			lb.long()
		})
	}

	if idle := liveIdle(); idle > 0 {
		t.Run("idle", func(t *testing.T) { //nolint:paralleltest // shares the box
			lb := *b
			lb.t = t
			lb.idleGone(idle)
		})
	}
}

// TestLiveRuntimeSandboxSuffix serves a port of a box under the suffix form
// of sandbox host names, <port>-<box id>-abx.<parent>.
func TestLiveRuntimeSandboxSuffix(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	arn := liveSkip(t, "AGENTBOX_LIVE_RUNTIME_ARN")
	is := newIssuer(t)
	base := startLiveWith(t, is, liveRuntimeEnv("tools", arn, "boxd", false),
		fmt.Sprintf("sandbox_suffix: %q", liveSandboxSuffix))

	alice := is.token(t, base, "alice", "box:use")
	bob := is.token(t, base, "bob", "box:use")

	b := createLiveBox(t, base, alice, "tools", "")
	b.tail = liveSandboxSuffix

	livePort(t, b, bob)

	// The dot form is not served when the suffix form is configured.
	b.tail = "." + strings.TrimPrefix(liveSandboxSuffix, "-abx.")

	res, err := b.portRequest(http.MethodGet, "/hello", alice, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	_ = res.Body.Close()

	if res.StatusCode == http.StatusOK {
		t.Errorf("the dot form of the host reached the box")
	}
}

// liveShell opens the interactive shell through agentbox's WebSocket proxy,
// once with a one-time ticket and once with a bearer token.
func liveShell(t *testing.T, b *liveBox, other string) {
	t.Helper()

	wsBase := "ws" + strings.TrimPrefix(b.base, "http")

	session := func(t *testing.T, address string, header http.Header) {
		t.Helper()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		begin := time.Now()

		//nolint:bodyclose // Dial closes the response body
		conn, res, err := websocket.Dial(ctx, address, &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			status := 0
			if res != nil {
				status = res.StatusCode
			}

			t.Fatalf("shell handshake: status %d: %v", status, err)
		}

		defer func() { _ = conn.CloseNow() }()

		t.Logf("MEASURE shell handshake: %s", time.Since(begin).Round(time.Millisecond))

		err = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":132,"rows":43}`))
		if err != nil {
			t.Fatal(err)
		}

		err = conn.Write(ctx, websocket.MessageBinary, []byte("echo shell-$((6*7)) size=$(stty size); exit\n"))
		if err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer

		for {
			_, data, rerr := conn.Read(ctx)
			if rerr != nil {
				if websocket.CloseStatus(rerr) != websocket.StatusNormalClosure {
					t.Errorf("the shell did not end with a normal closure: %v", rerr)
				}

				break
			}

			out.Write(data)
		}

		if !strings.Contains(out.String(), "shell-42") || !strings.Contains(out.String(), "size=43 132") {
			t.Errorf("shell output: %q", out.String())
		}
	}

	t.Run("ticket", func(t *testing.T) { //nolint:paralleltest // shares the box
		u := b.ticketURL("BOX_TICKET_PURPOSE_SHELL", 0)
		address := wsBase + u.Path + "?" + u.RawQuery

		session(t, address, nil)

		// A ticket is spent by its first use.
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		//nolint:bodyclose // Dial closes the response body
		conn, res, err := websocket.Dial(ctx, address, nil)
		if err == nil {
			_ = conn.CloseNow()

			t.Fatal("a spent ticket opened a shell")
		}

		if res == nil || res.StatusCode != http.StatusUnauthorized {
			t.Errorf("a spent ticket: %v", err)
		}
	})

	t.Run("bearer", func(t *testing.T) { //nolint:paralleltest // shares the box
		session(t, wsBase+"/v1/boxes/"+b.id+"/shell", http.Header{"Authorization": {"Bearer " + b.token}})

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		//nolint:bodyclose // Dial closes the response body
		conn, res, err := websocket.Dial(ctx, wsBase+"/v1/boxes/"+b.id+"/shell",
			&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + other}}})
		if err == nil {
			_ = conn.CloseNow()

			t.Fatal("another principal opened the shell")
		}

		if res == nil || res.StatusCode != http.StatusNotFound {
			t.Errorf("another principal: %v", err)
		}
	})
}

// portRequest sends a request to the local server as if it had arrived on
// the sandbox domain address of the box's preview port.
func (b *liveBox) portRequest(method, path, token string, body io.Reader, header http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), method, b.base+path, body)
	if err != nil {
		return nil, err
	}

	req.Host = b.portHost()

	for k, v := range header {
		req.Header[k] = v
	}

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	return client.Do(req) //nolint:wrapcheck // a test helper
}

const livePortServer = `
import http.server, json, sys, time

class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def log_message(self, *a): pass
    def do_GET(self):
        if self.path.startswith("/sse"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Connection", "close")
            self.end_headers()
            for i in range(4):
                self.wfile.write(("data: tick-%d\n\n" % i).encode()); self.wfile.flush(); time.sleep(1)
            self.close_connection = True
            return
        body = json.dumps({"path": self.path, "headers": dict(self.headers)}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Set-Cookie", "app=1; Path=/")
        self.send_header("Set-Cookie", "wide=1; Domain=boxes.test; Path=/")
        self.end_headers()
        self.wfile.write(body)
    def do_POST(self):
        got = 0
        chunked = "chunked" in (self.headers.get("Transfer-Encoding") or "")
        if chunked:
            while True:
                size = int(self.rfile.readline().split(b";")[0].strip() or b"0", 16)
                if size == 0:
                    self.rfile.readline()
                    break
                left = size
                while left:
                    left -= len(self.rfile.read(min(1 << 20, left)))
                self.rfile.readline()
                got += size
        else:
            n = int(self.headers.get("Content-Length") or 0)
            while got < n:
                chunk = self.rfile.read(min(1 << 20, n - got))
                if not chunk: break
                got += len(chunk)
        body = json.dumps({"received": got, "chunked": chunked}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

http.server.ThreadingHTTPServer(("0.0.0.0", int(sys.argv[1])), H).serve_forever()
`

// livePort starts a small web server on the declared port inside the box and
// reaches it through the sandbox domain handler.
func livePort(t *testing.T, b *liveBox, other string) {
	t.Helper()

	if w := b.write("server.py", []byte(livePortServer)); w.status != http.StatusOK {
		t.Fatalf("write the server: status %d: %s", w.status, w.body)
	}

	// The server must outlive the command that starts it.
	b.mustExec(fmt.Sprintf(`nohup python3 server.py %d > /tmp/server.log 2>&1 &`, livePreviewPort))

	if r := b.exec(fmt.Sprintf(`for i in $(seq 1 20); do curl -fsS -o /dev/null http://127.0.0.1:%d/ready && exit 0; sleep 0.5; done; ps -ef; cat /tmp/server.log; exit 1`, livePreviewPort), 0); r.exit != 0 {
		t.Fatalf("the server in the box did not start: %s %s", r.stdout, r.stderr)
	}

	// With a bearer token.
	res, err := b.portRequest(http.MethodGet, "/hello?x=1", b.token, nil, http.Header{"X-App-Header": {"kept"}, "Cookie": {"mine=1"}})
	if err != nil {
		t.Fatal(err)
	}

	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()

	if res.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"/hello?x=1"`)) {
		t.Fatalf("port with a bearer token: status %d: %s", res.StatusCode, body)
	}

	t.Logf("what the application in the box received: %s", body)

	lower := strings.ToLower(string(body))
	for _, leak := range []string{"authorization", "x-amz-security-token", "x-amz-date", strings.ToLower(b.token)} {
		if strings.Contains(lower, leak) {
			t.Errorf("the application received %q", leak)
		}
	}

	if !strings.Contains(lower, "x-app-header") {
		t.Errorf("an application header did not reach the application")
	}

	cookies := strings.Join(res.Header.Values("Set-Cookie"), "; ")
	if !strings.Contains(cookies, "app=1") || strings.Contains(cookies, "wide=1") {
		t.Errorf("cookies of the application: %q", cookies)
	}

	// Without credentials, as another principal, on an undeclared port and
	// on the main domain.
	if res, err = b.portRequest(http.MethodGet, "/", "", nil, nil); err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Errorf("no credentials: %v %v", res, err)
	}

	if res, err = b.portRequest(http.MethodGet, "/", other, nil, nil); err != nil || res.StatusCode != http.StatusNotFound {
		t.Errorf("another principal: %v %v", res, err)
	}

	// With a one-time ticket: a redirect that sets the session cookie, then
	// the cookie alone.
	u := b.ticketURL("BOX_TICKET_PURPOSE_PORT", livePreviewPort)
	if u.Host != b.portHost() || u.Scheme != "https" {
		t.Errorf("port address %s://%s, want host %s", u.Scheme, u.Host, b.portHost())
	}

	// Hosts that only resemble the address of the port are not served.
	for _, host := range []string{
		b.portHost() + ".evil.example", "x" + b.portHost(), b.portHost() + ".", "0" + b.portHost(),
		strings.Replace(b.portHost(), b.id, b.id[:31], 1),
	} {
		req, rerr := http.NewRequestWithContext(context.Background(), http.MethodGet, b.base+"/hello", nil)
		if rerr != nil {
			t.Fatal(rerr)
		}

		req.Host = host
		req.Header.Set("Authorization", "Bearer "+b.token)

		hres, herr := http.DefaultClient.Do(req)
		if herr != nil {
			t.Fatal(herr)
		}

		hbody, _ := io.ReadAll(hres.Body)
		_ = hres.Body.Close()

		if hres.StatusCode == http.StatusOK || bytes.Contains(hbody, []byte(`"/hello"`)) {
			t.Errorf("host %q reached the box: status %d", host, hres.StatusCode)
		}
	}

	// The same host in upper case is the same host.
	res, err = b.portRequest(http.MethodGet, "/hello", b.token, nil, nil)
	if err == nil {
		_ = res.Body.Close()
	}

	upper, uerr := http.NewRequestWithContext(context.Background(), http.MethodGet, b.base+"/hello", nil)
	if uerr != nil {
		t.Fatal(uerr)
	}

	upper.Host = strings.ToUpper(b.portHost())
	upper.Header.Set("Authorization", "Bearer "+b.token)

	if ures, uerr := http.DefaultClient.Do(upper); uerr != nil || ures.StatusCode != http.StatusOK {
		t.Errorf("the host in upper case: %v %v", ures, uerr)
	} else {
		_ = ures.Body.Close()
	}

	res, err = b.portRequest(http.MethodGet, "/page?"+u.RawQuery, "", nil, nil)
	if err != nil || res.StatusCode != http.StatusSeeOther || strings.Contains(res.Header.Get("Location"), "ticket") {
		t.Fatalf("ticket exchange: %v %v", res, err)
	}

	var session string

	for _, c := range res.Cookies() {
		if strings.HasPrefix(c.Name, "__Host-") {
			session = c.Name + "=" + c.Value
		}
	}

	res, err = b.portRequest(http.MethodGet, "/page", "", nil, http.Header{"Cookie": {session + "; mine=2"}})
	if err != nil {
		t.Fatal(err)
	}

	body, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()

	if res.StatusCode != http.StatusOK || bytes.Contains(body, []byte("__Host-")) || !bytes.Contains(body, []byte("mine=2")) {
		t.Errorf("port with the session cookie: status %d: %s", res.StatusCode, body)
	}

	// A server-sent event stream arrives as it is produced.
	begin := time.Now()

	res, err = b.portRequest(http.MethodGet, "/sse", b.token, nil, nil)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("sse: %v %v", res, err)
	}

	var first time.Duration

	sc := bufio.NewScanner(res.Body)
	ticks := 0

	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data: tick-") {
			if ticks == 0 {
				first = time.Since(begin)
			}

			ticks++
		}
	}

	_ = res.Body.Close()

	t.Logf("MEASURE server-sent events through the port proxy: %d events, first after %s, last after %s",
		ticks, first.Round(time.Millisecond), time.Since(begin).Round(time.Millisecond))

	if ticks != 4 || first > 2500*time.Millisecond {
		t.Errorf("the stream was buffered or cut: %d events, first after %s", ticks, first)
	}

	// Uploads through the port proxy (architecture §12 item 16), of known
	// and of unknown length.
	for _, mb := range []int{1, 32, -8} {
		begin = time.Now()

		var upload io.Reader = io.LimitReader(zeros{}, int64(mb)<<20)
		if mb < 0 {
			upload = struct{ io.Reader }{io.LimitReader(zeros{}, int64(-mb)<<20)}
		}

		req, rerr := http.NewRequestWithContext(context.Background(), http.MethodPost, b.base+"/upload", upload)
		if rerr != nil {
			t.Fatal(rerr)
		}

		if mb > 0 {
			req.ContentLength = int64(mb) << 20
		}

		req.Host = b.portHost()
		req.Header.Set("Authorization", "Bearer "+b.token)
		req.Header.Set("Content-Type", "application/octet-stream")

		res, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("port upload %d MiB: %v", mb, err)

			continue
		}

		body, _ = io.ReadAll(res.Body)
		_ = res.Body.Close()

		t.Logf("MEASURE port upload %d MiB (negative: unknown length): status %d %s %s in %s", mb, res.StatusCode,
			res.Header.Get("X-Amzn-Bedrock-AgentCore-Runtime-Error"), bytes.TrimSpace(body), time.Since(begin).Round(time.Millisecond))

		want := mb
		if mb < 0 {
			want = -mb
		}

		if res.StatusCode != http.StatusOK || !bytes.Contains(body, fmt.Appendf(nil, `"received": %d,`, want<<20)) {
			t.Errorf("port upload %d MiB: status %d: %s", mb, res.StatusCode, body)
		}
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)

	return len(p), nil
}

// liveSizes measures how large a file passes through the session endpoint in
// one request (architecture §12 item 16).
func liveSizes(t *testing.T, b *liveBox) {
	t.Helper()

	for _, mb := range []int{16, 40} {
		data := make([]byte, mb<<20)
		_, _ = rand.Read(data[:1<<20]) // not all zeros, cheap to make

		begin := time.Now()
		w := b.write("big.bin", data)
		wrote := time.Since(begin)

		if w.status != http.StatusOK {
			t.Logf("MEASURE file of %d MiB: write status %d: %.200s", mb, w.status, w.body)

			continue
		}

		begin = time.Now()
		got, r := b.read("big.bin")

		t.Logf("MEASURE file of %d MiB: write %s, read %s (status %d, equal %v)", mb,
			wrote.Round(time.Millisecond), time.Since(begin).Round(time.Millisecond), r.status, bytes.Equal(got, data))
	}

	// A lot of output in one command.
	r := b.exec(`head -c 20000000 /dev/zero | base64 | wc -c; head -c 6000000 /dev/urandom | base64`, 0)
	t.Logf("MEASURE 8 MB of output: status %d exit %d, %d bytes in %s", r.status, r.exit, len(r.stdout), r.total.Round(time.Millisecond))

	if !r.exited || r.exit != 0 || len(r.stdout) < 8_000_000 {
		t.Errorf("large output: exited=%v exit=%d %q, %d bytes", r.exited, r.exit, r.exitErr, len(r.stdout))
	}

	_ = call(t, http.MethodPost, b.base+"/v1/boxes/"+b.id+"/files:remove", b.token, `{"paths":["big.bin"]}`)

	// Commands at the same time: each is one stream through the session
	// endpoint.
	const parallel = 16

	begin := time.Now()
	done := make(chan execResult, parallel)

	for i := range parallel {
		go func() { done <- b.exec(fmt.Sprintf(`sleep 3; echo done-%d`, i), 0) }()
	}

	failed := 0

	for range parallel {
		if r := <-done; !r.exited || r.exit != 0 || !strings.Contains(r.stdout, "done-") {
			failed++

			t.Logf("concurrent command: status %d: %.200s", r.status, r.raw)
		}
	}

	t.Logf("MEASURE %d concurrent commands of 3 s: %s, %d failed", parallel, time.Since(begin).Round(time.Millisecond), failed)

	if failed > 0 {
		t.Errorf("%d of %d concurrent commands failed", failed, parallel)
	}
}

const liveBlenderScript = `
import bpy, sys, time

out = sys.argv[sys.argv.index("--") + 1]
bpy.ops.wm.read_factory_settings(use_empty=True)
scene = bpy.context.scene

bpy.ops.mesh.primitive_plane_add(size=20)
bpy.ops.mesh.primitive_monkey_add(location=(0, 0, 1))
monkey = bpy.context.object
bpy.ops.object.shade_smooth()
mat = bpy.data.materials.new("orange")
mat.diffuse_color = (0.9, 0.35, 0.05, 1)
mat.use_nodes = True
bsdf = mat.node_tree.nodes.get("Principled BSDF")
if bsdf:
    bsdf.inputs["Base Color"].default_value = (0.9, 0.35, 0.05, 1)
monkey.data.materials.append(mat)

bpy.ops.object.light_add(type="AREA", location=(3, -3, 5))
bpy.context.object.data.energy = 800
bpy.context.object.data.size = 4
bpy.ops.object.camera_add(location=(4.6, -4.6, 3.4))
scene.camera = bpy.context.object
target = bpy.data.objects.new("target", None)
target.location = (0, 0, 0.9)
scene.collection.objects.link(target)
aim = scene.camera.constraints.new("TRACK_TO")
aim.target = target
aim.track_axis = "TRACK_NEGATIVE_Z"
aim.up_axis = "UP_Y"

world = bpy.data.worlds.new("world")
world.color = (0.05, 0.07, 0.1)
scene.world = world

scene.render.engine = "CYCLES"
scene.cycles.device = "CPU"
scene.cycles.samples = 16
scene.cycles.use_denoising = False
scene.render.resolution_x = 640
scene.render.resolution_y = 360
scene.render.resolution_percentage = 100
scene.render.image_settings.file_format = "PNG"
scene.render.filepath = out

begin = time.time()
bpy.ops.render.render(write_still=True)
print("RENDER_SECONDS=%.2f THREADS=%d" % (time.time() - begin, scene.render.threads))
`

// TestLiveBlender renders an image with Blender in a box of the Blender
// environment and reads it back as a binary file.
func TestLiveBlender(t *testing.T) { //nolint:paralleltest // one server, shared process-wide shutdown hooks
	arn := liveSkip(t, "AGENTBOX_LIVE_BLENDER_ARN")
	is := newIssuer(t)
	base := startLive(t, is, liveRuntimeEnv("blender", arn, "boxd", false))

	alice := is.token(t, base, "alice", "box:use")
	b := createLiveBox(t, base, alice, "blender", fmt.Sprintf("render-%d", time.Now().Unix()))

	begin := time.Now()
	version := b.mustExec(`blender --version | head -1`)
	t.Logf("MEASURE first blender start: %s: %s", time.Since(begin).Round(time.Millisecond), strings.TrimSpace(version))
	t.Logf("box: %s", strings.TrimSpace(b.mustExec(`echo "cpus=$(nproc) mem_kb=$(awk '/MemTotal/{print $2}' /proc/meminfo)"`)))

	if w := b.write("scene.py", []byte(liveBlenderScript)); w.status != http.StatusOK {
		t.Fatalf("write the script: status %d: %s", w.status, w.body)
	}

	for i := range 2 {
		begin = time.Now()

		r := b.exec(`blender -b --factory-startup -P scene.py -- /workspace/out.png 2>&1 | tail -15`, 10*time.Minute)
		if !r.exited || r.exit != 0 || !strings.Contains(r.stdout, "RENDER_SECONDS=") {
			t.Fatalf("render: status %d exit %d %q: %s", r.status, r.exit, r.exitErr, r.raw)
		}

		line := r.stdout[strings.Index(r.stdout, "RENDER_SECONDS="):]
		t.Logf("MEASURE render %d (640x360, Cycles CPU, 16 samples): command %s, %s", i+1,
			time.Since(begin).Round(time.Millisecond), strings.TrimSpace(line))
	}

	data, r := b.read("out.png")
	if r.status != http.StatusOK {
		t.Fatalf("read the image: status %d: %.300s", r.status, r.body)
	}

	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("the rendered file is not a PNG image: %v", err)
	}

	if size := img.Bounds().Size(); size.X != 640 || size.Y != 360 {
		t.Errorf("image size %v", size)
	}

	// Not one flat colour.
	seen := map[string]bool{}

	for y := 0; y < 360; y += 12 {
		for x := 0; x < 640; x += 16 {
			r, g, bl, _ := img.At(x, y).RGBA()
			seen[fmt.Sprintf("%d-%d-%d", r>>12, g>>12, bl>>12)] = true
		}
	}

	if len(seen) < 8 {
		t.Errorf("the image has only %d distinct colours", len(seen))
	}

	t.Logf("image: %d bytes, %d distinct colours sampled", len(data), len(seen))

	if path := os.Getenv("AGENTBOX_LIVE_BLENDER_PNG"); path != "" {
		err = os.WriteFile(path, data, 0o644) //nolint:gosec // an image for a person to look at
		if err != nil {
			t.Error(err)
		}
	}
}

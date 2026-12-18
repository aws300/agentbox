package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

const (
	testARN      = "arn:aws:bedrock-agentcore:eu-central-1:111122223333:runtime/tools-abc"
	testEndpoint = "https://sess-0a1b2c.runtime.example.test"
)

func testAWS() aws.Config {
	return aws.Config{
		Region: "us-west-2",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "secret", SessionToken: "session-token"}, nil
		}),
	}
}

func testEnv(daemon string) *config.Environment {
	return &config.Environment{
		Name:    "tools",
		Backend: config.BackendRuntime,
		Runtime: config.RuntimeEnv{
			ARN:          testARN,
			Qualifier:    "DEFAULT",
			Daemon:       daemon,
			DaemonPort:   8000,
			AllowedPorts: []int{8000, 8081},
			Ports:        []int{8081},
		},
	}
}

func testSession(env *config.Environment) box.Session {
	p := coretest.Principal("a")

	return box.Session{
		AWS:       testAWS(),
		Env:       env,
		Record:    &core.Record{ID: core.NewID(), Kind: core.RecordBox, OwnerKey: p.OwnerKey},
		Principal: p,
	}
}

// fakeAgentCore stands in for the AgentCore data plane. With shell set,
// commands really run, in a local shell.
type fakeAgentCore struct {
	mu       sync.Mutex
	endpoint string
	shell    bool
	err      error

	invokes []target
	// payloads are the bodies of the invocations; answer, when set, makes
	// the image's answer from one.
	payloads [][]byte
	answer   func(payload []byte) []byte
	commands []string
	timeouts []time.Duration
	stops    []string
	stopErr  error
	// script answers a command when shell is false.
	script func(command string, output func(stdout, stderr string)) (int, bool, error)
}

func (f *fakeAgentCore) factory() func(context.Context, box.Session, *Backend) (agentCore, error) {
	return func(context.Context, box.Session, *Backend) (agentCore, error) { return f, nil }
}

func (f *fakeAgentCore) invoke(_ context.Context, t target, payload []byte) (string, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.invokes = append(f.invokes, t)
	f.payloads = append(f.payloads, bytes.Clone(payload))

	var answer []byte
	if f.answer != nil {
		answer = f.answer(payload)
	}

	return f.endpoint, answer, f.err
}

func (f *fakeAgentCore) command(
	ctx context.Context, _ target, command string, timeout time.Duration, output func(stdout, stderr string),
) (int, bool, error) {
	f.mu.Lock()
	f.commands = append(f.commands, command)
	f.timeouts = append(f.timeouts, timeout)
	err, script := f.err, f.script
	f.mu.Unlock()

	if err != nil {
		return 0, false, err
	}

	if !f.shell {
		return script(command, output)
	}

	// The command field is a shell command line.
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)

	var stdout, stderr bytes.Buffer

	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	runErr := cmd.Run()

	if stdout.Len() > 0 {
		output(stdout.String(), "")
	}

	if stderr.Len() > 0 {
		output("", stderr.String())
	}

	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return exitErr.ExitCode(), false, nil
	}

	return 0, false, runErr
}

func (f *fakeAgentCore) stop(_ context.Context, t target, clientToken string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.stops = append(f.stops, t.sessionID+" "+clientToken)

	return f.stopErr
}

func requireBash(t *testing.T) {
	t.Helper()

	for _, bin := range []string{"/bin/bash", "/bin/sh"} {
		if _, err := os.Stat(bin); err != nil {
			t.Skipf("%s is not available", bin)
		}
	}

	if _, err := exec.LookPath("base64"); err != nil {
		t.Skip("base64 is not available")
	}
}

// seen is one request as the session endpoint received it.
type seen struct {
	Host   string
	Method string
	Path   string
	Header http.Header
}

// fakeEndpoint is a session endpoint with a daemon behind it. Requests reach
// it through redirect, which is the Backend's transport in tests.
type fakeEndpoint struct {
	t      *testing.T
	server *httptest.Server

	mu       sync.Mutex
	requests []seen
	files    map[string][]byte
	// gone makes the proxy answer 404 SessionNotFound.
	gone bool
	// shellIdle, when set, closes a shell that received no message for that
	// long; shellIgnored are the text frames a shell received that boxd
	// does not act on.
	shellIdle    time.Duration
	shellIgnored []string
	// replaced makes the daemon answer as the one of a new session that
	// AgentCore started under the same address: never initialised.
	replaced bool
	// notReady counts health checks answered 502 PortNotReachable.
	notReady int
	// inits are the bodies of POST /init; oldDaemon makes the daemon one
	// that has no /init.
	inits     []string
	oldDaemon bool
	// code, when set, is POST /code of the daemon (code_test.go); a daemon
	// without it is one older than 0.8.0.
	code http.HandlerFunc
}

func newFakeEndpoint(t *testing.T) *fakeEndpoint {
	t.Helper()

	f := &fakeEndpoint{t: t, files: map[string][]byte{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)

	return f
}

// RoundTrip records the request as sent and delivers it to the test server,
// whatever host it names.
func (f *fakeEndpoint) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.requests = append(f.requests, seen{Host: req.URL.Host, Method: req.Method, Path: req.URL.Path, Header: req.Header.Clone()})
	f.mu.Unlock()

	out := req.Clone(req.Context())
	out.URL.Scheme = "http"
	out.URL.Host = strings.TrimPrefix(f.server.URL, "http://")
	out.Host = req.URL.Host

	return http.DefaultTransport.RoundTrip(out)
}

func (f *fakeEndpoint) last() seen {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.requests[len(f.requests)-1]
}

func (f *fakeEndpoint) all() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]seen(nil), f.requests...)
}

func (f *fakeEndpoint) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	gone := f.gone
	notReady := false

	if r.URL.Path == "/health" && f.notReady > 0 {
		f.notReady--
		notReady = true
	}
	f.mu.Unlock()

	switch {
	case gone:
		w.Header().Set(errorHeader, "SessionNotFound")
		w.WriteHeader(http.StatusNotFound)

		return
	case notReady:
		w.Header().Set(errorHeader, "PortNotReachable")
		w.WriteHeader(http.StatusBadGateway)

		return
	}

	// A declared application port: echo what arrived.
	if strings.HasPrefix(r.Host, "8081--") {
		f.serveApp(w, r)

		return
	}

	// The daemon answers only for the session it was initialised with.
	f.mu.Lock()
	replaced := f.replaced
	f.mu.Unlock()

	if named := r.Header.Get(sessionHeader); replaced || !strings.HasPrefix(named, "box-") {
		w.Header().Set(daemonErrorHeader, sessionMismatch)
		w.WriteHeader(http.StatusGone)

		return
	}

	switch r.URL.Path {
	case "/health":
		w.WriteHeader(http.StatusNoContent)
	case "/process.Process/Start":
		f.serveStart(w, r)
	case "/files":
		f.serveFiles(w, r)
	case "/filesystem.Filesystem/ListDir":
		f.serveList(w, r)
	case "/filesystem.Filesystem/Remove":
		f.serveRemove(w, r)
	case "/shell":
		f.serveShell(w, r)
	case "/code":
		f.mu.Lock()
		code := f.code
		f.mu.Unlock()

		if code == nil {
			http.NotFound(w, r)

			return
		}

		code(w, r)
	case "/init":
		body, _ := io.ReadAll(r.Body)

		f.mu.Lock()
		old := f.oldDaemon
		f.inits = append(f.inits, string(body))
		f.mu.Unlock()

		if old {
			http.NotFound(w, r)

			return
		}

		w.WriteHeader(http.StatusNoContent)
	default:
		if !f.serveInput(w, r) { // stdin_test.go
			http.NotFound(w, r)
		}
	}
}

func (f *fakeEndpoint) serveApp(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "" {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}

		defer func() { _ = conn.CloseNow() }()

		typ, data, err := conn.Read(r.Context())
		if err == nil {
			_ = conn.Write(r.Context(), typ, append([]byte("echo:"), data...))
		}

		_ = conn.Close(websocket.StatusNormalClosure, "")

		return
	}

	body, _ := io.ReadAll(r.Body)

	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("Set-Cookie", "app=1")
	_, _ = w.Write([]byte("app " + r.Method + " " + r.URL.RequestURI() + " " + string(body)))
}

func writeEnvelope(w io.Writer, flags byte, v any) {
	raw, _ := json.Marshal(v)

	head := make([]byte, 5)
	head[0] = flags
	binary.BigEndian.PutUint32(head[1:], uint32(len(raw)))

	_, _ = w.Write(head)
	_, _ = w.Write(raw)
}

// serveStart answers like boxd: a start event, the data events of a few
// canned commands, an end event, and the end of the stream.
func (f *fakeEndpoint) serveStart(w http.ResponseWriter, r *http.Request) {
	var head [5]byte

	_, _ = io.ReadFull(r.Body, head[:])

	var req struct {
		Process struct {
			Cmd  string   `json:"cmd"`
			Args []string `json:"args"`
			Cwd  string   `json:"cwd"`
		} `json:"process"`
		Stdin *bool `json:"stdin"`
	}

	_ = json.NewDecoder(r.Body).Decode(&req)

	w.Header().Set("Content-Type", "application/connect+json")
	w.WriteHeader(http.StatusOK)

	event := func(v map[string]any) { writeEnvelope(w, 0, map[string]any{"event": v}) }
	command := strings.Join(req.Process.Args, " ")

	event(map[string]any{"start": map[string]any{"pid": 7}})

	switch {
	case strings.Contains(command, "feed"):
		f.serveFed(w, req.Stdin != nil && *req.Stdin) // stdin_test.go

		return
	case strings.Contains(command, "timeout-in-stream"):
		writeEnvelope(w, 2, map[string]any{"error": map[string]any{"code": "deadline_exceeded", "message": "late"}})

		return
	case strings.Contains(command, "cut"):
		return // the stream ends without an end event
	case strings.Contains(command, "fail"):
		event(map[string]any{"data": map[string]any{"stderr": []byte("boom\n")}})
		event(map[string]any{"end": map[string]any{"exitCode": 3, "exited": true, "status": "exit status 3"}})
	default:
		event(map[string]any{"data": map[string]any{"stdout": []byte(req.Process.Cmd + " " + command + " in " + req.Process.Cwd + "\n")}})
		event(map[string]any{"keepalive": map[string]any{}})
		event(map[string]any{"data": map[string]any{"stdout": []byte{0xff, 0x00}}})
		event(map[string]any{"end": map[string]any{"exited": true, "status": "exited"}})
	}

	writeEnvelope(w, 2, map[string]any{})
}

func (f *fakeEndpoint) serveFiles(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")

	f.mu.Lock()
	defer f.mu.Unlock()

	if strings.Contains(path, "..") {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":400,"message":"path is outside the workspace"}`))

		return
	}

	if r.Method == http.MethodPost {
		data, _ := io.ReadAll(r.Body)
		f.files[path] = data

		_, _ = w.Write([]byte(`[{"path":"` + path + `","name":"x","type":"file"}]`))

		return
	}

	data, ok := f.files[path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":404,"message":"no such file or directory"}`))

		return
	}

	_, _ = w.Write(data)
}

func (f *fakeEndpoint) serveList(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}

	_ = json.NewDecoder(r.Body).Decode(&req)

	w.Header().Set("Content-Type", "application/json")

	if req.Path == "missing" {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"not_found","message":"no such file or directory"}`))

		return
	}

	_, _ = w.Write([]byte(`{"entries":[
		{"name":"a.txt","type":"FILE_TYPE_FILE","path":"/workspace/a.txt","size":"12"},
		{"name":"sub","type":"FILE_TYPE_DIRECTORY","path":"/workspace/sub","size":"4096"}]}`))
}

func (f *fakeEndpoint) serveRemove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}

	_ = json.NewDecoder(r.Body).Decode(&req)

	f.mu.Lock()
	defer f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")

	if _, ok := f.files[req.Path]; !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"not_found","message":"no such file or directory"}`))

		return
	}

	delete(f.files, req.Path)

	_, _ = w.Write([]byte(`{}`))
}

// serveShell is a terminal that echoes input and reports resizes.
func (f *fakeEndpoint) serveShell(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}

	defer func() { _ = conn.CloseNow() }()

	ctx := r.Context()
	_ = conn.Write(ctx, websocket.MessageBinary, []byte("size "+r.URL.Query().Get("cols")+"x"+r.URL.Query().Get("rows")+"\n"))

	f.mu.Lock()
	idle := f.shellIdle
	f.mu.Unlock()

	// The session endpoint of AgentCore: a WebSocket that carried no message
	// for a while is closed, and closed normally.
	var quiet *time.Timer
	if idle > 0 {
		quiet = time.AfterFunc(idle, func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
		defer quiet.Stop()
	}

	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			return
		}

		if quiet != nil {
			quiet.Reset(idle)
		}

		// boxd acts on no text frame but a resize.
		if typ == websocket.MessageText && !strings.Contains(string(data), `"resize"`) {
			f.mu.Lock()
			f.shellIgnored = append(f.shellIgnored, string(data))
			f.mu.Unlock()

			continue
		}

		if typ == websocket.MessageText {
			_ = conn.Write(ctx, websocket.MessageBinary, append([]byte("control "), data...))

			continue
		}

		if string(data) == "exit\n" {
			_ = conn.Close(websocket.StatusNormalClosure, "the shell exited")

			return
		}

		_ = conn.Write(ctx, websocket.MessageBinary, data)
	}
}

// newBoxd returns a backend in boxd mode wired to a fake AgentCore and a
// fake session endpoint, and a started session.
func newBoxd(t *testing.T, mutate func(*config.Environment)) (*Backend, *fakeAgentCore, *fakeEndpoint, box.Session, *coretest.Relay) {
	t.Helper()

	ep := newFakeEndpoint(t)
	ac := &fakeAgentCore{endpoint: testEndpoint}
	relay := &coretest.Relay{}

	b, _ := New(relay, WithTransport(ep), WithReadyWait(5*time.Second)).(*Backend)
	b.agentCore = ac.factory()

	env := testEnv(daemonBoxd)
	if mutate != nil {
		mutate(env)
	}

	s := testSession(env)
	b.Prepare(env, s.Record)

	return b, ac, ep, s, relay
}

func collect(events *[]box.Event) func(box.Event) {
	return func(ev box.Event) { *events = append(*events, ev) }
}

func outputOf(events []box.Event) (stdout, stderr string, exit *box.Exit) {
	for _, ev := range events {
		stdout += ev.Stdout
		stderr += ev.Stderr

		if ev.Exit != nil {
			exit = ev.Exit
		}
	}

	return stdout, stderr, exit
}

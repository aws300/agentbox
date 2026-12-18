package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

const daemonHost = "8000--sess-0a1b2c.runtime.example.test"

// assertSigned checks that a request was signed for the session endpoint
// with the principal's AWS session, for the runtime's region.
func assertSigned(t *testing.T, r seen) {
	t.Helper()

	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDTEST/") ||
		!strings.Contains(auth, "/eu-central-1/bedrock-agentcore/aws4_request") {
		t.Fatalf("%s %s: Authorization %q", r.Method, r.Path, auth)
	}

	if r.Header.Get("X-Amz-Security-Token") != "session-token" || r.Header.Get("X-Amz-Date") == "" {
		t.Fatalf("%s %s: missing signing headers: %v", r.Method, r.Path, r.Header)
	}

	// Bodies are streamed: the payload is not part of the signature.
	if r.Header.Get("X-Amz-Content-Sha256") != "" {
		t.Fatalf("%s %s: unexpected payload hash header", r.Method, r.Path)
	}
}

func TestBoxdStartRecordsTheSessionEndpoint(t *testing.T) {
	t.Parallel()

	b, ac, ep, s, _ := newBoxd(t, nil)
	ep.notReady = 2 // the daemon needs a moment

	if err := b.Start(t.Context(), s); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if got := s.Record.Downstream[keyEndpoint]; got != testEndpoint {
		t.Fatalf("recorded endpoint %q", got)
	}

	if len(ac.invokes) != 1 || ac.invokes[0].arn != testARN || ac.invokes[0].qualifier != "DEFAULT" ||
		ac.invokes[0].sessionID != s.Record.Downstream[keySessionID] {
		t.Fatalf("invokes = %+v", ac.invokes)
	}

	reqs := ep.all()
	if len(reqs) != 3 {
		t.Fatalf("health checks = %d, want 3", len(reqs))
	}

	for _, r := range reqs {
		// The address is the returned host with the port prefix; the id
		// in it is AWS's, not the runtime session id.
		if r.Host != daemonHost || r.Path != "/health" {
			t.Fatalf("request to %s%s", r.Host, r.Path)
		}

		assertSigned(t, r)
	}

	// Repeating Start is safe and keeps the box.
	if err := b.Start(t.Context(), s); err != nil {
		t.Fatalf("second Start: %v", err)
	}

	if exists, err := b.Probe(t.Context(), s); err != nil || !exists {
		t.Fatalf("Probe = %v, %v", exists, err)
	}
}

func TestBoxdStartFailures(t *testing.T) {
	t.Parallel()

	// A runtime without allowedPorts returns no endpoint: a definite
	// failure, and the session is ended.
	b, ac, _, s, _ := newBoxd(t, nil)
	ac.endpoint = ""

	if err := b.Start(t.Context(), s); !core.IsCode(err, core.CodeUnsupported) {
		t.Fatalf("no endpoint: %v", err)
	}

	if len(ac.stops) != 1 {
		t.Fatalf("stops = %v", ac.stops)
	}

	// An endpoint that is not https is refused.
	ac.endpoint = "http://sess.example.test"

	if err := b.Start(t.Context(), s); !core.IsCode(err, core.CodeInternal) {
		t.Fatalf("http endpoint: %v", err)
	}

	// A daemon that never answers leaves the result unknown.
	b, _, ep, s, _ := newBoxd(t, nil)
	b.readyWait = 0
	ep.notReady = 100

	if err := b.Start(t.Context(), s); !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("daemon not ready: %v", err)
	}

	// An unknown result of the invocation too.
	b, ac, _, s, _ = newBoxd(t, nil)
	ac.err = context.DeadlineExceeded

	if err := b.Start(t.Context(), s); !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("invoke timeout: %v", err)
	}
}

func TestBoxdExecute(t *testing.T) {
	t.Parallel()

	b, _, ep, s, _ := newBoxd(t, func(env *config.Environment) { env.Runtime.Workdir = "/data" })
	if err := b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	var events []box.Event

	err := b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "make test", Timeout: 2 * time.Minute}, collect(&events))
	if err != nil {
		t.Fatal(err)
	}

	stdout, _, exit := outputOf(events)
	if stdout != "/bin/bash -c make test in /data\n\xff\x00" || exit == nil || exit.Code != 0 || exit.Error != "" {
		t.Fatalf("stdout %q exit %+v", stdout, exit)
	}

	if events[len(events)-1].Exit == nil {
		t.Fatal("the exit is not the last event")
	}

	r := ep.last()
	if r.Path != "/process.Process/Start" || r.Header.Get("Connect-Timeout-Ms") != "120000" ||
		r.Header.Get("Content-Type") != "application/connect+json" {
		t.Fatalf("request %+v", r)
	}

	assertSigned(t, r)

	// A box holds no token unless the environment asks for it.
	if r.Header.Get(IdentityHeader) != "" {
		t.Fatal("the identity header was sent without pass_identity")
	}

	events = nil

	err = b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "fail"}, collect(&events))
	if _, stderr, exit := outputOf(events); err != nil || stderr != "boom\n" || exit.Code != 3 {
		t.Fatalf("failing command: %v %+v", err, events)
	}

	if got := ep.last().Header.Get("Connect-Timeout-Ms"); got != "300000" {
		t.Fatalf("default timeout %q", got)
	}

	events = nil

	err = b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "timeout-in-stream"}, collect(&events))
	if _, _, exit := outputOf(events); err != nil || exit == nil || exit.Error != "timed out" {
		t.Fatalf("timeout: %v %+v", err, events)
	}

	// A stream that ends without an exit is an unknown result, not a
	// success, and is not sent again.
	before := len(ep.all())

	err = b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "cut"}, func(box.Event) {})
	if !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("cut stream: %v", err)
	}

	if len(ep.all()) != before+1 {
		t.Fatal("the command was replayed")
	}
}

func TestBoxdFiles(t *testing.T) {
	t.Parallel()

	b, _, ep, s, _ := newBoxd(t, nil)
	if err := b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	blob := []byte{0, 1, 2, 0xff, 0xfe}

	err := b.WriteFiles(ctx, s, []box.File{{Path: "a.txt", Text: "text"}, {Path: "dir/b.bin", Data: blob, Binary: true}})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}

	assertSigned(t, ep.last())

	got, err := b.ReadFiles(ctx, s, []string{"a.txt", "dir/b.bin"})
	if err != nil {
		t.Fatalf("ReadFiles: %v", err)
	}

	if got[0].Text != "text" || got[0].Binary || !got[1].Binary || !bytes.Equal(got[1].Data, blob) {
		t.Fatalf("files = %+v", got)
	}

	if _, err = b.ReadFiles(ctx, s, []string{"missing"}); !core.IsCode(err, core.CodeNotFound) {
		t.Fatalf("missing: %v", err)
	}

	// The daemon's refusal of a path outside the workspace is the caller's
	// error.
	if err = b.WriteFiles(ctx, s, []box.File{{Path: "../etc/passwd", Text: "x"}}); !core.IsCode(err, core.CodeInvalid) {
		t.Fatalf("traversal: %v", err)
	}

	list, err := b.ListFiles(ctx, s, ".")
	if err != nil || len(list) != 2 || list[0].Path != "/workspace/a.txt" || list[0].Size != 12 || !list[1].Directory {
		t.Fatalf("list = %+v, %v", list, err)
	}

	if _, err = b.ListFiles(ctx, s, "missing"); !core.IsCode(err, core.CodeNotFound) {
		t.Fatalf("missing directory: %v", err)
	}

	if err = b.RemoveFiles(ctx, s, []string{"a.txt", "never-existed"}); err != nil {
		t.Fatalf("RemoveFiles: %v", err)
	}

	if _, err = b.ReadFiles(ctx, s, []string{"a.txt"}); !core.IsCode(err, core.CodeNotFound) {
		t.Fatalf("after remove: %v", err)
	}
}

func TestBoxdSessionGone(t *testing.T) {
	t.Parallel()

	b, ac, ep, s, _ := newBoxd(t, nil)
	if err := b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	invokes := len(ac.invokes)
	ep.gone = true

	err := b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "ls"}, func(box.Event) {})
	if !errors.Is(err, box.ErrSessionGone) {
		t.Fatalf("exec: %v", err)
	}

	if _, err = b.ReadFiles(t.Context(), s, []string{"a"}); !errors.Is(err, box.ErrSessionGone) {
		t.Fatalf("read: %v", err)
	}

	if _, err = b.Shell(t.Context(), s, box.TermSize{}); !errors.Is(err, box.ErrSessionGone) {
		t.Fatalf("shell: %v", err)
	}

	exists, err := b.Probe(t.Context(), s)
	if err != nil || exists {
		t.Fatalf("Probe = %v, %v", exists, err)
	}

	// Looking at a session that is gone must not create a new one.
	if len(ac.invokes) != invokes {
		t.Fatal("a gone session was re-created")
	}

	// Stopping a session that no longer exists is not an error.
	ac.stopErr = &notFoundError{}

	if err = b.Stop(t.Context(), s); err != nil {
		t.Fatalf("Stop of a gone session: %v", err)
	}
}

// AgentCore answers a request to the address of an ended session with a new,
// empty session. Its daemon was never initialised: the box is gone, not
// silently replaced.
func TestBoxdSessionReplaced(t *testing.T) {
	t.Parallel()

	b, ac, ep, s, _ := newBoxd(t, nil)
	if err := b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	invokes := len(ac.invokes)

	ep.mu.Lock()
	ep.replaced = true
	ep.mu.Unlock()

	err := b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "ls"}, func(box.Event) {})
	if !errors.Is(err, box.ErrSessionGone) {
		t.Fatalf("exec: %v", err)
	}

	if err = b.WriteFiles(t.Context(), s, []box.File{{Path: "a", Text: "x"}}); !errors.Is(err, box.ErrSessionGone) {
		t.Fatalf("write: %v", err)
	}

	if _, err = b.ListFiles(t.Context(), s, "."); !errors.Is(err, box.ErrSessionGone) {
		t.Fatalf("list: %v", err)
	}

	if _, err = b.Shell(t.Context(), s, box.TermSize{}); !errors.Is(err, box.ErrSessionGone) {
		t.Fatalf("shell: %v", err)
	}

	stops := len(ac.stops)

	exists, err := b.Probe(t.Context(), s)
	if err != nil || exists {
		t.Fatalf("Probe = %v, %v", exists, err)
	}

	// The probe ends the session that replaced the box's, and nothing
	// initialises it.
	if len(ac.stops) != stops+1 || len(ac.invokes) != invokes {
		t.Fatalf("stops %d -> %d, invokes %d -> %d", stops, len(ac.stops), invokes, len(ac.invokes))
	}
}

type notFoundError struct{}

func (*notFoundError) Error() string     { return "ResourceNotFoundException: gone" }
func (*notFoundError) ErrorCode() string { return "ResourceNotFoundException" }
func (*notFoundError) ErrorMessage() string {
	return "gone"
}
func (*notFoundError) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }

func TestBoxdWithoutARecordedEndpoint(t *testing.T) {
	t.Parallel()

	// The result of Start was never recorded. The probe cannot ask the
	// session and reports it as existing; an operation obtains the endpoint
	// by repeating the initialisation.
	b, ac, _, s, _ := newBoxd(t, nil)

	if exists, err := b.Probe(t.Context(), s); err != nil || !exists || len(ac.invokes) != 0 {
		t.Fatalf("Probe = %v, %v, invokes %d", exists, err, len(ac.invokes))
	}

	if _, err := b.ListFiles(t.Context(), s, "."); err != nil {
		t.Fatal(err)
	}

	if len(ac.invokes) != 1 || s.Record.Downstream[keyEndpoint] != testEndpoint {
		t.Fatalf("invokes %d, endpoint %q", len(ac.invokes), s.Record.Downstream[keyEndpoint])
	}
}

// A shell at which nothing is typed and that prints nothing stays open: the
// session endpoint closes a WebSocket that carried no message for a minute,
// normally, which looked like the shell had exited. The backend sends a
// message the daemon ignores often enough.
func TestBoxdShellStaysOpenWhileSilent(t *testing.T) {
	t.Parallel()

	const idle = 300 * time.Millisecond

	open := func(t *testing.T, keepAlive time.Duration) (box.ShellConn, *fakeEndpoint) {
		t.Helper()

		b, _, ep, s, _ := newBoxd(t, nil)
		b.shellKeepAlive = keepAlive
		ep.shellIdle = idle

		if err := b.Start(t.Context(), s); err != nil {
			t.Fatal(err)
		}

		conn, err := b.Shell(t.Context(), s, box.TermSize{Cols: 80, Rows: 24})
		if err != nil {
			t.Fatalf("Shell: %v", err)
		}

		t.Cleanup(func() { _ = conn.Close() })

		buf := make([]byte, 64)
		if n, rerr := conn.Read(buf); rerr != nil || string(buf[:n]) != "size 80x24\n" {
			t.Fatalf("greeting %q, %v", buf[:n], rerr)
		}

		return conn, ep
	}

	// Without the message the endpoint ends it, and it reads as an exit:
	// what was seen on the deployment.
	conn, _ := open(t, 0)

	if _, err := conn.Read(make([]byte, 8)); !errors.Is(err, io.EOF) {
		t.Fatalf("a silent shell without keep-alive: %v, want the endpoint's clean close", err)
	}

	// With it the shell outlives several idle limits, and still works.
	conn, ep := open(t, idle/4)
	got := make(chan error, 1)

	go func() {
		buf := make([]byte, 64)

		n, err := conn.Read(buf)
		if err == nil && string(buf[:n]) != "ls\n" {
			err = fmt.Errorf("read %q: the keep-alive reached the terminal", buf[:n])
		}

		got <- err
	}()

	select {
	case err := <-got:
		t.Fatalf("the silent shell ended or printed: %v", err)
	case <-time.After(4 * idle):
	}

	if _, err := conn.Write([]byte("ls\n")); err != nil {
		t.Fatal(err)
	}

	if err := <-got; err != nil {
		t.Fatal(err)
	}

	ep.mu.Lock()
	ignored := slices.Clone(ep.shellIgnored)
	ep.mu.Unlock()

	if len(ignored) < 4 || ignored[0] != `{"type":"keepalive"}` {
		t.Fatalf("keep-alive messages: %q", ignored)
	}

	// Closing ends the keep-alive with the connection.
	_ = conn.Close()

	time.Sleep(idle)

	ep.mu.Lock()
	after := len(ep.shellIgnored)
	ep.mu.Unlock()

	time.Sleep(idle)

	ep.mu.Lock()
	defer ep.mu.Unlock()

	if len(ep.shellIgnored) != after {
		t.Fatal("keep-alive messages after the shell was closed")
	}
}

func TestBoxdShell(t *testing.T) {
	t.Parallel()

	b, _, ep, s, _ := newBoxd(t, nil)
	if err := b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	// The context of Shell only bounds the handshake.
	dialCtx, cancel := context.WithCancel(t.Context())

	conn, err := b.Shell(dialCtx, s, box.TermSize{Cols: 132, Rows: 43})
	if err != nil {
		t.Fatalf("Shell: %v", err)
	}

	cancel()

	r := ep.last()
	if r.Path != "/shell" || r.Host != daemonHost || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		t.Fatalf("handshake %+v", r)
	}

	assertSigned(t, r)

	read := func(want string) {
		t.Helper()

		buf := make([]byte, 3) // smaller than a message: Read must keep the rest

		var got []byte

		for len(got) < len(want) {
			n, rerr := conn.Read(buf)
			if rerr != nil {
				t.Fatalf("read (got %q): %v", got, rerr)
			}

			got = append(got, buf[:n]...)
		}

		if string(got) != want {
			t.Fatalf("read %q, want %q", got, want)
		}
	}

	read("size 132x43\n")

	if _, err = conn.Write([]byte("ls\n")); err != nil {
		t.Fatal(err)
	}

	read("ls\n")

	if err = conn.Resize(box.TermSize{Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}

	read(`control {"cols":80,"rows":24,"type":"resize"}`)

	if _, err = conn.Write([]byte("exit\n")); err != nil {
		t.Fatal(err)
	}

	if _, err = conn.Read(make([]byte, 8)); !errors.Is(err, io.EOF) {
		t.Fatalf("after the shell exited: %v", err)
	}

	_ = conn.Close()

	// Command mode has no shell.
	cb, _ := New(nil).(*Backend)

	if _, err = cb.Shell(t.Context(), testSession(testEnv("")), box.TermSize{}); !core.IsCode(err, core.CodeUnsupported) {
		t.Fatalf("command mode shell: %v", err)
	}
}

func TestPortTargetSignsAndStripsCallerCredentials(t *testing.T) {
	t.Parallel()

	b, _, ep, s, _ := newBoxd(t, nil)
	if err := b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	// Only declared ports; never the daemon's.
	for _, port := range []int{8000, 8082, 22, 0} {
		if _, err := b.Port(t.Context(), s, port); !core.IsCode(err, core.CodeNotFound) {
			t.Fatalf("port %d: %v", port, err)
		}
	}

	pt, err := b.Port(t.Context(), s, 8081)
	if err != nil {
		t.Fatal(err)
	}

	if pt.BaseURL != "https://8081--sess-0a1b2c.runtime.example.test" {
		t.Fatalf("base URL %q", pt.BaseURL)
	}

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, pt.BaseURL+"/api/items?q=1", strings.NewReader("payload"))
	req.Header.Set("Authorization", "Bearer caller-token")
	req.Header.Set("Cookie", "__Host-agentbox-port=caller; app=1")
	req.Header.Set("Proxy-Authorization", "Basic abc")
	req.Header.Set("X-Amz-Security-Token", "forged")
	req.Header.Set("X-Amzn-Bedrock-AgentCore-Runtime-Custom-Agentbox-Identity", "forged")
	req.Header.Set("Connection", "close, X-Hop")
	req.Header.Set("X-Hop", "1")
	req.Header.Set("Keep-Alive", "timeout=5")
	req.Header.Set("X-App", "kept")

	resp, err := (&http.Client{Transport: pt.Transport}).Do(req)
	if err != nil {
		t.Fatal(err)
	}

	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if string(body) != "app POST /api/items?q=1 payload" {
		t.Fatalf("body %q", body)
	}

	r := ep.last()
	assertSigned(t, r)

	if r.Header.Get("Cookie") != "app=1" || r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("X-Hop") != "" ||
		r.Header.Get("Keep-Alive") != "" || r.Header.Get("Connection") != "" || r.Header.Get(IdentityHeader) != "" {
		t.Fatalf("caller headers were forwarded: %v", r.Header)
	}

	if strings.Contains(r.Header.Get("Authorization"), "caller-token") || r.Header.Get("X-Amz-Security-Token") == "forged" {
		t.Fatalf("caller credentials were forwarded: %v", r.Header)
	}

	if r.Header.Get("X-App") != "kept" {
		t.Fatal("an application header was dropped")
	}

	// The caller's request is left as it was.
	if req.Header.Get("Authorization") != "Bearer caller-token" {
		t.Fatal("the transport changed the caller's request")
	}

	// The transport reaches its box and nothing else.
	other, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://8081--other.runtime.example.test/", nil)
	if _, err = pt.Transport.RoundTrip(other); err == nil { //nolint:bodyclose // no response
		t.Fatal("the transport signed a request to another host")
	}

	// A WebSocket upgrade passes, signed.
	wsURL, _ := url.Parse(pt.BaseURL)

	conn, _, err := websocket.Dial(t.Context(), wsURL.String()+"/live", &websocket.DialOptions{ //nolint:bodyclose // Dial closes it
		HTTPClient: &http.Client{Transport: pt.Transport},
		HTTPHeader: http.Header{"Authorization": {"Bearer caller-token"}},
	})
	if err != nil {
		t.Fatalf("websocket: %v", err)
	}

	_ = conn.Write(t.Context(), websocket.MessageText, []byte("hi"))

	if _, data, rerr := conn.Read(t.Context()); rerr != nil || string(data) != "echo:hi" {
		t.Fatalf("websocket echo %q, %v", data, rerr)
	}

	_ = conn.CloseNow()

	assertSigned(t, ep.last())

	// The target also works behind a reverse proxy, as entry/ports uses it.
	base, _ := url.Parse(pt.BaseURL)
	proxy := &httputil.ReverseProxy{
		Rewrite:   func(pr *httputil.ProxyRequest) { pr.SetURL(base) },
		Transport: pt.Transport,
	}

	rec := newRecorder()
	proxy.ServeHTTP(rec, mustRequest(t, "https://8081-box.sandbox.test/page"))

	if rec.status != http.StatusOK || !strings.HasPrefix(rec.body.String(), "app GET /page") {
		t.Fatalf("through a reverse proxy: %d %q", rec.status, rec.body.String())
	}
}

func mustRequest(t *testing.T, rawURL string) *http.Request {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Authorization", "Bearer caller-token")

	return req
}

type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newRecorder() *recorder { return &recorder{header: http.Header{}, status: http.StatusOK} }

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) WriteHeader(status int)      { r.status = status }
func (r *recorder) Write(p []byte) (int, error) { return r.body.Write(p) }

func TestJWTRuntimeAndPassIdentity(t *testing.T) {
	t.Parallel()

	// A JWT runtime: a relay token for the runtime, no SigV4.
	b, _, ep, s, relay := newBoxd(t, func(env *config.Environment) { env.Runtime.Auth = "jwt" })
	if err := b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	want := "Bearer relay." + testARN + "." + s.Principal.OwnerKey

	r := ep.last()
	if r.Header.Get("Authorization") != want || r.Header.Get("X-Amz-Date") != "" || r.Header.Get(IdentityHeader) != "" {
		t.Fatalf("JWT request headers: %v", r.Header)
	}

	if len(relay.Hops) == 0 || relay.Hops[0].Audience != testARN || len(relay.Hops[0].Scopes) != 1 ||
		relay.Hops[0].Scopes[0] != core.ScopeBoxUse {
		t.Fatalf("hops = %+v", relay.Hops)
	}

	// The token is reused while it is valid instead of minted per request.
	pt, err := b.Port(t.Context(), s, 8081)
	if err != nil {
		t.Fatal(err)
	}

	minted := len(relay.Hops)

	for range 3 {
		resp, rerr := pt.Transport.RoundTrip(mustRequest(t, pt.BaseURL+"/"))
		if rerr != nil {
			t.Fatal(rerr)
		}

		_ = resp.Body.Close()
	}

	if len(relay.Hops) != minted+1 {
		t.Fatalf("minted %d tokens for 3 requests", len(relay.Hops)-minted)
	}

	if got := ep.last().Header.Get("Authorization"); got != want {
		t.Fatalf("port request Authorization %q", got)
	}

	// An expired principal gets no token: no new downstream call.
	s.Principal.ExpiresAt = time.Now().Add(-time.Second)

	if _, err = b.ListFiles(t.Context(), s, "."); err == nil {
		t.Fatal("a call was made for an expired principal")
	}

	// An IAM runtime with pass_identity: signed, and the daemon gets a
	// relay token for the runtime in the custom header.
	b, _, ep, s, _ = newBoxd(t, func(env *config.Environment) { env.Runtime.PassIdentity = true })
	if err = b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	if err = b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "id"}, func(box.Event) {}); err != nil {
		t.Fatal(err)
	}

	r = ep.last()
	assertSigned(t, r)

	if got := r.Header.Get(IdentityHeader); got != "relay."+testARN+"."+s.Principal.OwnerKey {
		t.Fatalf("identity header %q", got)
	}

	// Without a relay the JWT path fails closed.
	nb, _ := New(nil, WithTransport(ep)).(*Backend)
	nb.agentCore = (&fakeAgentCore{endpoint: testEndpoint}).factory()

	js := testSession(testEnv(daemonBoxd))
	js.Env.Runtime.Auth = "jwt"
	nb.Prepare(js.Env, js.Record)

	if err = nb.Start(t.Context(), js); err == nil {
		t.Fatal("a JWT runtime was called without a relay")
	}
}

// TestWithLocalBoxd runs the boxd mode against a real boxd (images/base)
// listening locally. It needs no AWS:
//
//	(cd images/base && go run ./cmd/boxd -root /tmp/boxd-ws -box-addr 127.0.0.1:8000 -contract-addr 127.0.0.1:8080)
//	AGENTBOX_BOXD_URL=http://127.0.0.1:8000 go test -run TestWithLocalBoxd ./internal/tools/box/runtime/
func TestWithLocalBoxd(t *testing.T) {
	t.Parallel()

	addr := os.Getenv("AGENTBOX_BOXD_URL")
	if addr == "" {
		t.Skip("AGENTBOX_BOXD_URL is not set")
	}

	target, err := url.Parse(addr)
	if err != nil {
		t.Fatal(err)
	}

	// The contract listener is the box listener's host on port 8080 unless
	// AGENTBOX_BOXD_CONTRACT_URL says otherwise.
	contract := os.Getenv("AGENTBOX_BOXD_CONTRACT_URL")
	if contract == "" {
		contract = target.Scheme + "://" + net.JoinHostPort(target.Hostname(), "8080")
	}

	b, _ := New(&coretest.Relay{}, WithLocalDaemon(addr, contract)).(*Backend)

	env := testEnv(daemonBoxd)
	env.Runtime.Workdir = "."
	env.Runtime.PassIdentity = true

	s := testSession(env)
	s.Vars = map[string]string{"AGENTBOX_TEST_VAR": "from create"}
	b.Prepare(env, s.Record)

	ctx := t.Context()

	if err = b.Start(ctx, s); err != nil {
		t.Fatalf("Start: %v", err)
	}

	var events []box.Event

	err = b.ExecuteCommand(ctx, s, box.CommandRequest{
		Command: `printf 'out\n'; printf 'err\n' >&2; test -n "$AGENTBOX_IDENTITY_TOKEN" && echo identity; echo "$AGENTBOX_TEST_VAR"; exit 4`,
	}, collect(&events))
	if stdout, stderr, exit := outputOf(events); err != nil || stdout != "out\nidentity\nfrom create\n" || stderr != "err\n" || exit == nil || exit.Code != 4 {
		t.Fatalf("exec: %v %+v", err, events)
	}

	// The daemon as an HTTP target: its own protocol, without a terminal.
	pt, err := b.Daemon(ctx, s, box.DaemonOptions{NoTerminal: true})
	if err != nil {
		t.Fatalf("Daemon: %v", err)
	}

	for path, want := range map[string]int{"/health": http.StatusNoContent, "/shell": http.StatusForbidden} {
		req := mustRequest(t, pt.BaseURL+path)
		req.Header.Set("X-Boxd-Session", "somebody-else")

		resp, rerr := pt.Transport.RoundTrip(req)
		if rerr != nil {
			t.Fatalf("%s: %v", path, rerr)
		}

		_ = resp.Body.Close()

		if resp.StatusCode != want {
			t.Fatalf("%s: status %d, want %d", path, resp.StatusCode, want)
		}
	}

	events = nil

	err = b.ExecuteCommand(ctx, s, box.CommandRequest{Command: "sleep 30", Timeout: time.Second}, collect(&events))
	if _, _, exit := outputOf(events); err != nil || exit == nil || exit.Error != "timed out" {
		t.Fatalf("timeout: %v %+v", err, events)
	}

	blob := []byte{0, 0xff, 'a', '\n'}
	dir := "agentbox-test-" + core.NewID()

	if err = b.WriteFiles(ctx, s, []box.File{{Path: dir + "/t.txt", Text: "héllo"}, {Path: dir + "/b.bin", Data: blob, Binary: true}}); err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}

	files, err := b.ReadFiles(ctx, s, []string{dir + "/t.txt", dir + "/b.bin"})
	if err != nil || files[0].Text != "héllo" || !bytes.Equal(files[1].Data, blob) {
		t.Fatalf("ReadFiles: %v %+v", err, files)
	}

	list, err := b.ListFiles(ctx, s, dir)
	if err != nil || len(list) != 2 || list[0].Size != 4 || list[0].Directory {
		t.Fatalf("ListFiles: %v %+v", err, list)
	}

	if _, err = b.ReadFiles(ctx, s, []string{"../../etc/passwd"}); !core.IsCode(err, core.CodeInvalid) {
		t.Fatalf("traversal: %v", err)
	}

	if _, err = b.ListFiles(ctx, s, dir+"/nope"); !core.IsCode(err, core.CodeNotFound) {
		t.Fatalf("missing directory: %v", err)
	}

	conn, err := b.Shell(ctx, s, box.TermSize{Cols: 100, Rows: 30})
	if err != nil {
		t.Fatalf("Shell: %v", err)
	}

	_, _ = conn.Write([]byte("stty size; echo ma''rk\n"))

	var seenOut strings.Builder

	buf := make([]byte, 4096)

	for !strings.Contains(seenOut.String(), "mark") {
		n, rerr := conn.Read(buf)
		if rerr != nil {
			t.Fatalf("shell read (seen %q): %v", seenOut.String(), rerr)
		}

		seenOut.Write(buf[:n])
	}

	if !strings.Contains(seenOut.String(), "30 100") {
		t.Fatalf("shell output %q", seenOut.String())
	}

	_ = conn.Close()

	if err = b.RemoveFiles(ctx, s, []string{dir, dir}); err != nil {
		t.Fatalf("RemoveFiles: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The environment variables of a creation reach the daemon through envd's
// POST /init, after the daemon is up and before the box is ready.
func TestBoxdStartDeliversVars(t *testing.T) {
	t.Parallel()

	b, _, ep, s, _ := newBoxd(t, nil)
	s.Vars = map[string]string{"A": "1", "B": "two"}

	if !b.SupportsEnv(s.Env) || b.SupportsEnv(testEnv(daemonCommand)) {
		t.Fatal("only the boxd mode takes environment variables")
	}

	if err := b.Start(t.Context(), s); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if len(ep.inits) != 1 || ep.inits[0] != `{"envVars":{"A":"1","B":"two"}}` {
		t.Fatalf("init bodies = %q", ep.inits)
	}

	last := ep.last()
	if last.Path != "/init" || last.Method != http.MethodPost || last.Header.Get(sessionHeader) == "" {
		t.Fatalf("last request = %+v", last)
	}

	assertSigned(t, last)

	// Without variables nothing is sent: an older daemon keeps working.
	b, _, ep, s, _ = newBoxd(t, nil)
	ep.oldDaemon = true

	if err := b.Start(t.Context(), s); err != nil || len(ep.inits) != 0 {
		t.Fatalf("Start without variables: %v, inits %q", err, ep.inits)
	}

	// With variables an older daemon cannot be a box: the session is ended.
	b, ac, ep, s, _ := newBoxd(t, nil)
	ep.oldDaemon = true
	s.Vars = map[string]string{"A": "1"}

	err := b.Start(t.Context(), s)
	if !core.IsCode(err, core.CodeUnsupported) || len(ac.stops) != 1 {
		t.Fatalf("Start on an old daemon: %v, stops %v", err, ac.stops)
	}
}

func TestDaemonTarget(t *testing.T) {
	t.Parallel()

	b, _, ep, s, _ := newBoxd(t, nil)

	if err := b.Start(t.Context(), s); err != nil {
		t.Fatalf("Start: %v", err)
	}

	pt, err := b.Daemon(t.Context(), s, box.DaemonOptions{NoTerminal: true})
	if err != nil {
		t.Fatalf("Daemon: %v", err)
	}

	req := mustRequest(t, pt.BaseURL+"/health")
	req.Header.Set("Authorization", "Bearer caller-token")
	req.Header.Set("x-boxd-session", "forged")
	req.Header.Set("X-Boxd-Anything", "forged")
	req.Header.Set("x-boxd-detach", "forged")

	resp, err := pt.Transport.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("health through the target: %v", err)
	}

	_ = resp.Body.Close()

	got := ep.last()
	assertSigned(t, got)

	if got.Host != "8000--sess-0a1b2c.runtime.example.test" ||
		got.Header.Get(sessionHeader) != s.Record.Downstream[keySessionID] ||
		got.Header.Get(noTerminalHeader) != "1" || got.Header.Get("X-Boxd-Anything") != "" ||
		got.Header.Get(detachHeader) != "1" ||
		strings.Contains(got.Header.Get("Authorization"), "caller-token") {
		t.Fatalf("request as the daemon saw it: %+v", got)
	}

	// With a terminal allowed the header is absent.
	pt, err = b.Daemon(t.Context(), s, box.DaemonOptions{})
	if err != nil {
		t.Fatal(err)
	}

	resp, err = pt.Transport.RoundTrip(mustRequest(t, pt.BaseURL+"/health"))
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if ep.last().Header.Get(noTerminalHeader) != "" {
		t.Fatal("the no-terminal header was sent although a terminal is allowed")
	}

	// A session that was replaced, or that the proxy no longer knows, is
	// reported as gone.
	for _, mark := range []func(){func() { ep.replaced = true }, func() { ep.replaced, ep.gone = false, true }} {
		ep.mu.Lock()
		mark()
		ep.mu.Unlock()

		_, err = pt.Transport.RoundTrip(mustRequest(t, pt.BaseURL+"/health")) //nolint:bodyclose // no response
		if !errors.Is(err, box.ErrSessionGone) {
			t.Fatalf("a session that is gone: %v", err)
		}
	}

	// The command mode has no daemon.
	_, err = b.Daemon(t.Context(), testSession(testEnv(daemonCommand)), box.DaemonOptions{})
	if !core.IsCode(err, core.CodeUnsupported) {
		t.Fatalf("command mode: %v", err)
	}
}

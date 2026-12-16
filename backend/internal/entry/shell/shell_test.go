package shell_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/entry/shell"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

const boxID = "0123456789abcdef0123456789abcdef"

// fakeShell echoes input and reports resizes.
type fakeShell struct {
	mu     sync.Mutex
	out    chan []byte
	closed chan struct{}
	once   sync.Once
	rest   []byte
	closes int
}

func newFakeShell(greeting string) *fakeShell {
	s := &fakeShell{out: make(chan []byte, 16), closed: make(chan struct{})}
	s.out <- []byte(greeting)

	return s
}

func (s *fakeShell) Read(p []byte) (int, error) {
	if len(s.rest) == 0 {
		select {
		case b, ok := <-s.out:
			if !ok {
				return 0, io.EOF
			}

			s.rest = b
		case <-s.closed:
			return 0, errors.New("closed")
		}
	}

	n := copy(p, s.rest)
	s.rest = s.rest[n:]

	return n, nil
}

func (s *fakeShell) Write(p []byte) (int, error) {
	select {
	case <-s.closed:
		return 0, errors.New("closed")
	default:
	}

	if string(p) == "exit\n" {
		close(s.out)

		return len(p), nil
	}

	s.out <- append([]byte("echo:"), p...)

	return len(p), nil
}

func (s *fakeShell) Resize(size box.TermSize) error {
	s.out <- []byte("resized " + itoa(size.Cols) + "x" + itoa(size.Rows))

	return nil
}

func (s *fakeShell) Close() error {
	s.mu.Lock()
	s.closes++
	s.mu.Unlock()
	s.once.Do(func() { close(s.closed) })

	return nil
}

func (s *fakeShell) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

func itoa(n int) string {
	return strings.TrimSpace(strings.Join([]string{string(rune('0' + n/100%10)), string(rune('0' + n/10%10)), string(rune('0' + n%10))}, ""))
}

// fakeAPI is a box.API that only has shells.
type fakeAPI struct {
	box.API

	mu     sync.Mutex
	err    error
	calls  []string // owner key + " " + box id
	sizes  []box.TermSize
	shells []*fakeShell
}

func (a *fakeAPI) Shell(ctx context.Context, id string, size box.TermSize) (box.ShellConn, error) {
	p, err := core.MustPrincipal(ctx)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	a.calls = append(a.calls, p.OwnerKey+" "+id)
	a.sizes = append(a.sizes, size)

	if a.err != nil {
		return nil, a.err
	}

	sh := newFakeShell("ready\n")
	a.shells = append(a.shells, sh)

	return sh, nil
}

func (a *fakeAPI) lastShell() *fakeShell {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.shells[len(a.shells)-1]
}

// fakeTickets redeems each ticket once, bound to a purpose, a box and a port.
type fakeTickets struct {
	mu      sync.Mutex
	tickets map[string]ticket
}

type ticket struct {
	purpose string
	boxID   string
	port    int
	p       *core.Principal
}

func (f *fakeTickets) Redeem(_ context.Context, tk, purpose, id string, port int) (*core.Principal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	t, ok := f.tickets[tk]
	delete(f.tickets, tk) // spent, whatever comes next

	if !ok || t.purpose != purpose || t.boxID != id || t.port != port {
		return nil, core.Unauthenticated("invalid or expired ticket")
	}

	return t.p, nil
}

type fixture struct {
	api     *fakeAPI
	tickets *fakeTickets
	server  *httptest.Server
	logs    *lockedBuffer
}

// lockedBuffer is a log sink that can be read while handlers still write.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func (a *fakeAPI) seen() ([]string, []box.TermSize) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return append([]string(nil), a.calls...), append([]box.TermSize(nil), a.sizes...)
}

func (f *fakeTickets) put(name string, t ticket) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.tickets[name] = t
}

func (f *fakeTickets) has(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	_, ok := f.tickets[name]

	return ok
}

func (a *fakeAPI) fail(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.err = err
}

// newFixture serves the handler behind a stand-in for the identity
// middleware in optional mode: "Authorization: Bearer <owner>" becomes that
// principal, anything else passes through without one.
func newFixture(t *testing.T, opts ...shell.Option) *fixture {
	t.Helper()

	f := &fixture{
		api:     &fakeAPI{},
		tickets: &fakeTickets{tickets: map[string]ticket{}},
		logs:    &lockedBuffer{},
	}

	opts = append(opts, shell.WithLogger(slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	h := shell.NewHandler(f.api, f.tickets, opts...)

	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if owner, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			r = r.WithContext(core.WithPrincipal(r.Context(), coretest.Principal(owner)))
		}

		h.ServeHTTP(w, r)
	}))
	t.Cleanup(f.server.Close)

	return f
}

func (f *fixture) url(path string) string {
	return "ws" + strings.TrimPrefix(f.server.URL, "http") + path
}

func (f *fixture) dial(t *testing.T, path string, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)

	conn, resp, err := websocket.Dial(ctx, f.url(path), &websocket.DialOptions{HTTPHeader: header}) //nolint:bodyclose // Dial closes it
	if conn != nil {
		t.Cleanup(func() { _ = conn.CloseNow() })
	}

	return conn, resp, err
}

func read(t *testing.T, conn *websocket.Conn) (websocket.MessageType, string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	return typ, string(data)
}

func status(resp *http.Response) int {
	if resp == nil {
		return 0
	}

	return resp.StatusCode
}

func TestShellWithBearer(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	conn, _, err := f.dial(t, "/v1/boxes/"+boxID+"/shell?cols=120&rows=40", http.Header{"Authorization": {"Bearer alice"}})
	if err != nil {
		t.Fatal(err)
	}

	if calls, sizes := f.api.seen(); calls[0] != "owner-alice "+boxID || sizes[0] != (box.TermSize{Cols: 120, Rows: 40}) {
		t.Fatalf("calls %v sizes %v", calls, sizes)
	}

	if typ, data := read(t, conn); typ != websocket.MessageBinary || data != "ready\n" {
		t.Fatalf("greeting %v %q", typ, data)
	}

	ctx := t.Context()

	// Bytes both ways, binary safe.
	_ = conn.Write(ctx, websocket.MessageBinary, []byte{'l', 's', 0xff, 0})

	if _, data := read(t, conn); data != "echo:ls\xff\x00" {
		t.Fatalf("echo %q", data)
	}

	// A text frame is a control message, never terminal input.
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":100,"rows":30}`))

	if _, data := read(t, conn); data != "resized 100x030" {
		t.Fatalf("resize %q", data)
	}

	_ = conn.Write(ctx, websocket.MessageText, []byte(`not json`))
	_ = conn.Write(ctx, websocket.MessageBinary, []byte("after"))

	if _, data := read(t, conn); data != "echo:after" {
		t.Fatalf("after a bad control frame: %q", data)
	}

	// The connection closes normally when the shell exits.
	_ = conn.Write(ctx, websocket.MessageBinary, []byte("exit\n"))

	_, _, err = conn.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("close: %v", err)
	}

	waitClosed(t, f.api.lastShell())
}

func waitClosed(t *testing.T, sh *fakeShell) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for !sh.isClosed() {
		if time.Now().After(deadline) {
			t.Fatal("the shell was not closed")
		}

		time.Sleep(10 * time.Millisecond)
	}
}

func TestShellTicketIsSingleUseAndBound(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	otherBox := strings.Repeat("f", 32)

	f.tickets.put("tk-good", ticket{purpose: "shell", boxID: boxID, p: coretest.Principal("bob")})
	f.tickets.put("tk-other-box", ticket{purpose: "shell", boxID: otherBox, p: coretest.Principal("bob")})
	f.tickets.put("tk-port", ticket{purpose: "port", boxID: boxID, port: 8081, p: coretest.Principal("bob")})

	// No credential at all.
	_, resp, err := f.dial(t, "/v1/boxes/"+boxID+"/shell", nil)
	if err == nil || status(resp) != http.StatusUnauthorized {
		t.Fatalf("no credential: %v, status %d", err, status(resp))
	}

	// A ticket for another box, for another purpose, or unknown.
	for _, tk := range []string{"tk-other-box", "tk-port", "tk-unknown"} {
		_, resp, err = f.dial(t, "/v1/boxes/"+boxID+"/shell?ticket="+tk, nil)
		if err == nil || status(resp) != http.StatusUnauthorized {
			t.Fatalf("%s: %v, status %d", tk, err, status(resp))
		}
	}

	if calls, _ := f.api.seen(); len(calls) != 0 {
		t.Fatalf("a shell was opened without a valid credential: %v", calls)
	}

	// The right ticket opens the shell as the principal it was issued to.
	conn, _, err := f.dial(t, "/v1/boxes/"+boxID+"/shell?ticket=tk-good", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, data := read(t, conn); data != "ready\n" {
		t.Fatalf("greeting %q", data)
	}

	if calls, _ := f.api.seen(); calls[0] != "owner-bob "+boxID {
		t.Fatalf("calls %v", calls)
	}

	// Once.
	_, resp, err = f.dial(t, "/v1/boxes/"+boxID+"/shell?ticket=tk-good", nil)
	if err == nil || status(resp) != http.StatusUnauthorized {
		t.Fatalf("second use: %v, status %d", err, status(resp))
	}

	// A bearer token wins and leaves a ticket in the URL unspent.
	f.tickets.put("tk-spare", ticket{purpose: "shell", boxID: boxID, p: coretest.Principal("bob")})

	if _, _, err = f.dial(t, "/v1/boxes/"+boxID+"/shell?ticket=tk-spare", http.Header{"Authorization": {"Bearer alice"}}); err != nil {
		t.Fatal(err)
	}

	if calls, _ := f.api.seen(); !f.tickets.has("tk-spare") || calls[len(calls)-1] != "owner-alice "+boxID {
		t.Fatalf("calls %v", calls)
	}

	// Nothing logged names a ticket.
	if strings.Contains(f.logs.String(), "tk-") || strings.Contains(f.logs.String(), "ticket=") {
		t.Fatalf("a ticket was logged: %s", f.logs.String())
	}
}

func TestShellErrorsAreHTTPStatuses(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	auth := http.Header{"Authorization": {"Bearer alice"}}

	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"another principal's box": {core.NotFound("box"), http.StatusNotFound},
		"denied by policy":        {core.Forbidden(), http.StatusForbidden},
		"no shell":                {core.Unsupported("environment has no interactive shell"), http.StatusUnprocessableEntity},
		"unexpected":              {errors.New("secret detail"), http.StatusInternalServerError},
	} {
		f.api.fail(tc.err)

		_, resp, err := f.dial(t, "/v1/boxes/"+boxID+"/shell", auth)
		if err == nil || status(resp) != tc.want {
			t.Errorf("%s: %v, status %d", name, err, status(resp))
		}
	}

	f.api.fail(nil)

	// Paths and ids that are not a box's shell.
	for _, path := range []string{"/v1/boxes/not-an-id/shell", "/v1/boxes/" + boxID + "/shell/x", "/v1/boxes//shell", "/other"} {
		_, resp, err := f.dial(t, path, auth)
		if err == nil || status(resp) != http.StatusNotFound {
			t.Errorf("%s: %v, status %d", path, err, status(resp))
		}
	}

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, f.server.URL+"/v1/boxes/"+boxID+"/shell", nil)
	req.Header.Set("Authorization", "Bearer alice")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d %s", resp.StatusCode, body)
	}

	// An internal error does not leak its cause.
	f.api.fail(errors.New("secret detail"))

	req, _ = http.NewRequestWithContext(t.Context(), http.MethodGet, f.server.URL+"/v1/boxes/"+boxID+"/shell", nil)
	req.Header.Set("Authorization", "Bearer alice")

	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if strings.Contains(string(body), "secret") {
		t.Fatalf("leaked: %s", body)
	}
}

func TestShellChecksOrigin(t *testing.T) {
	t.Parallel()

	f := newFixture(t, shell.WithAllowedOrigins("console.example.com", "*.apps.example.com"))
	host := strings.TrimPrefix(f.server.URL, "http://")

	for origin, want := range map[string]bool{
		"":                             true, // not a browser
		"http://" + host:               true, // the handler's own origin
		"https://console.example.com":  true,
		"https://x.apps.example.com":   true,
		"https://evil.example.net":     false,
		"https://example.com":          false,
		"https://console.example.com.": false,
		"null":                         false,
	} {
		f.tickets.put("tk", ticket{purpose: "shell", boxID: boxID, p: coretest.Principal("bob")})

		header := http.Header{}
		if origin != "" {
			header.Set("Origin", origin)
		}

		_, resp, err := f.dial(t, "/v1/boxes/"+boxID+"/shell?ticket=tk", header)

		if got := err == nil; got != want {
			t.Errorf("origin %q: allowed=%v, want %v (status %d)", origin, got, want, status(resp))
		}

		if !want {
			if status(resp) != http.StatusForbidden {
				t.Errorf("origin %q: status %d", origin, status(resp))
			}

			// A refused origin does not spend the ticket.
			if !f.tickets.has("tk") {
				t.Errorf("origin %q spent the ticket", origin)
			}
		}
	}
}

func TestShellMaxLifetimeAndCancel(t *testing.T) {
	t.Parallel()

	f := newFixture(t, shell.WithMaxLifetime(300*time.Millisecond))

	conn, _, err := f.dial(t, "/v1/boxes/"+boxID+"/shell", http.Header{"Authorization": {"Bearer alice"}})
	if err != nil {
		t.Fatal(err)
	}

	read(t, conn)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, _, err = conn.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("lifetime: %v", err)
	}

	waitClosed(t, f.api.lastShell())

	// A client that goes away ends the shell too.
	f = newFixture(t)

	conn, _, err = f.dial(t, "/v1/boxes/"+boxID+"/shell", http.Header{"Authorization": {"Bearer alice"}})
	if err != nil {
		t.Fatal(err)
	}

	read(t, conn)

	_ = conn.CloseNow()

	waitClosed(t, f.api.lastShell())
}

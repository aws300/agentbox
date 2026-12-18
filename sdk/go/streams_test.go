package agentbox_test

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	agentbox "github.com/aws300/agentbox/sdk/go"
)

// wsPeer is the server side of one WebSocket of a test: enough of RFC 6455 to exchange text
// messages with the SDK.
type wsPeer struct {
	t    *testing.T
	conn net.Conn
	br   *bufio.Reader
}

// accept answers the handshake of a Connect call over WebSocket and checks what the SDK must
// send: the procedure's path, the subprotocol, and no credential on the handshake.
func accept(t *testing.T, w http.ResponseWriter, r *http.Request, procedure string) *wsPeer {
	t.Helper()

	if r.Method != http.MethodGet || r.URL.Path != "/agentbox.v1."+procedure ||
		!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		r.Header.Get("Sec-WebSocket-Protocol") != "connectrpc.1+json" {
		t.Errorf("handshake: %s %s %v", r.Method, r.URL.Path, r.Header)
	}

	if r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" {
		t.Errorf("the handshake carries a credential: %v %q", r.Header, r.URL.RawQuery)
	}

	sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))

	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Fatal("no hijacker")
	}

	conn, rw, err := hj.Hijack()
	if err != nil {
		t.Fatal(err)
	}

	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Protocol: connectrpc.1+json\r\n" +
		"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
	_ = rw.Flush()

	t.Cleanup(func() { _ = conn.Close() })

	return &wsPeer{t: t, conn: conn, br: rw.Reader}
}

// read returns the next text message of the client, or "" when the connection ended.
func (p *wsPeer) read() string {
	var head [2]byte
	if _, err := io.ReadFull(p.br, head[:]); err != nil {
		return ""
	}

	size := uint64(head[1] & 0x7f)

	switch size {
	case 126:
		var ext [2]byte
		_, _ = io.ReadFull(p.br, ext[:])
		size = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		_, _ = io.ReadFull(p.br, ext[:])
		size = binary.BigEndian.Uint64(ext[:])
	}

	if head[1]&0x80 == 0 {
		p.t.Error("the client sent an unmasked frame")
	}

	var mask [4]byte
	_, _ = io.ReadFull(p.br, mask[:])

	payload := make([]byte, size)
	if _, err := io.ReadFull(p.br, payload); err != nil {
		return ""
	}

	for i := range payload {
		payload[i] ^= mask[i%4]
	}

	if head[0]&0x0f != 0x1 {
		return "" // close
	}

	return string(payload)
}

// write sends one frame, in two fragments when split is set.
func (p *wsPeer) write(op byte, payload string, split bool) {
	frame := func(first byte, b string) {
		out := []byte{first}

		switch n := len(b); {
		case n < 126:
			out = append(out, byte(n))
		case n <= 0xffff:
			out = append(out, 126)
			out = binary.BigEndian.AppendUint16(out, uint16(n))
		default:
			out = append(out, 127)
			out = binary.BigEndian.AppendUint64(out, uint64(n))
		}

		_, _ = p.conn.Write(append(out, b...))
	}

	if split && len(payload) > 1 {
		frame(op, payload[:1])
		frame(0x80, payload[1:])

		return
	}

	frame(0x80|op, payload)
}

func (p *wsPeer) text(payload string) { p.write(0x1, payload, false) }

// wsFake serves one procedure with handler.
func wsFake(t *testing.T, procedure string, handler func(p *wsPeer)) *agentbox.Client {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := accept(t, w, r, procedure)

		// The first message carries the request headers, the token among them.
		if got := p.read(); got != `M[["authorization","Bearer `+testToken+`"]]` {
			t.Errorf("first message = %q", got)
		}

		handler(p)
	}))
	t.Cleanup(srv.Close)

	c, err := agentbox.New(srv.URL, agentbox.StaticToken(testToken))
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestShell(t *testing.T) {
	t.Parallel()

	got := make(chan string, 8)

	c := wsFake(t, "BoxService/Shell", func(p *wsPeer) {
		got <- p.read() // start
		p.text(`M[]`)
		p.write(0x9, "ping", false)
		p.write(0x1, `B{"data":"`+b64("$ ")+`"}`, true) // in two fragments
		got <- p.read()                                 // pong or data
		got <- p.read()
		got <- p.read() // resize
		p.text(`B{"data":"` + b64("hi\r\n") + `"}`)
		p.text(`B{"exit":{}}`)
		p.text(`S{}`)
	})

	sh, err := c.Shell(context.Background(), "b1", agentbox.ShellOptions{Cols: 120, Rows: 40})
	if err != nil {
		t.Fatal(err)
	}
	defer sh.Close()

	buf := make([]byte, 64)

	n, err := sh.Read(buf)
	if err != nil || string(buf[:n]) != "$ " {
		t.Fatalf("Read = %q, %v", buf[:n], err)
	}

	if _, err = sh.Write([]byte("echo hi\n")); err != nil {
		t.Fatal(err)
	}

	if err = sh.Resize(80, 24); err != nil {
		t.Fatal(err)
	}

	out, err := io.ReadAll(sh)
	if err != nil || string(out) != "hi\r\n" || !sh.Exited() {
		t.Fatalf("output %q, exited %v, %v", out, sh.Exited(), err)
	}

	var sent []string
	for range 4 {
		if m := <-got; m != "" { // the pong is not a text message
			sent = append(sent, m)
		}
	}

	want := []string{
		`B{"start":{"boxId":"b1","size":{"cols":120,"rows":40}}}`,
		`B{"data":"` + b64("echo hi\n") + `"}`,
		`B{"resize":{"cols":80,"rows":24}}`,
	}
	if strings.Join(sent, "\n") != strings.Join(want, "\n") {
		t.Errorf("sent\n%s\nwant\n%s", strings.Join(sent, "\n"), strings.Join(want, "\n"))
	}
}

func TestShellErrors(t *testing.T) {
	t.Parallel()

	// The server's end of stream is the error of Read.
	c := wsFake(t, "BoxService/Shell", func(p *wsPeer) {
		p.read()
		p.text(`M[]`)
		p.text(`S{"error":{"code":"aborted","message":"slow_reader: the stream was ended"}}`)
	})

	sh, err := c.Shell(context.Background(), "b1", agentbox.ShellOptions{})
	if err != nil {
		t.Fatal(err)
	}

	_, err = sh.Read(make([]byte, 8))

	var e *agentbox.Error
	if !errors.As(err, &e) || e.Code != agentbox.CodeAborted || !strings.HasPrefix(e.Message, "slow_reader") {
		t.Fatalf("Read = %v", err)
	}

	_ = sh.Close()

	// A connection that ends without the end of stream is an unknown result, not a clean end.
	c = wsFake(t, "BoxService/Shell", func(p *wsPeer) {
		p.read()
		_ = p.conn.Close()
	})

	sh, err = c.Shell(context.Background(), "b1", agentbox.ShellOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if _, err = sh.Read(make([]byte, 8)); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("Read on a broken connection = %v", err)
	}

	// A refused handshake is the error of the call. Cancelling the context ends a session.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)

	c, _ = agentbox.New(srv.URL, agentbox.StaticToken(testToken))
	if _, err = c.Shell(context.Background(), "b1", agentbox.ShellOptions{}); !errors.Is(err, agentbox.ErrPermissionDenied) {
		t.Fatalf("refused handshake = %v", err)
	}

	c = wsFake(t, "BoxService/Shell", func(p *wsPeer) {
		for p.read() != "" {
		}
	})

	ctx, cancel := context.WithCancel(context.Background())

	sh, err = c.Shell(ctx, "b1", agentbox.ShellOptions{})
	if err != nil {
		t.Fatal(err)
	}

	time.AfterFunc(50*time.Millisecond, cancel)

	if _, err = sh.Read(make([]byte, 8)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read after cancel = %v", err)
	}
}

func TestExecuteCommandStream(t *testing.T) {
	t.Parallel()

	got := make(chan string, 8)

	c := wsFake(t, "BoxService/ExecuteCommandStream", func(p *wsPeer) {
		got <- p.read() // start
		p.text(`M[]`)

		for {
			m := p.read()
			got <- m

			var in struct {
				Stdin      []byte `json:"stdin"`
				CloseStdin bool   `json:"closeStdin"`
			}

			_ = json.Unmarshal([]byte(strings.TrimPrefix(m, "B")), &in)

			if in.CloseStdin || m == "" {
				break
			}

			out, _ := json.Marshal(map[string]any{"event": map[string]string{"stdout": strings.ToUpper(string(in.Stdin))}})
			p.text("B" + string(out))
		}

		p.text(`B{"event":{"exit":{"exitCode":3,"duration":"0.5s"}}}`)
		p.text(`S{}`)
	})

	s, err := c.ExecuteCommandStream(context.Background(), "b1", agentbox.ExecuteCommandRequest{
		Command: "tr a-z A-Z", Timeout: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err = s.Write([]byte("one\n")); err != nil {
		t.Fatal(err)
	}

	if !s.Next() || s.Event().Stdout == nil || *s.Event().Stdout != "ONE\n" {
		t.Fatalf("first event = %+v, %v", s.Event(), s.Err())
	}

	if err = s.CloseStdin(); err != nil {
		t.Fatal(err)
	}

	res, err := s.Collect()
	if err != nil || res.ExitCode != 3 || res.Duration != 500*time.Millisecond {
		t.Fatalf("result = %+v, %v", res, err)
	}

	want := []string{
		`B{"start":{"boxId":"b1","command":"tr a-z A-Z","timeout":"60s"}}`,
		`B{"stdin":"` + b64("one\n") + `"}`,
		`B{"closeStdin":true}`,
	}
	for _, w := range want {
		if m := <-got; m != w {
			t.Errorf("sent %q, want %q", m, w)
		}
	}
}

func TestStdinNotSupported(t *testing.T) {
	t.Parallel()

	c := wsFake(t, "BoxService/ExecuteCommandStream", func(p *wsPeer) {
		p.read()
		p.text(`M[]`)
		p.text(`S{"error":{"code":"failed_precondition","message":"stdin_not_supported: environment \"code\" cannot feed a running command; use ExecuteCommand"}}`)
	})

	s, err := c.ExecuteCommandStream(context.Background(), "b1", agentbox.ExecuteCommandRequest{Command: "cat"})
	if err != nil {
		t.Fatal(err)
	}

	_, err = s.Collect()
	if !agentbox.IsStdinNotSupported(err) || !errors.Is(err, agentbox.ErrFailedPrecondition) {
		t.Fatalf("Collect = %v", err)
	}

	if agentbox.IsStdinNotSupported(&agentbox.Error{Code: agentbox.CodeFailedPrecondition, Message: "no shell"}) {
		t.Error("another refusal counted as stdin_not_supported")
	}
}

// TestLiveStreams drives a real agentbox: AGENTBOX_URL, AGENTBOX_TOKEN and AGENTBOX_BOX_ID name
// a ready box of an environment with a shell and stdin. The backend's own end-to-end test runs
// it against the server it starts (AGENTBOX_SDK_E2E).
func TestLiveStreams(t *testing.T) {
	base, token, boxID := os.Getenv("AGENTBOX_URL"), os.Getenv("AGENTBOX_TOKEN"), os.Getenv("AGENTBOX_BOX_ID")
	if base == "" || token == "" || boxID == "" {
		t.Skip("AGENTBOX_URL, AGENTBOX_TOKEN and AGENTBOX_BOX_ID are not set")
	}

	c, err := agentbox.New(base, agentbox.StaticToken(token))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	sh, err := c.Shell(ctx, boxID, agentbox.ShellOptions{Cols: 132, Rows: 43})
	if err != nil {
		t.Fatal(err)
	}

	if _, err = sh.Write([]byte("echo sdk-$((6*7)) size=$(stty size); exit\n")); err != nil {
		t.Fatal(err)
	}

	out, err := io.ReadAll(sh)
	if err != nil || !strings.Contains(string(out), "sdk-42") || !strings.Contains(string(out), "size=43 132") || !sh.Exited() {
		t.Fatalf("shell: %q, exited %v, %v", out, sh.Exited(), err)
	}

	_ = sh.Close()

	s, err := c.ExecuteCommandStream(ctx, boxID, agentbox.ExecuteCommandRequest{Command: "tr a-z A-Z; exit 5"})
	if err != nil {
		t.Fatal(err)
	}

	_, _ = s.Write([]byte("from the go sdk\n"))
	_ = s.CloseStdin()

	res, err := s.Collect()
	if err != nil || res.Stdout != "FROM THE GO SDK\n" || res.ExitCode != 5 {
		t.Fatalf("stdin: %+v, %v", res, err)
	}

	s, err = c.ExecuteCommandStream(ctx, boxID, agentbox.ExecuteCommandRequest{Command: "exec sleep 300"})
	if err != nil {
		t.Fatal(err)
	}

	_ = s.Signal(agentbox.SignalTerm)

	if res, err = s.Collect(); err != nil || res.ExitCode == 0 {
		t.Fatalf("signal: %+v, %v", res, err)
	}

	// Another token is refused before anything runs.
	bad, _ := agentbox.New(base, agentbox.StaticToken("not-a-token"))

	sh, err = bad.Shell(ctx, boxID, agentbox.ShellOptions{})
	if err == nil {
		_, err = sh.Read(make([]byte, 8))
	}

	if !errors.Is(err, agentbox.ErrUnauthenticated) {
		t.Fatalf("a bad token: %v", err)
	}
}

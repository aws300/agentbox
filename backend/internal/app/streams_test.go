package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/coder/websocket"
	"github.com/ti/common-go/grpcmux"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/aws300/agentbox/backend/internal/app"
	"github.com/aws300/agentbox/backend/internal/tools/box"
	"github.com/aws300/agentbox/backend/internal/tools/box/runtime"
	agentboxv1 "github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1"
	"github.com/aws300/agentbox/backend/pkg/pb/agentbox/v1/agentboxv1connect"
)

// This file drives the two bidirectional streams of BoxService, Shell and
// ExecuteCommandStream, through the whole server and into a real boxd.

// localBoxd returns the box protocol and container contract addresses of a
// boxd: the one AGENTBOX_BOXD_URL names, or one built from images/base and
// started for the test on a workspace of its own.
func localBoxd(t *testing.T) (string, string) {
	t.Helper()

	if addr := os.Getenv("AGENTBOX_BOXD_URL"); addr != "" {
		return addr, os.Getenv("AGENTBOX_BOXD_CONTRACT_URL")
	}

	module, err := filepath.Abs(filepath.Join("..", "..", "..", "images", "base"))
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "boxd")

	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "./cmd/boxd")
	build.Dir = module

	if out, berr := build.CombinedOutput(); berr != nil {
		t.Fatalf("build boxd from %s: %v\n%s", module, berr, out)
	}

	boxAddr, contractAddr := freeAddr(t), freeAddr(t)

	daemon := exec.Command(bin, "-root", filepath.Join(dir, "workspace"), "-box-addr", boxAddr,
		"-contract-addr", contractAddr, "-shell", "/bin/sh")
	daemon.Stdout, daemon.Stderr = io.Discard, io.Discard

	if err = daemon.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = daemon.Process.Kill()
		_, _ = daemon.Process.Wait()
	})

	for range 100 {
		res, herr := http.Get("http://" + boxAddr + "/health")
		if herr == nil {
			_ = res.Body.Close()

			return "http://" + boxAddr, "http://" + contractAddr
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatal("boxd did not start")

	return "", ""
}

// wsBoxClient is a Go client of BoxService whose bidirectional streams run as
// Connect over WebSocket. origin, when set, is the Origin a browser would add
// to the handshake.
func wsBoxClient(base, origin string) agentboxv1connect.BoxServiceClient {
	var hc connecthttp.HTTPClient = http.DefaultClient
	if origin != "" {
		hc = originClient(origin)
	}

	return agentboxv1connect.NewBoxServiceClient(connect.NewClient(
		connecthttp.NewTransport(hc, base, connecthttp.WithWebSocket())))
}

type originClient string

func (o originClient) Do(r *http.Request) (*http.Response, error) {
	r.Header.Set("Origin", string(o))

	return http.DefaultClient.Do(r)
}

// withToken returns a client context whose call carries the access token the
// way a browser sends it over WebSocket: as a request header of the call,
// which travels in the first WebSocket message, not on the handshake.
func withToken(ctx context.Context, token string) context.Context {
	ctx, info := connect.NewClientContext(ctx)
	if token != "" {
		info.RequestHeader().Set("Authorization", "Bearer "+token)
	}

	return ctx
}

func shellData(s string) *agentboxv1.ShellRequest {
	return &agentboxv1.ShellRequest{Input: &agentboxv1.ShellRequest_Data{Data: []byte(s)}}
}

// shellSession runs one interactive shell over WebSocket: a resize, one
// command and exit. It returns what the terminal printed and whether the
// stream ended with the exit message.
func shellSession(ctx context.Context, client agentboxv1connect.BoxServiceClient, token, boxID string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(withToken(ctx, token), 60*time.Second)
	defer cancel()

	stream, err := client.Shell(ctx)
	if err != nil {
		return "", false, err
	}

	defer func() { _ = stream.Close() }()

	for _, m := range []*agentboxv1.ShellRequest{
		{Input: &agentboxv1.ShellRequest_Start{Start: &agentboxv1.ShellStart{
			BoxId: boxID, Size: &agentboxv1.TerminalSize{Cols: 100, Rows: 30},
		}}},
		{Input: &agentboxv1.ShellRequest_Resize{Resize: &agentboxv1.TerminalSize{Cols: 132, Rows: 43}}},
		shellData("echo shell-$((6*7)) size=$(stty size); exit\n"),
	} {
		// A Send on a call the server has already refused reports io.EOF;
		// the status comes from Receive.
		if serr := stream.Send(m); serr != nil && !errors.Is(serr, io.EOF) {
			return "", false, serr
		}
	}

	var (
		out    bytes.Buffer
		exited bool
	)

	for {
		m, rerr := stream.Receive()
		if errors.Is(rerr, io.EOF) {
			return out.String(), exited, nil
		}

		if rerr != nil {
			return out.String(), exited, rerr
		}

		out.Write(m.GetData())

		if m.GetExit() != nil {
			exited = true
		}
	}
}

func execStart(boxID, command string) *agentboxv1.ExecuteCommandStreamRequest {
	return &agentboxv1.ExecuteCommandStreamRequest{Input: &agentboxv1.ExecuteCommandStreamRequest_Start{
		Start: &agentboxv1.ExecuteCommandRequest{BoxId: boxID, Command: command},
	}}
}

func execStdin(s string) *agentboxv1.ExecuteCommandStreamRequest {
	return &agentboxv1.ExecuteCommandStreamRequest{Input: &agentboxv1.ExecuteCommandStreamRequest_Stdin{Stdin: []byte(s)}}
}

// execEvents collects the events of a command: its output and its exit.
type execEvents struct {
	stdout, stderr strings.Builder
	exit           *agentboxv1.ExecExit
}

func (e *execEvents) add(ev *agentboxv1.ExecEvent) {
	e.stdout.WriteString(ev.GetStdout())
	e.stderr.WriteString(ev.GetStderr())

	if ev.GetExit() != nil {
		e.exit = ev.GetExit()
	}
}

// TestBoxStreams runs Shell and ExecuteCommandStream end to end: the Go
// client of the generated code, Connect over WebSocket (and gRPC), the real
// grpcmux with its authentication, a box of a boxd environment, and a real
// boxd behind it.
func TestBoxStreams(t *testing.T) {
	// The requests to the daemon are signed with the process's credentials,
	// which the daemon ignores: any will do.
	if os.Getenv("AWS_ACCESS_KEY_ID") == "" && os.Getenv("AWS_PROFILE") == "" {
		t.Setenv("AWS_ACCESS_KEY_ID", "test-only")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "test-only-not-a-credential")
		t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	}

	boxURL, contractURL := localBoxd(t)

	app.SetRuntimeOptions(runtime.WithLocalDaemon(boxURL, contractURL))
	app.SetBoxHandlerOptions(box.WithStreamStall(time.Second))
	t.Cleanup(func() {
		app.SetRuntimeOptions()
		app.SetBoxHandlerOptions()
	})

	is := newIssuer(t)
	grpcAddr := freeAddr(t)
	// workdir ".": the workspace of the daemon, wherever the test put it.
	base := startLiveOn(t, is, fmt.Sprintf(`
  - name: tools
    backend: runtime
    version: "1"
    runtime:
      arn: "arn:aws:bedrock-agentcore:us-west-2:000000000000:runtime/local-boxd"
      qualifier: DEFAULT
      auth: iam
      daemon: boxd
      daemon_port: 8000
      workdir: "."
      allowed_ports: [8000, %d]
      ports: [%d]
    max_session_ttl: 1h
`, livePreviewPort, livePreviewPort), fmt.Sprintf("sandbox_domain: %q", liveSandboxDomain), grpcmux.WithGrpcAddr(grpcAddr))

	alice := is.token(t, base, "alice", "box:use")
	bob := is.token(t, base, "bob", "box:use")
	b := createLiveBox(t, base, alice, "tools", "")
	client := wsBoxClient(base, "")
	ctx := t.Context()

	t.Run("capabilities", func(t *testing.T) {
		r := call(t, http.MethodGet, base+"/v1/boxes/"+b.id, alice, "")
		if !strings.Contains(string(r.body), `"stdin":true`) || !strings.Contains(string(r.body), `"shell":true`) {
			t.Errorf("capabilities: %s", r.body)
		}
	})

	t.Run("shell over WebSocket", func(t *testing.T) {
		out, exited, err := shellSession(ctx, client, alice, b.id)
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(out, "shell-42") || !strings.Contains(out, "size=43 132") || !exited {
			t.Errorf("shell output %q, exit message %v", out, exited)
		}
	})

	t.Run("shell refusals", func(t *testing.T) {
		// Without a token and with a bad one: nothing of the call runs.
		for name, token := range map[string]string{"no token": "", "a bad token": "not-a-token"} {
			_, _, err := shellSession(ctx, client, token, b.id)
			if connect.CodeOf(err) != connect.CodeUnauthenticated {
				t.Errorf("%s: %v", name, err)
			}
		}

		// Another principal's box does not exist.
		_, _, err := shellSession(ctx, client, bob, b.id)
		if connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("another principal: %v", err)
		}

		// A page of another origin cannot open the stream, with a valid
		// token or without; a page of the server's own host can.
		_, _, err = shellSession(ctx, wsBoxClient(base, "https://evil.example.com"), alice, b.id)
		if err == nil {
			t.Error("a page of another origin opened a shell")
		}

		out, _, err := shellSession(ctx, wsBoxClient(base, base), alice, b.id)
		if err != nil || !strings.Contains(out, "shell-42") {
			t.Errorf("a page of the server's own host: %q, %v", out, err)
		}

		// The old route and its ticket are gone.
		r := call(t, http.MethodGet, base+"/v1/boxes/"+b.id+"/shell", alice, "")
		if r.status != http.StatusNotFound && r.status != http.StatusMethodNotAllowed {
			t.Errorf("GET /v1/boxes/{id}/shell: status %d", r.status)
		}

		r = call(t, http.MethodPost, base+"/v1/boxes/"+b.id+":ticket", alice, `{"purpose":"BOX_TICKET_PURPOSE_SHELL"}`)
		if r.status != http.StatusBadRequest {
			t.Errorf("a shell ticket: status %d: %s", r.status, r.body)
		}
	})

	t.Run("stdin over WebSocket", func(t *testing.T) {
		run := func(command string, feed func(agentboxv1connect.BoxServiceExecuteCommandStreamClientStream)) *execEvents {
			cctx, cancel := context.WithTimeout(withToken(ctx, alice), 60*time.Second)
			defer cancel()

			stream, err := client.ExecuteCommandStream(cctx)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = stream.Close() }()

			if err = stream.Send(execStart(b.id, command)); err != nil {
				t.Fatal(err)
			}

			feed(stream)

			var events execEvents

			for {
				m, rerr := stream.Receive()
				if errors.Is(rerr, io.EOF) {
					return &events
				}

				if rerr != nil {
					t.Fatalf("%s: %v", command, rerr)
				}

				events.add(m.GetEvent())
			}
		}

		// The end of the request side is the end of the input.
		got := run("tr a-z A-Z; echo done >&2", func(s agentboxv1connect.BoxServiceExecuteCommandStreamClientStream) {
			_ = s.Send(execStdin("one\n"))
			_ = s.Send(execStdin("two\n"))
			_ = s.CloseSend()
		})
		if got.stdout.String() != "ONE\nTWO\n" || got.stderr.String() != "done\n" || got.exit == nil || got.exit.GetExitCode() != 0 {
			t.Errorf("half-close: stdout %q stderr %q exit %v", got.stdout.String(), got.stderr.String(), got.exit)
		}

		// close_stdin, with the stream still open; the input is binary safe.
		got = run("wc -c", func(s agentboxv1connect.BoxServiceExecuteCommandStreamClientStream) {
			_ = s.Send(&agentboxv1.ExecuteCommandStreamRequest{Input: &agentboxv1.ExecuteCommandStreamRequest_Stdin{
				Stdin: []byte{0x00, 0xff, 0x0a, 0x80},
			}})
			_ = s.Send(&agentboxv1.ExecuteCommandStreamRequest{Input: &agentboxv1.ExecuteCommandStreamRequest_CloseStdin{CloseStdin: true}})
		})
		if strings.TrimSpace(got.stdout.String()) != "4" || got.exit == nil || got.exit.GetExitCode() != 0 {
			t.Errorf("close_stdin: stdout %q exit %v", got.stdout.String(), got.exit)
		}

		// A command that answers what it reads, line by line.
		got = run(`while read -r line; do echo "got $line"; [ "$line" = bye ] && exit 7; done`,
			func(s agentboxv1connect.BoxServiceExecuteCommandStreamClientStream) {
				_ = s.Send(execStdin("hello\n"))
				_ = s.Send(execStdin("bye\n"))
			})
		if got.stdout.String() != "got hello\ngot bye\n" || got.exit == nil || got.exit.GetExitCode() != 7 {
			t.Errorf("interactive: stdout %q exit %v", got.stdout.String(), got.exit)
		}

		// A signal ends a command that would not end by itself.
		begin := time.Now()
		got = run("echo started; exec sleep 300", func(s agentboxv1connect.BoxServiceExecuteCommandStreamClientStream) {
			_ = s.Send(&agentboxv1.ExecuteCommandStreamRequest{Input: &agentboxv1.ExecuteCommandStreamRequest_Signal{
				Signal: agentboxv1.ExecSignal_EXEC_SIGNAL_TERM,
			}})
		})

		if got.exit == nil || got.exit.GetExitCode() == 0 || time.Since(begin) > 30*time.Second {
			t.Errorf("signal: exit %v after %s", got.exit, time.Since(begin))
		}
	})

	t.Run("stdin refusals", func(t *testing.T) {
		for name, tc := range map[string]struct {
			token string
			first *agentboxv1.ExecuteCommandStreamRequest
			want  connect.Code
		}{
			"no token":          {"", execStart(b.id, "cat"), connect.CodeUnauthenticated},
			"another principal": {bob, execStart(b.id, "cat"), connect.CodeNotFound},
			"not start first":   {alice, execStdin("x"), connect.CodeInvalidArgument},
			"an empty command":  {alice, execStart(b.id, ""), connect.CodeInvalidArgument},
			"an empty message":  {alice, &agentboxv1.ExecuteCommandStreamRequest{}, connect.CodeInvalidArgument},
		} {
			cctx, cancel := context.WithTimeout(withToken(ctx, tc.token), 30*time.Second)

			stream, err := client.ExecuteCommandStream(cctx)
			if err != nil {
				t.Fatal(err)
			}

			_ = stream.Send(tc.first)

			_, err = stream.Receive()
			if connect.CodeOf(err) != tc.want {
				t.Errorf("%s: %v, want %s", name, err, tc.want)
			}

			_ = stream.Close()

			cancel()
		}
	})

	t.Run("gRPC", func(t *testing.T) {
		conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = conn.Close() }()

		gctx, cancel := context.WithTimeout(
			metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+alice), 60*time.Second)
		defer cancel()

		stream, err := agentboxv1.NewBoxServiceClient(conn).ExecuteCommandStream(gctx)
		if err != nil {
			t.Fatal(err)
		}

		_ = stream.Send(execStart(b.id, "cat"))
		_ = stream.Send(execStdin("over gRPC\n"))
		_ = stream.CloseSend()

		var events execEvents

		for {
			m, rerr := stream.Recv()
			if errors.Is(rerr, io.EOF) {
				break
			}

			if rerr != nil {
				t.Fatal(rerr)
			}

			events.add(m.GetEvent())
		}

		if events.stdout.String() != "over gRPC\n" || events.exit == nil || events.exit.GetExitCode() != 0 {
			t.Errorf("stdout %q exit %v", events.stdout.String(), events.exit)
		}

		// The same call without a token.
		stream, err = agentboxv1.NewBoxServiceClient(conn).ExecuteCommandStream(ctx)
		if err == nil {
			_ = stream.Send(execStart(b.id, "cat"))
			_, err = stream.Recv()
		}

		if status.Code(err) != codes.Unauthenticated {
			t.Errorf("without a token: %v", err)
		}
	})

	t.Run("the SDKs", func(t *testing.T) {
		sdkStreams(t, base, alice, b.id)
	})

	t.Run("a caller that stops reading", func(t *testing.T) {
		slowReader(t, base, alice, b.id)
	})

	t.Run("a port WebSocket on the sandbox host", func(t *testing.T) {
		// Upgrades for a sandbox host are not Connect calls and are not
		// taken by a WebSocket route of the main domain: the port proxy
		// serves them. With the local daemon every port is the daemon, whose
		// /shell is a WebSocket.
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		//nolint:bodyclose // Dial closes the response body
		conn, res, err := websocket.Dial(dctx, "ws"+strings.TrimPrefix(base, "http")+"/shell", &websocket.DialOptions{
			Host:       b.portHost(),
			HTTPHeader: http.Header{"Authorization": {"Bearer " + alice}},
		})
		if err != nil {
			code := 0
			if res != nil {
				code = res.StatusCode
			}

			t.Fatalf("handshake: status %d: %v", code, err)
		}

		defer func() { _ = conn.CloseNow() }()

		if err = conn.Write(dctx, websocket.MessageBinary, []byte("echo port-$((6*7)); exit\n")); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer

		for {
			_, data, rerr := conn.Read(dctx)
			if rerr != nil {
				break
			}

			out.Write(data)
		}

		if !strings.Contains(out.String(), "port-42") {
			t.Errorf("output through the port: %q", out.String())
		}

		// The same path on a sandbox host that is no box is not a call.
		//nolint:bodyclose // Dial closes the response body
		_, res, err = websocket.Dial(dctx, "ws"+strings.TrimPrefix(base, "http")+agentboxv1connect.BoxServiceShellProcedure,
			&websocket.DialOptions{
				Host:         "nothing." + liveSandboxDomain,
				Subprotocols: []string{"connectrpc.1+json"},
			})
		if err == nil || res == nil || res.StatusCode != http.StatusNotFound {
			t.Errorf("a Connect upgrade on a sandbox host: %v", err)
		}
	})

	t.Run("the directory and the end of the box", func(t *testing.T) {
		streamsAndTheBox(ctx, t, client, base, alice, b.id)
	})
}

// streamsAndTheBox checks two things the streams share with the other calls
// of a box. They start where commands start (the workspace of the box, which
// is the mounted one when the box has a mount). And they end with their box:
// stopping it ends an open shell and an open command with the word
// box_ended, long before the watchdog of a stalled send. It stops the box.
func streamsAndTheBox(
	ctx context.Context, t *testing.T, client agentboxv1connect.BoxServiceClient, base, token, boxID string,
) {
	t.Helper()

	ctx, cancel := context.WithTimeout(withToken(ctx, token), 60*time.Second)
	defer cancel()

	r := call(t, http.MethodPost, base+"/v1/boxes/"+boxID+":executeCommand", token, `{"command":"pwd -P"}`)

	var dir string

	for line := range strings.SplitSeq(string(r.body), "\n") {
		var m struct {
			Result struct {
				Event struct {
					Stdout string `json:"stdout"`
				} `json:"event"`
			} `json:"result"`
		}

		if json.Unmarshal([]byte(line), &m) == nil && m.Result.Event.Stdout != "" {
			dir = strings.TrimSpace(m.Result.Event.Stdout)
		}
	}

	if dir == "" {
		t.Fatalf("ExecuteCommand pwd: %d %s", r.status, r.body)
	}

	// A command with standard input: where it starts, then left waiting.
	cmd, err := client.ExecuteCommandStream(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = cmd.Close() }()

	if err = cmd.Send(execStart(boxID, "pwd -P; cat")); err != nil {
		t.Fatal(err)
	}

	m, err := cmd.Receive()
	if err != nil || strings.TrimSpace(m.GetEvent().GetStdout()) != dir {
		t.Fatalf("ExecuteCommandStream starts in %q, %v; ExecuteCommand in %q", m.GetEvent().GetStdout(), err, dir)
	}

	// A shell: where it starts, then left open.
	sh, err := client.Shell(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = sh.Close() }()

	for _, in := range []*agentboxv1.ShellRequest{
		{Input: &agentboxv1.ShellRequest_Start{Start: &agentboxv1.ShellStart{BoxId: boxID}}},
		shellData("echo dir=$(pwd -P)=\n"),
	} {
		if err = sh.Send(in); err != nil {
			t.Fatal(err)
		}
	}

	var printed strings.Builder

	for !strings.Contains(printed.String(), "dir="+dir+"=") {
		out, rerr := sh.Receive()
		if rerr != nil {
			t.Fatalf("the shell does not start in %q: %v\n%s", dir, rerr, printed.String())
		}

		printed.Write(out.GetData())
	}

	begin := time.Now()

	if r = call(t, http.MethodPost, base+"/v1/boxes/"+boxID+":stop", token, "{}"); r.status != http.StatusOK {
		t.Fatalf("stop: %d %s", r.status, r.body)
	}

	ends := map[string]func() error{
		"Shell": func() error {
			for {
				if _, rerr := sh.Receive(); rerr != nil {
					return rerr
				}
			}
		},
		"ExecuteCommandStream": func() error {
			for {
				if _, rerr := cmd.Receive(); rerr != nil {
					return rerr
				}
			}
		},
	}

	for name, end := range ends {
		rerr := end()
		if connect.CodeOf(rerr) != connect.CodeFailedPrecondition || !strings.Contains(rerr.Error(), "box_ended") {
			t.Errorf("%s after the stop: %v, want failed_precondition box_ended", name, rerr)
		}
	}

	if took := time.Since(begin); took > 10*time.Second {
		t.Errorf("the streams ended %s after the stop", took)
	}

	// And a stopped box takes no new stream.
	_, _, err = shellSession(ctx, client, token, boxID)
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("Shell on a stopped box: %v", err)
	}
}

// sdkStreams runs the live stream test of each SDK of this repository against
// the server of the test: their own clients, over the same WebSocket calls.
// The Go one always runs. The Python one needs an interpreter that has the
// SDK's dependencies (AGENTBOX_SDK_PYTHON names it), the TypeScript one a
// node that runs TypeScript and has a WebSocket (24 or later).
func sdkStreams(t *testing.T, base, token, boxID string) {
	t.Helper()

	sdk, err := filepath.Abs(filepath.Join("..", "..", "..", "sdk"))
	if err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(), "AGENTBOX_URL="+base, "AGENTBOX_TOKEN="+token, "AGENTBOX_BOX_ID="+boxID)

	run := func(t *testing.T, dir, pass string, name string, args ...string) {
		t.Helper()

		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()

		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir = filepath.Join(sdk, dir)
		cmd.Env = env

		out, err := cmd.CombinedOutput()
		// A skipped test also exits with zero: the output must name a pass.
		if err != nil || !strings.Contains(string(out), pass) {
			t.Errorf("%s %v: %v\n%s", name, args, err, out)
		}
	}

	t.Run("go", func(t *testing.T) {
		run(t, "go", "--- PASS: TestLiveStreams", "go", "test", "-count=1", "-v", "-run", "^TestLiveStreams$", ".")
	})

	t.Run("python", func(t *testing.T) {
		python := os.Getenv("AGENTBOX_SDK_PYTHON")
		if python == "" {
			t.Skip("AGENTBOX_SDK_PYTHON is not set")
		}

		run(t, "python", "1 passed", python, "-m", "pytest", "-q", "-k", "test_live_streams", "tests/test_streams.py")
	})

	t.Run("typescript", func(t *testing.T) {
		probe := "process.exit(typeof WebSocket === 'function' && +process.versions.node.split('.')[0] >= 24 ? 0 : 1)"
		if exec.CommandContext(t.Context(), "node", "-e", probe).Run() != nil {
			t.Skip("no node 24 or later")
		}

		run(t, "typescript", "# pass 1", "node", "--test", "--test-reporter=tap",
			"--test-name-pattern=^live streams$", "test/streams.test.ts")
	})
}

// slowReader opens ExecuteCommandStream over a raw WebSocket, starts a
// command that prints without end and reads nothing. The server must end
// the call and the command by itself.
func slowReader(t *testing.T, base, token, boxID string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	// A small receive buffer, so that the server's writes block soon.
	dialer := &net.Dialer{Control: smallReceiveBuffer}
	hc := &http.Client{Transport: &http.Transport{DialContext: dialer.DialContext}}

	//nolint:bodyclose // Dial closes the response body
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+agentboxv1connect.BoxServiceExecuteCommandStreamProcedure,
		&websocket.DialOptions{HTTPClient: hc, Subprotocols: []string{"connectrpc.1+json"}})
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.CloseNow() }()

	conn.SetReadLimit(-1)

	// RFC 008: M carries the request headers, then one B per message.
	err = conn.Write(ctx, websocket.MessageText, []byte(`M[["authorization","Bearer `+token+`"]]`))
	if err != nil {
		t.Fatal(err)
	}

	start, _ := protojson.Marshal(execStart(boxID, "echo $$ > yes.pid; exec yes 0123456789012345678901234567890123456789"))

	err = conn.Write(ctx, websocket.MessageText, append([]byte("B"), start...))
	if err != nil {
		t.Fatal(err)
	}

	// Reading nothing. The command is ended by the server: its process is
	// gone, well before the test's own deadline.
	pid := ""
	gone := false

	for range 150 {
		time.Sleep(200 * time.Millisecond)

		r := call(t, http.MethodPost, base+"/v1/boxes/"+boxID+":executeCommand", token,
			`{"command":"cat yes.pid 2>/dev/null && kill -0 $(cat yes.pid) 2>/dev/null && echo alive"}`)

		switch out := string(r.body); {
		case strings.Contains(out, "alive"):
			pid = "seen"
		case pid != "":
			gone = true
		}

		if gone {
			break
		}
	}

	if pid == "" {
		t.Fatal("the command never started")
	}

	if !gone {
		t.Fatal("the command of a caller that reads nothing was not ended")
	}

	// What the caller finds when it reads again: the buffered output, then
	// the end of the connection, not an endless stream.
	rctx, rcancel := context.WithTimeout(ctx, 20*time.Second)
	defer rcancel()

	for {
		_, _, rerr := conn.Read(rctx)
		if rerr != nil {
			if errors.Is(rerr, context.DeadlineExceeded) {
				t.Error("the connection was still delivering output")
			}

			break
		}
	}
}

// smallReceiveBuffer shrinks the receive buffer of a client socket.
func smallReceiveBuffer(_, _ string, c syscall.RawConn) error {
	var serr error

	err := c.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096)
	})
	if err != nil {
		return err
	}

	return serr
}

// A WebSocket handshake is HTTP/1.1, so the Gateway must send the handshake
// of every procedure that is served over WebSocket (the client and
// bidirectional streams of agentbox.v1) to the HTTP/1.1 port. The chart
// lists them; this keeps the list equal to the protos.
func TestChartRoutesEveryWebSocketProcedure(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "charts", "templates", "_helpers.tpl"))
	if err != nil {
		t.Fatal(err)
	}

	_, list, found := strings.Cut(string(raw), `define "agentbox.webSocketProcedures"`)
	if !found {
		t.Fatal("the chart has no agentbox.webSocketProcedures")
	}

	list, _, _ = strings.Cut(list, "{{- end")

	var routed []string

	for line := range strings.SplitSeq(list, "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "- "); ok {
			routed = append(routed, p)
		}
	}

	var served []string

	for _, file := range []protoreflect.FileDescriptor{
		agentboxv1.File_agentbox_v1_agent_proto, agentboxv1.File_agentbox_v1_browser_proto,
		agentboxv1.File_agentbox_v1_search_proto, agentboxv1.File_agentbox_v1_toolset_proto,
		agentboxv1.File_agentbox_v1_box_proto,
	} {
		services := file.Services()
		for i := range services.Len() {
			methods := services.Get(i).Methods()
			for j := range methods.Len() {
				if m := methods.Get(j); m.IsStreamingClient() {
					served = append(served, "/"+string(services.Get(i).FullName())+"/"+string(m.Name()))
				}
			}
		}
	}

	slices.Sort(routed)
	slices.Sort(served)

	if !slices.Equal(routed, served) {
		t.Errorf("the chart routes %v over HTTP/1.1, the protos have the client streams %v", routed, served)
	}
}

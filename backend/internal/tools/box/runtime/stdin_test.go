package runtime

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// fedInput is one call the fake daemon received for its fed process.
type fedInput struct {
	method string
	stdin  []byte
	signal string
}

// fed holds, per fake endpoint, the inputs of the one process it feeds.
var fed sync.Map // *fakeEndpoint -> chan fedInput

func (f *fakeEndpoint) fedInputs() chan fedInput {
	ch, _ := fed.LoadOrStore(f, make(chan fedInput, 16))

	return ch.(chan fedInput) //nolint:forcetypeassert // the only type stored
}

// serveFed is the rest of a Start whose command is "feed": like cat, it
// prints what it is sent on standard input and exits when that ends; a
// signal ends it with 143. Without a standard input it exits at once.
func (f *fakeEndpoint) serveFed(w http.ResponseWriter, hasStdin bool) {
	event := func(v map[string]any) {
		writeEnvelope(w, 0, map[string]any{"event": v})

		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}

	event(map[string]any{"keepalive": map[string]any{}}) // flushes the start event

	code := 0

	for hasStdin {
		in := <-f.fedInputs()

		if in.method == "SendInput" {
			event(map[string]any{"data": map[string]any{"stdout": in.stdin}})

			continue
		}

		if in.method == "SendSignal" {
			code = 143
		}

		break
	}

	event(map[string]any{"end": map[string]any{"exitCode": code, "exited": true, "status": "exited"}})
	writeEnvelope(w, 2, map[string]any{})
}

// serveInput answers the three unary calls that feed a process.
func (f *fakeEndpoint) serveInput(w http.ResponseWriter, r *http.Request) bool {
	method, ok := strings.CutPrefix(r.URL.Path, "/process.Process/")
	if !ok || (method != "SendInput" && method != "CloseStdin" && method != "SendSignal") {
		return false
	}

	var req struct {
		Process struct {
			Pid uint32 `json:"pid"`
		} `json:"process"`
		Input struct {
			Stdin []byte `json:"stdin"`
		} `json:"input"`
		Signal string `json:"signal"`
	}

	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &req)

	w.Header().Set("Content-Type", "application/json")

	if req.Process.Pid != 7 {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"not_found","message":"process not found"}`))

		return true
	}

	f.fedInputs() <- fedInput{method: method, stdin: req.Input.Stdin, signal: req.Signal}

	_, _ = w.Write([]byte(`{}`))

	return true
}

// A command with input is fed through the daemon's SendInput, CloseStdin and
// SendSignal, in order, addressed to the process the daemon reported.
func TestBoxdExecuteWithStdin(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, inputs []box.CommandInput, closeChannel bool) (string, *box.Exit, *fakeEndpoint) {
		t.Helper()

		b, _, ep, s, _ := newBoxd(t, nil)
		if err := b.Start(t.Context(), s); err != nil {
			t.Fatal(err)
		}

		input := make(chan box.CommandInput)

		go func() {
			for _, in := range inputs {
				input <- in
			}

			if closeChannel {
				close(input)
			}
		}()

		var events []box.Event

		err := b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "feed", Input: input}, collect(&events))
		if err != nil {
			t.Fatal(err)
		}

		stdout, _, exit := outputOf(events)

		return stdout, exit, ep
	}

	t.Run("the end of the input closes stdin", func(t *testing.T) {
		t.Parallel()

		stdout, exit, ep := run(t, []box.CommandInput{{Stdin: []byte("one ")}, {Stdin: []byte{0xff, 0x00}}}, true)
		if stdout != "one \xff\x00" || exit == nil || exit.Code != 0 {
			t.Fatalf("stdout %q exit %+v", stdout, exit)
		}

		var paths []string

		for _, r := range ep.all() {
			if method, ok := strings.CutPrefix(r.Path, "/process.Process/"); ok {
				paths = append(paths, method)

				if r.Header.Get(sessionHeader) == "" {
					t.Errorf("%s was sent without the session header", r.Path)
				}
			}
		}

		if got := strings.Join(paths, ","); got != "Start,SendInput,SendInput,CloseStdin" {
			t.Errorf("daemon calls = %s", got)
		}
	})

	t.Run("close_stdin, once", func(t *testing.T) {
		t.Parallel()

		stdout, exit, _ := run(t, []box.CommandInput{{Stdin: []byte("x"), CloseStdin: true}, {Stdin: []byte("dropped")}}, true)
		if stdout != "x" || exit == nil || exit.Code != 0 {
			t.Fatalf("stdout %q exit %+v", stdout, exit)
		}
	})

	t.Run("a signal", func(t *testing.T) {
		t.Parallel()

		stdout, exit, _ := run(t, []box.CommandInput{{Stdin: []byte("x")}, {Signal: box.SignalTerm}}, false)
		if stdout != "x" || exit == nil || exit.Code != 143 {
			t.Fatalf("stdout %q exit %+v", stdout, exit)
		}
	})
}

// Only the boxd mode can feed a command, and says so.
func TestStdinCapability(t *testing.T) {
	t.Parallel()

	b, _ := New(nil).(*Backend)

	if !b.Capabilities(testEnv(daemonBoxd)).Stdin || b.Capabilities(testEnv("")).Stdin {
		t.Fatal("stdin: the boxd mode only")
	}

	input := make(chan box.CommandInput)

	err := b.ExecuteCommand(t.Context(), testSession(testEnv("")), box.CommandRequest{Command: "cat", Input: input}, nil)
	if !core.IsCode(err, core.CodeUnsupported) || !strings.HasPrefix(core.AsError(err).Message, "stdin_not_supported") {
		t.Fatalf("command mode with input: %v", err)
	}
}

package runtime

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

func withCode(env *config.Environment) {
	env.Runtime.Code.Python = &config.CodeLanguage{Command: []string{"python3", "-X", "utf8"}}
	env.Runtime.Code.Timeout = config.Duration(90 * time.Second)
}

func (f *fakeEndpoint) setCode(h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.code = h
}

func codeLineOf(key string, data []byte) string {
	return fmt.Sprintf("{%q:%q}\n", key, base64.StdEncoding.EncodeToString(data))
}

func TestCodeCapability(t *testing.T) {
	t.Parallel()

	b := New(nil)

	env := testEnv(daemonBoxd)
	withCode(env)

	if got := b.Capabilities(env); !got.ExecuteCode || !got.ExecuteCommand || !got.Shell {
		t.Fatalf("boxd with an interpreter: %+v", got)
	}

	// The command mode has no daemon to keep an interpreter.
	env = testEnv("")
	withCode(env)

	if got := b.Capabilities(env); got.ExecuteCode {
		t.Fatalf("command mode: %+v", got)
	}
}

func TestBoxdExecuteCode(t *testing.T) {
	t.Parallel()

	b, _, ep, s, _ := newBoxd(t, withCode)
	if err := b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	var asked map[string]any

	// "水" is cut between two chunks; the last chunk ends in half a character.
	water := []byte("水")

	ep.setCode(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &asked)

		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, codeLineOf("stdout", append([]byte("a"), water[:1]...)))
		_, _ = io.WriteString(w, `{"keepalive":true}`+"\n")
		_, _ = io.WriteString(w, codeLineOf("stdout", append(water[1:], "b\n"...)))
		_, _ = io.WriteString(w, codeLineOf("stderr", []byte("warn\n\xff")))
		_, _ = io.WriteString(w, codeLineOf("stdout", water[:2]))
		_, _ = io.WriteString(w, `{"exit":{"code":3,"error":"","restarted":false,"seconds":0.1}}`+"\n")
	})

	var events []box.Event

	err := b.ExecuteCode(t.Context(), s,
		box.CodeRequest{Language: box.LangPython, Code: "print(1)", ClearContext: true}, collect(&events))
	if err != nil {
		t.Fatal(err)
	}

	stdout, stderr, exit := outputOf(events)
	if stdout != "a水b\n\uFFFD" || stderr != "warn\n\uFFFD" || exit == nil || exit.Code != 3 || exit.Error != "" {
		t.Fatalf("stdout %q stderr %q exit %+v", stdout, stderr, exit)
	}

	if events[len(events)-1].Exit == nil {
		t.Fatal("the exit is not the last event")
	}

	if asked["language"] != "python" || asked["code"] != "print(1)" || asked["clearContext"] != true ||
		asked["timeoutSeconds"] != float64(90) || fmt.Sprint(asked["command"]) != "[python3 -X utf8]" {
		t.Fatalf("the daemon was asked %v", asked)
	}

	if r := ep.last(); r.Method != http.MethodPost || r.Path != "/code" || r.Header.Get("Authorization") == "" ||
		!strings.HasPrefix(r.Header.Get(sessionHeader), "box-") {
		t.Fatalf("request: %+v", r)
	}

	// A timeout is an exit with its reason, as for a command.
	ep.setCode(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"exit":{"code":-1,"error":"timed out after 90s","restarted":true}}`+"\n")
	})

	events = nil
	if err = b.ExecuteCode(t.Context(), s, box.CodeRequest{Language: box.LangPython, Code: "x"}, collect(&events)); err != nil {
		t.Fatal(err)
	}

	if _, _, exit = outputOf(events); exit == nil || exit.Code != -1 || exit.Error != "timed out after 90s" {
		t.Fatalf("exit %+v", exit)
	}
}

func TestBoxdExecuteCodeRefusals(t *testing.T) {
	t.Parallel()

	b, _, ep, s, _ := newBoxd(t, withCode)
	if err := b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	python := box.CodeRequest{Language: box.LangPython, Code: "1"}
	run := func(req box.CodeRequest) error {
		return b.ExecuteCode(t.Context(), s, req, func(box.Event) {})
	}

	// A daemon older than 0.8.0.
	err := run(python)
	if !core.IsCode(err, core.CodeUnsupported) || !strings.Contains(err.Error(), "interpreter_not_available") {
		t.Fatalf("a daemon without /code: %v", err)
	}

	// Another language never reaches the daemon.
	before := len(ep.all())

	err = run(box.CodeRequest{Language: box.LangJavaScript, Code: "1"})
	if !core.IsCode(err, core.CodeUnsupported) || !strings.Contains(err.Error(), "language_not_supported") || len(ep.all()) != before {
		t.Fatalf("javascript: %v", err)
	}

	answer := func(status int, body string) {
		ep.setCode(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		})
	}

	answer(http.StatusUnprocessableEntity, `{"code":"interpreter_not_available","message":"python3 is not in this image"}`)

	err = run(python)
	if !core.IsCode(err, core.CodeUnsupported) || !strings.Contains(err.Error(), "interpreter_not_available: python3 is not in this image") {
		t.Fatalf("no interpreter in the image: %v", err)
	}

	answer(http.StatusBadRequest, `{"code":400,"message":"code is larger than 1048576 bytes"}`)

	if err = run(python); !core.IsCode(err, core.CodeInvalid) {
		t.Fatalf("a bad request: %v", err)
	}

	answer(http.StatusInternalServerError, "")

	if err = run(python); !core.IsCode(err, core.CodeInternal) {
		t.Fatalf("a daemon error: %v", err)
	}

	// An answer that ends without an exit: the result is not known, and the
	// output that came is not thrown away.
	answer(http.StatusOK, codeLineOf("stdout", []byte("half")))

	var events []box.Event

	err = b.ExecuteCode(t.Context(), s, python, collect(&events))
	if !core.IsCode(err, core.CodeUnavailable) || !strings.Contains(err.Error(), "not known") {
		t.Fatalf("an answer without an exit: %v", err)
	}

	if stdout, _, exit := outputOf(events); stdout != "half" || exit != nil {
		t.Fatalf("stdout %q exit %+v", stdout, exit)
	}

	// An environment without an interpreter stays a box of commands.
	plain, _, _, ps, _ := newBoxd(t, nil)

	err = plain.ExecuteCode(t.Context(), ps, python, func(box.Event) {})
	if !core.IsCode(err, core.CodeUnsupported) || strings.Contains(err.Error(), "interpreter_not_available") {
		t.Fatalf("no code configured: %v", err)
	}
}

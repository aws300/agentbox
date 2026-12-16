package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// newCommand returns a backend in command mode whose commands run in a local
// shell, with a temporary working directory, and a started session.
func newCommand(t *testing.T) (*Backend, *fakeAgentCore, box.Session) {
	t.Helper()
	requireBash(t)

	ac := &fakeAgentCore{shell: true}

	b, _ := New(nil).(*Backend)
	b.agentCore = ac.factory()

	env := testEnv("")
	env.Runtime.Workdir = filepath.Join(t.TempDir(), "work dir's")

	s := testSession(env)
	b.Prepare(env, s.Record)

	tgt, _ := targetOf(s)
	t.Cleanup(func() { _ = os.Remove(marker(tgt)) })

	err := b.Start(t.Context(), s)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	return b, ac, s
}

func TestPrepareGeneratesAValidSessionID(t *testing.T) {
	t.Parallel()

	b, _ := New(nil).(*Backend)
	rec := &core.Record{}
	b.Prepare(testEnv(""), rec)

	id := rec.Downstream[keySessionID]

	// 33 to 256 characters on the way in, [a-zA-Z0-9][a-zA-Z0-9-_]* and at
	// most 100 on the way back.
	if len(id) < 33 || len(id) > 100 || !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`).MatchString(id) {
		t.Fatalf("session id %q", id)
	}

	b.Prepare(testEnv(""), rec)

	if rec.Downstream[keySessionID] != id {
		t.Fatal("Prepare replaced an existing session id")
	}

	other := &core.Record{}
	b.Prepare(testEnv(""), other)

	if other.Downstream[keySessionID] == id {
		t.Fatal("two boxes share a session id")
	}
}

func TestCapabilities(t *testing.T) {
	t.Parallel()

	b := New(nil)

	got := b.Capabilities(testEnv(""))
	if got.ExecuteCode || !got.ExecuteCommand || !got.Files || !got.BinaryFiles || got.Shell || len(got.Ports) != 0 {
		t.Fatalf("command mode: %+v", got)
	}

	got = b.Capabilities(testEnv(daemonBoxd))
	if got.ExecuteCode || !got.ExecuteCommand || !got.BinaryFiles || !got.Shell || len(got.Ports) != 1 || got.Ports[0] != 8081 {
		t.Fatalf("boxd mode: %+v", got)
	}

	err := b.ExecuteCode(t.Context(), testSession(testEnv("")), box.CodeRequest{}, nil)
	if !core.IsCode(err, core.CodeUnsupported) {
		t.Fatalf("ExecuteCode: %v", err)
	}
}

func TestCommandModeStartIsRepeatable(t *testing.T) {
	t.Parallel()

	b, ac, s := newCommand(t)

	if st, err := os.Stat(s.Env.Runtime.Workdir); err != nil || !st.IsDir() {
		t.Fatalf("Start did not create the working directory: %v", err)
	}

	if err := b.Start(t.Context(), s); err != nil {
		t.Fatalf("second Start: %v", err)
	}

	if len(ac.invokes) != 0 {
		t.Fatal("command mode must not need the invocation endpoint")
	}

	for _, c := range ac.commands {
		if len(c) > maxCommandLength || strings.ContainsAny(c, "'$`\\") {
			t.Fatalf("command %q is not safe for any tokenizer", c)
		}
	}
}

func TestCommandModeExecute(t *testing.T) {
	t.Parallel()

	b, ac, s := newCommand(t)

	var events []box.Event

	err := b.ExecuteCommand(t.Context(), s, box.CommandRequest{
		Command: `echo "it's $(pwd)"; echo warn >&2; exit 7`,
		Timeout: 90 * time.Second,
	}, collect(&events))
	if err != nil {
		t.Fatal(err)
	}

	stdout, stderr, exit := outputOf(events)
	if stdout != "it's "+s.Env.Runtime.Workdir+"\n" || stderr != "warn\n" {
		t.Fatalf("stdout %q stderr %q", stdout, stderr)
	}

	if exit == nil || exit.Code != 7 || events[len(events)-1].Exit == nil {
		t.Fatalf("exit %+v, events %+v", exit, events)
	}

	if got := ac.timeouts[len(ac.timeouts)-1]; got != 90*time.Second {
		t.Fatalf("timeout %s", got)
	}

	// A syntax error is the command's failure, not the wrapper's.
	events = nil

	err = b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: `echo "unterminated`}, collect(&events))
	if _, _, exit = outputOf(events); err != nil || exit == nil || exit.Code == 0 {
		t.Fatalf("syntax error: err %v exit %+v", err, exit)
	}

	if got := ac.timeouts[len(ac.timeouts)-1]; got != defaultCommandTimeout {
		t.Fatalf("default timeout %s", got)
	}
}

func TestCommandModeRefusesBadRequests(t *testing.T) {
	t.Parallel()

	b, ac, s := newCommand(t)
	before := len(ac.commands)

	for name, req := range map[string]box.CommandRequest{
		"empty":    {Command: "  "},
		"too long": {Command: strings.Repeat("x", maxCommandLength)},
		"timeout":  {Command: "true", Timeout: maxCommandTimeout + time.Second},
	} {
		err := b.ExecuteCommand(t.Context(), s, req, func(box.Event) {})
		if !core.IsCode(err, core.CodeInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}

	if len(ac.commands) != before {
		t.Fatal("a refused request reached AgentCore")
	}
}

func TestCommandModeTimedOutAndUnknownResult(t *testing.T) {
	t.Parallel()

	ac := &fakeAgentCore{script: func(_ string, output func(string, string)) (int, bool, error) {
		output("partial", "")

		return -1, true, nil
	}}

	b, _ := New(nil).(*Backend)
	b.agentCore = ac.factory()

	s := testSession(testEnv(""))
	b.Prepare(s.Env, s.Record)

	var events []box.Event

	err := b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "sleep 9999"}, collect(&events))
	if err != nil {
		t.Fatal(err)
	}

	if stdout, _, exit := outputOf(events); stdout != "partial" || exit == nil || exit.Error != "timed out" {
		t.Fatalf("events %+v", events)
	}

	// A stream that breaks is an unknown result, and the command is not
	// sent again.
	ac.script = func(string, func(string, string)) (int, bool, error) { return 0, false, errNoExit }
	sent := len(ac.commands)

	err = b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "deploy"}, func(box.Event) {})
	if !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("broken stream: %v", err)
	}

	if len(ac.commands) != sent+1 {
		t.Fatalf("the command was sent %d times", len(ac.commands)-sent)
	}
}

func TestCommandModeDetectsARecreatedSession(t *testing.T) {
	t.Parallel()

	b, ac, s := newCommand(t)

	// The session ended; AWS creates a new, empty one under the same id on
	// the next call. It has no marker.
	tgt, _ := targetOf(s)
	if err := os.Remove(marker(tgt)); err != nil {
		t.Fatal(err)
	}

	var events []box.Event

	err := b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "touch should-not-exist"}, collect(&events))
	if !errors.Is(err, box.ErrSessionGone) {
		t.Fatalf("err = %v, want ErrSessionGone", err)
	}

	if len(events) != 0 {
		t.Fatalf("the marker check leaked into the output: %+v", events)
	}

	if _, serr := os.Stat(filepath.Join(s.Env.Runtime.Workdir, "should-not-exist")); serr == nil {
		t.Fatal("the command ran in the recreated session")
	}

	if _, rerr := b.ReadFiles(t.Context(), s, []string{"x"}); !errors.Is(rerr, box.ErrSessionGone) {
		t.Fatalf("ReadFiles: %v", rerr)
	}

	// The probe says so too, and ends the session it woke up.
	exists, err := b.Probe(t.Context(), s)
	if err != nil || exists {
		t.Fatalf("Probe = %v, %v", exists, err)
	}

	if len(ac.stops) != 1 {
		t.Fatalf("stops = %v", ac.stops)
	}

	// A command that itself exits 125 is not mistaken for it.
	if err = b.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	events = nil

	err = b.ExecuteCommand(t.Context(), s, box.CommandRequest{Command: "echo oops >&2; exit 125"}, collect(&events))
	if _, stderr, exit := outputOf(events); err != nil || exit == nil || exit.Code != 125 || stderr != "oops\n" {
		t.Fatalf("exit 125: err %v events %+v", err, events)
	}

	if exists, err = b.Probe(t.Context(), s); err != nil || !exists {
		t.Fatalf("Probe of a live session = %v, %v", exists, err)
	}
}

func TestCommandModeFiles(t *testing.T) {
	t.Parallel()

	b, ac, s := newCommand(t)
	ctx := t.Context()

	big := make([]byte, 3*writeChunk+17)
	_, _ = rand.Read(big)

	files := []box.File{
		{Path: "notes/it's a file.txt", Text: "héllo\nworld\n"},
		{Path: "bin/blob", Data: big, Binary: true},
		{Path: "empty"},
		{Path: filepath.Join(s.Env.Runtime.Workdir, "abs.txt"), Text: "absolute"},
	}

	if err := b.WriteFiles(ctx, s, files); err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}

	for _, c := range ac.commands {
		if len(c) > maxCommandLength {
			t.Fatalf("a command of %d bytes exceeds the API limit", len(c))
		}
	}

	onDisk, err := os.ReadFile(filepath.Join(s.Env.Runtime.Workdir, "bin/blob"))
	if err != nil || !bytes.Equal(onDisk, big) {
		t.Fatalf("binary file on disk: %d bytes, %v", len(onDisk), err)
	}

	got, err := b.ReadFiles(ctx, s, []string{"notes/it's a file.txt", "bin/blob", "empty", "abs.txt"})
	if err != nil {
		t.Fatalf("ReadFiles: %v", err)
	}

	if got[0].Binary || got[0].Text != "héllo\nworld\n" {
		t.Fatalf("text file: %+v", got[0])
	}

	if !got[1].Binary || !bytes.Equal(got[1].Data, big) {
		t.Fatalf("binary file: binary=%v, %d bytes", got[1].Binary, len(got[1].Data))
	}

	if got[2].Text != "" || got[2].Binary || got[3].Text != "absolute" {
		t.Fatalf("empty %+v, absolute %+v", got[2], got[3])
	}

	// Overwriting replaces the content.
	if err = b.WriteFiles(ctx, s, []box.File{{Path: "bin/blob", Text: "small"}}); err != nil {
		t.Fatal(err)
	}

	if got, err = b.ReadFiles(ctx, s, []string{"bin/blob"}); err != nil || got[0].Text != "small" {
		t.Fatalf("after overwrite: %+v, %v", got, err)
	}

	if _, err = b.ReadFiles(ctx, s, []string{"missing"}); !core.IsCode(err, core.CodeNotFound) {
		t.Fatalf("missing file: %v", err)
	}

	if _, err = b.ReadFiles(ctx, s, []string{""}); !core.IsCode(err, core.CodeInvalid) {
		t.Fatalf("empty path: %v", err)
	}

	list, err := b.ListFiles(ctx, s, "")
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}

	names := map[string]box.FileInfo{}
	for _, fi := range list {
		names[filepath.Base(fi.Path)] = fi
	}

	if len(names) != 4 || !names["notes"].Directory || names["abs.txt"].Size != 8 || names["empty"].Directory {
		t.Fatalf("list = %+v", list)
	}

	if !strings.HasPrefix(list[0].Path, s.Env.Runtime.Workdir) {
		t.Fatalf("path %q is not absolute", list[0].Path)
	}

	if _, err = b.ListFiles(ctx, s, "nope"); !core.IsCode(err, core.CodeNotFound) {
		t.Fatalf("missing directory: %v", err)
	}

	err = b.RemoveFiles(ctx, s, []string{"notes", "empty", "never-existed"})
	if err != nil {
		t.Fatalf("RemoveFiles: %v", err)
	}

	if list, _ = b.ListFiles(ctx, s, "."); len(list) != 2 {
		t.Fatalf("after remove: %+v", list)
	}

	for _, p := range []string{"/", ".", s.Env.Runtime.Workdir} {
		if err = b.RemoveFiles(ctx, s, []string{p}); !core.IsCode(err, core.CodeInvalid) {
			t.Fatalf("remove %q: %v", p, err)
		}
	}
}

func TestStartAndStopErrors(t *testing.T) {
	t.Parallel()

	ac := &fakeAgentCore{script: func(string, func(string, string)) (int, bool, error) { return 1, false, nil }}

	b, _ := New(nil).(*Backend)
	b.agentCore = ac.factory()

	s := testSession(testEnv(""))

	// Without Prepare there is no session to act on.
	if err := b.Start(t.Context(), s); !core.IsCode(err, core.CodeInternal) {
		t.Fatalf("Start without a session id: %v", err)
	}

	if err := b.Stop(t.Context(), s); err != nil || len(ac.stops) != 0 {
		t.Fatalf("Stop without a session id: %v %v", err, ac.stops)
	}

	b.Prepare(s.Env, s.Record)
	id := s.Record.Downstream[keySessionID]

	// A failed initialisation ends the session and is a definite failure.
	if err := b.Start(t.Context(), s); !core.IsCode(err, core.CodeInternal) {
		t.Fatalf("Start with a failing init: %v", err)
	}

	if len(ac.stops) != 1 || ac.stops[0] != id+" stop-"+id {
		t.Fatalf("stops = %v", ac.stops)
	}

	// An unknown result is Unavailable.
	ac.err = context.DeadlineExceeded

	if err := b.Start(t.Context(), s); !core.IsCode(err, core.CodeUnavailable) {
		t.Fatalf("Start with an unknown result: %v", err)
	}

	// The stop token is fixed per session and long enough for the API.
	if token := "stop-" + id; len(token) < 33 || len(token) > 256 {
		t.Fatalf("client token %q", token)
	}
}

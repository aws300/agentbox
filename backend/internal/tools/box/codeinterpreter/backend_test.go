package codeinterpreter

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ac "github.com/aws/aws-sdk-go-v2/service/bedrockagentcore"
	actypes "github.com/aws/aws-sdk-go-v2/service/bedrockagentcore/types"
	"github.com/aws/smithy-go"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/tools/box"
)

// fakeClient is the AgentCore data plane as far as this backend uses it.
type fakeClient struct {
	mu        sync.Mutex
	byToken   map[string]string // client token -> session id
	names     map[string]string // session id -> name
	gone      map[string]bool
	starts    []*ac.StartCodeInterpreterSessionInput
	stops     []string
	invokes   []*ac.InvokeCodeInterpreterInput
	lists     int
	startErr  error
	invokeErr error
	listErr   error
	results   []actypes.CodeInterpreterResult
	block     chan struct{}
}

func newFakeClient() *fakeClient {
	return &fakeClient{byToken: map[string]string{}, names: map[string]string{}, gone: map[string]bool{}}
}

func apiError(code, msg string) error {
	return &smithy.GenericAPIError{Code: code, Message: msg}
}

func (f *fakeClient) Start(_ context.Context, in *ac.StartCodeInterpreterSessionInput) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.starts = append(f.starts, in)

	if f.startErr != nil {
		return "", "req-start", f.startErr
	}

	id, ok := f.byToken[aws.ToString(in.ClientToken)]
	if !ok {
		id = "S" + core.NewID()
		f.byToken[aws.ToString(in.ClientToken)] = id
		f.names[id] = aws.ToString(in.Name)
	}

	return id, "req-start", nil
}

func (f *fakeClient) Stop(_ context.Context, in *ac.StopCodeInterpreterSessionInput) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	id := aws.ToString(in.SessionId)
	f.stops = append(f.stops, id)

	if f.gone[id] || f.names[id] == "" {
		return "req-stop", apiError("ResourceNotFoundException", "session not found")
	}

	f.gone[id] = true

	return "req-stop", nil
}

func (f *fakeClient) Get(
	_ context.Context, in *ac.GetCodeInterpreterSessionInput,
) (actypes.CodeInterpreterSessionStatus, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	id := aws.ToString(in.SessionId)
	if f.names[id] == "" {
		return "", "req-get", apiError("ResourceNotFoundException", "no such session")
	}

	if f.gone[id] {
		return actypes.CodeInterpreterSessionStatusTerminated, "req-get", nil
	}

	return actypes.CodeInterpreterSessionStatusReady, "req-get", nil
}

func (f *fakeClient) List(
	_ context.Context, in *ac.ListCodeInterpreterSessionsInput,
) ([]actypes.CodeInterpreterSessionSummary, *string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.lists++

	if f.listErr != nil {
		return nil, nil, "req-list", f.listErr
	}

	// Two pages: unrelated sessions first, the real ones on the second.
	if in.NextToken == nil {
		return []actypes.CodeInterpreterSessionSummary{
			{SessionId: aws.String("other"), Name: aws.String("someone-else")},
		}, aws.String("page2"), "req-list", nil
	}

	var items []actypes.CodeInterpreterSessionSummary

	for id, name := range f.names {
		if !f.gone[id] {
			items = append(items, actypes.CodeInterpreterSessionSummary{SessionId: aws.String(id), Name: aws.String(name)})
		}
	}

	return items, nil, "req-list", nil
}

func (f *fakeClient) Invoke(
	ctx context.Context, in *ac.InvokeCodeInterpreterInput, each func(actypes.CodeInterpreterResult),
) (string, error) {
	f.mu.Lock()
	f.invokes = append(f.invokes, in)
	err, results, block := f.invokeErr, f.results, f.block
	f.mu.Unlock()

	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	if err != nil {
		return "req-invoke", err
	}

	for _, r := range results {
		each(r)
	}

	return "req-invoke", nil
}

type fixture struct {
	be     *Backend
	client *fakeClient
	env    *config.Environment
}

func newFixture() *fixture {
	c := newFakeClient()

	return &fixture{
		be:     New(WithClientFactory(func(aws.Config) Client { return c })),
		client: c,
		env:    &config.Environment{Name: "code", Backend: config.BackendCodeInterpreter},
	}
}

// session returns a prepared, not yet started record.
func (f *fixture) session() box.Session {
	now := time.Now()
	rec := &core.Record{
		ID: core.NewID(), Kind: core.RecordBox, CreatedAt: now, ExpiresAt: now.Add(90 * time.Minute),
		Downstream: map[string]string{},
	}
	f.be.Prepare(f.env, rec)

	return box.Session{Env: f.env, Record: rec}
}

func (f *fixture) started(t *testing.T) box.Session {
	t.Helper()

	s := f.session()

	err := f.be.Start(context.Background(), s)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	return s
}

func wantCode(t *testing.T, err error, code core.Code) {
	t.Helper()

	if !core.IsCode(err, code) {
		t.Fatalf("error = %v, want code %d", err, code)
	}
}

func TestCapabilities(t *testing.T) {
	t.Parallel()

	got := New().Capabilities(nil)
	if !got.ExecuteCode || !got.ExecuteCommand || !got.Files || got.BinaryFiles || got.Shell || len(got.Ports) != 0 {
		t.Fatalf("capabilities = %+v", got)
	}
}

func TestStartSendsStoredIdentifiers(t *testing.T) {
	t.Parallel()

	f := newFixture()
	s := f.session()
	ctx, trace := box.WithCallTrace(context.Background())

	// The identifiers satisfy the documented constraints of the API.
	token, name := s.Record.Downstream[KeyClientToken], s.Record.Downstream[KeySessionName]
	if !regexp.MustCompile(`^[a-zA-Z0-9](-*[a-zA-Z0-9]){32,255}$`).MatchString(token) || name == "" || len(name) > 100 {
		t.Fatalf("client token %q (%d), name %q", token, len(token), name)
	}

	err := f.be.Start(ctx, s)
	if err != nil {
		t.Fatal(err)
	}

	in := f.client.starts[0]
	if aws.ToString(in.CodeInterpreterIdentifier) != DefaultIdentifier || aws.ToString(in.ClientToken) != token ||
		aws.ToString(in.Name) != name || aws.ToInt32(in.SessionTimeoutSeconds) != 5400 {
		t.Fatalf("request = %+v", in)
	}

	id := s.Record.Downstream[KeySessionID]
	if id == "" || trace.LastAWSRequestID() != "req-start" {
		t.Fatalf("session id %q, request id %q", id, trace.LastAWSRequestID())
	}

	// A re-sent creation carries the same request and gets the same session.
	delete(s.Record.Downstream, KeySessionID)

	err = f.be.Start(ctx, s)
	if err != nil || s.Record.Downstream[KeySessionID] != id {
		t.Fatalf("retry: %v, session %q, want %q", err, s.Record.Downstream[KeySessionID], id)
	}

	again := f.client.starts[1]
	if aws.ToString(again.ClientToken) != token || aws.ToString(again.Name) != name ||
		aws.ToInt32(again.SessionTimeoutSeconds) != 5400 {
		t.Fatalf("retry request = %+v", again)
	}

	// The environment's interpreter and the limits of the lifetime.
	f.env.CodeInterpreter.Identifier = "custom-abc"
	long := f.session()
	long.Record.ExpiresAt = long.Record.CreatedAt.Add(48 * time.Hour)

	err = f.be.Start(ctx, long)
	if err != nil {
		t.Fatal(err)
	}

	in = f.client.starts[2]
	if aws.ToString(in.CodeInterpreterIdentifier) != "custom-abc" || aws.ToInt32(in.SessionTimeoutSeconds) != 28800 {
		t.Fatalf("request = %+v", in)
	}
}

func TestStartErrorClassification(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		err  error
		code core.Code
	}{
		{"access denied", apiError("AccessDeniedException", "no"), core.CodeForbidden},
		{"quota", apiError("ServiceQuotaExceededException", "too many"), core.CodeQuota},
		{"throttled", apiError("ThrottlingException", "slow down"), core.CodeQuota},
		{"bad interpreter", apiError("ResourceNotFoundException", "no interpreter"), core.CodeInternal},
		{"validation", apiError("ValidationException", "bad"), core.CodeInternal},
		// Everything that does not prove a refusal is an unknown result.
		{"server error", apiError("InternalServerException", "oops"), core.CodeUnavailable},
		{"conflict", apiError("ConflictException", "exists"), core.CodeUnavailable},
		{"timeout", context.DeadlineExceeded, core.CodeUnavailable},
		{"connection", errors.New("connection reset by peer"), core.CodeUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newFixture()
			f.client.startErr = tc.err
			s := f.session()

			err := f.be.Start(context.Background(), s)
			wantCode(t, err, tc.code)

			if s.Record.Downstream[KeySessionID] != "" {
				t.Fatal("a session id was stored for a failed creation")
			}

			// The downstream message is kept for logs, not shown.
			if strings.Contains(core.AsError(err).Message, "oops") || !errors.Is(err, tc.err) {
				t.Fatalf("message = %q", core.AsError(err).Message)
			}
		})
	}
}

func TestStopAndProbe(t *testing.T) {
	t.Parallel()

	f := newFixture()
	ctx := context.Background()
	s := f.started(t)
	id := s.Record.Downstream[KeySessionID]

	exists, err := f.be.Probe(ctx, s)
	if err != nil || !exists {
		t.Fatalf("Probe = %v, %v", exists, err)
	}

	err = f.be.Stop(ctx, s)
	if err != nil || len(f.client.stops) != 1 || f.client.stops[0] != id {
		t.Fatalf("Stop: %v, %v", err, f.client.stops)
	}

	// Stopping a session that is gone is not an error; probing says so.
	err = f.be.Stop(ctx, s)
	if err != nil {
		t.Fatalf("second Stop: %v", err)
	}

	exists, err = f.be.Probe(ctx, s)
	if err != nil || exists {
		t.Fatalf("Probe after stop = %v, %v", exists, err)
	}

	// A record whose creation response was lost: the session is found by
	// the name it was started with, and its id is put into the record.
	lost := f.started(t)
	lostID := lost.Record.Downstream[KeySessionID]
	delete(lost.Record.Downstream, KeySessionID)

	exists, err = f.be.Probe(ctx, lost)
	if err != nil || !exists || lost.Record.Downstream[KeySessionID] != lostID {
		t.Fatalf("Probe by name = %v, %v, id %q", exists, err, lost.Record.Downstream[KeySessionID])
	}

	delete(lost.Record.Downstream, KeySessionID)

	err = f.be.Stop(ctx, lost)
	if err != nil || f.client.stops[len(f.client.stops)-1] != lostID {
		t.Fatalf("Stop by name: %v, %v", err, f.client.stops)
	}

	// A creation that never reached AWS: nothing to find, nothing to stop.
	never := f.session()
	before := len(f.client.stops)

	exists, err = f.be.Probe(ctx, never)
	if err != nil || exists {
		t.Fatalf("Probe of nothing = %v, %v", exists, err)
	}

	err = f.be.Stop(ctx, never)
	if err != nil || len(f.client.stops) != before {
		t.Fatalf("Stop of nothing: %v", err)
	}

	// A failed lookup is an error, never "absent".
	f.client.listErr = errors.New("list failed")

	_, err = f.be.Probe(ctx, never)
	if err == nil {
		t.Fatal("a failed lookup was reported as absent")
	}
}

func text(s string) actypes.ContentBlock {
	return actypes.ContentBlock{Type: actypes.ContentBlockTypeText, Text: aws.String(s)}
}

func collect(events *[]box.Event) func(box.Event) {
	return func(ev box.Event) { *events = append(*events, ev) }
}

func TestExecuteCode(t *testing.T) {
	t.Parallel()

	f := newFixture()
	s := f.started(t)
	f.client.results = []actypes.CodeInterpreterResult{{
		Content: []actypes.ContentBlock{text("2\r\n")},
		StructuredContent: &actypes.ToolResultStructuredContent{
			Stdout: aws.String("2\r\n"), Stderr: aws.String(""), ExitCode: aws.Int32(0), ExecutionTime: aws.Float64(0.25),
		},
	}}

	var events []box.Event

	ctx, trace := box.WithCallTrace(context.Background())

	err := f.be.ExecuteCode(ctx, s, box.CodeRequest{Language: box.LangTypeScript, Code: "console.log(1+1)", ClearContext: true},
		collect(&events))
	if err != nil {
		t.Fatal(err)
	}

	in := f.client.invokes[0]
	if in.Name != actypes.ToolNameExecuteCode || aws.ToString(in.SessionId) != s.Record.Downstream[KeySessionID] ||
		aws.ToString(in.Arguments.Code) != "console.log(1+1)" ||
		in.Arguments.Language != actypes.ProgrammingLanguageTypescript || !aws.ToBool(in.Arguments.ClearContext) {
		t.Fatalf("request = %+v / %+v", in, in.Arguments)
	}

	if len(events) != 2 || events[0].Stdout != "2\n" || events[1].Exit == nil || events[1].Exit.Code != 0 ||
		events[1].Exit.Duration != 250*time.Millisecond || events[1].Exit.Error != "" {
		t.Fatalf("events = %+v", events)
	}

	if trace.LastAWSRequestID() != "req-invoke" {
		t.Fatalf("request id = %q", trace.LastAWSRequestID())
	}

	// A raised exception: reported once, and marked as an error.
	f.client.results = []actypes.CodeInterpreterResult{{
		IsError: aws.Bool(true),
		StructuredContent: &actypes.ToolResultStructuredContent{
			Stdout: aws.String("Traceback\r\nZeroDivisionError\r\n"), Stderr: aws.String("Traceback\r\nZeroDivisionError\r\n"),
		},
	}}
	events = nil

	err = f.be.ExecuteCode(ctx, s, box.CodeRequest{Language: box.LangPython, Code: "1/0"}, collect(&events))
	if err != nil || len(events) != 2 || events[0].Stdout != "Traceback\nZeroDivisionError\n" || events[1].Exit.Error == "" {
		t.Fatalf("events = %+v, %v", events, err)
	}

	err = f.be.ExecuteCode(ctx, s, box.CodeRequest{Language: "ruby", Code: "1"}, collect(&events))
	wantCode(t, err, core.CodeInvalid)
}

func TestExecuteCommand(t *testing.T) {
	t.Parallel()

	f := newFixture()
	s := f.started(t)
	f.client.results = []actypes.CodeInterpreterResult{{
		StructuredContent: &actypes.ToolResultStructuredContent{
			Stdout: aws.String("out\n"), Stderr: aws.String("err\n"), ExitCode: aws.Int32(2),
		},
	}}

	var events []box.Event

	err := f.be.ExecuteCommand(context.Background(), s, box.CommandRequest{Command: "make"}, collect(&events))
	if err != nil {
		t.Fatal(err)
	}

	in := f.client.invokes[0]
	if in.Name != actypes.ToolNameExecuteCommand || aws.ToString(in.Arguments.Command) != "make" {
		t.Fatalf("request = %+v", in.Arguments)
	}

	if len(events) != 3 || events[0].Stdout != "out\n" || events[1].Stderr != "err\n" || events[2].Exit.Code != 2 {
		t.Fatalf("events = %+v", events)
	}

	// A requested timeout bounds the wait and is reported as the exit.
	f.client.block = make(chan struct{})
	events = nil

	err = f.be.ExecuteCommand(context.Background(), s,
		box.CommandRequest{Command: "sleep 100", Timeout: 20 * time.Millisecond}, collect(&events))
	if err != nil || len(events) != 1 || events[0].Exit == nil || !strings.Contains(events[0].Exit.Error, "timed out") {
		t.Fatalf("events = %+v, %v", events, err)
	}
}

func TestInvokeErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		err  error
		gone bool
		code core.Code
	}{
		{name: "not found", err: apiError("ResourceNotFoundException", "no session"), gone: true},
		{name: "terminated", err: apiError("ValidationException", "Session has been terminated"), gone: true},
		{name: "expired", err: apiError("ConflictException", "session expired"), gone: true},
		{name: "validation", err: apiError("ValidationException", "code too large"), code: core.CodeInvalid},
		{name: "denied", err: apiError("AccessDeniedException", "no"), code: core.CodeForbidden},
		{name: "throttled", err: apiError("ThrottlingException", "slow"), code: core.CodeQuota},
		{name: "server", err: apiError("InternalServerException", "oops"), code: core.CodeUnavailable},
		{name: "stream broke", err: errors.New("unexpected EOF"), code: core.CodeUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newFixture()
			s := f.started(t)
			f.client.invokeErr = tc.err

			err := f.be.ExecuteCommand(context.Background(), s, box.CommandRequest{Command: "ls"}, func(box.Event) {
				t.Error("an event was emitted for a failed call")
			})

			if tc.gone != errors.Is(err, box.ErrSessionGone) {
				t.Fatalf("error = %v, session gone = %v", err, tc.gone)
			}

			if !tc.gone {
				wantCode(t, err, tc.code)
			}

			// One request, whatever the error: an execution is never replayed.
			if len(f.client.invokes) != 1 {
				t.Fatalf("requests = %d", len(f.client.invokes))
			}
		})
	}

	// A record without a session id cannot be addressed at all.
	f := newFixture()

	err := f.be.RemoveFiles(context.Background(), f.session(), []string{"a"})
	if !errors.Is(err, box.ErrSessionGone) || len(f.client.invokes) != 0 {
		t.Fatalf("error = %v, requests = %d", err, len(f.client.invokes))
	}
}

func TestFiles(t *testing.T) {
	t.Parallel()

	f := newFixture()
	s := f.started(t)
	ctx := context.Background()

	// Write: text only.
	err := f.be.WriteFiles(ctx, s, []box.File{{Path: "a.txt", Text: "hi"}, {Path: "d/b.txt", Text: ""}})
	if err != nil {
		t.Fatal(err)
	}

	in := f.client.invokes[0]
	if in.Name != actypes.ToolNameWriteFiles || len(in.Arguments.Content) != 2 ||
		aws.ToString(in.Arguments.Content[0].Path) != "a.txt" || aws.ToString(in.Arguments.Content[0].Text) != "hi" ||
		in.Arguments.Content[1].Text == nil {
		t.Fatalf("writeFiles request = %+v", in.Arguments)
	}

	err = f.be.WriteFiles(ctx, s, []box.File{{Path: "a.bin", Data: []byte{0}, Binary: true}})
	wantCode(t, err, core.CodeUnsupported)

	// Read: embedded resources.
	f.client.results = []actypes.CodeInterpreterResult{{Content: []actypes.ContentBlock{
		{Type: actypes.ContentBlockTypeEmbeddedResource, Resource: &actypes.ResourceContent{
			Uri: aws.String("file:///d/a.txt"), Text: aws.String("hi"),
		}},
		{Type: actypes.ContentBlockTypeEmbeddedResource, Resource: &actypes.ResourceContent{
			Uri: aws.String("file:///img.png"), Blob: []byte{1, 2, 3},
		}},
	}}}

	files, err := f.be.ReadFiles(ctx, s, []string{"a.txt", "img.png"})
	if err != nil || len(files) != 2 || files[0].Path != "d/a.txt" || files[0].Text != "hi" || files[0].Binary ||
		!files[1].Binary || len(files[1].Data) != 3 {
		t.Fatalf("ReadFiles = %+v, %v", files, err)
	}

	in = f.client.invokes[len(f.client.invokes)-1]
	if in.Name != actypes.ToolNameReadFiles || len(in.Arguments.Paths) != 2 {
		t.Fatalf("readFiles request = %+v", in.Arguments)
	}

	// List: resource links; the default path is the working directory.
	f.client.results = []actypes.CodeInterpreterResult{{Content: []actypes.ContentBlock{
		{Type: actypes.ContentBlockTypeResourceLink, Uri: aws.String("file:///./d/src"), Name: aws.String("src"),
			Description: aws.String("Directory")},
		{Type: actypes.ContentBlockTypeResourceLink, Uri: aws.String("file:///d/a.txt"), Name: aws.String("a.txt"),
			Description: aws.String("File"), MimeType: aws.String("text/plain")},
	}}}

	infos, err := f.be.ListFiles(ctx, s, "./d/")
	if err != nil || len(infos) != 2 || infos[0].Path != "d/src" || !infos[0].Directory ||
		infos[1].Path != "d/a.txt" || infos[1].Directory {
		t.Fatalf("ListFiles = %+v, %v", infos, err)
	}

	in = f.client.invokes[len(f.client.invokes)-1]
	if in.Name != actypes.ToolNameListFiles || aws.ToString(in.Arguments.DirectoryPath) != "d" || in.Arguments.Path != nil {
		t.Fatalf("listFiles request = %+v", in.Arguments)
	}

	// Without a path the working directory is listed: no argument at all.
	for _, dir := range []string{"", ".", " ./ "} {
		_, err = f.be.ListFiles(ctx, s, dir)
		if in = f.client.invokes[len(f.client.invokes)-1]; err != nil || in.Arguments.DirectoryPath != nil {
			t.Fatalf("ListFiles(%q): %v, request = %+v", dir, err, in.Arguments)
		}
	}

	// Remove, and a failure the interpreter reports.
	f.client.results = []actypes.CodeInterpreterResult{{
		IsError: aws.Bool(true), Content: []actypes.ContentBlock{text("No such file: nope.txt")},
	}}

	err = f.be.RemoveFiles(ctx, s, []string{"nope.txt"})
	wantCode(t, err, core.CodeInvalid)

	if !strings.Contains(core.AsError(err).Message, "No such file: nope.txt") {
		t.Fatalf("message = %q", core.AsError(err).Message)
	}

	in = f.client.invokes[len(f.client.invokes)-1]
	if in.Name != actypes.ToolNameRemoveFiles || in.Arguments.Paths[0] != "nope.txt" {
		t.Fatalf("removeFiles request = %+v", in.Arguments)
	}
}

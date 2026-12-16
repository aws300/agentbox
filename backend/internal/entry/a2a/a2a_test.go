package a2a_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
	"github.com/aws300/agentbox/backend/internal/coretest"
	"github.com/aws300/agentbox/backend/internal/entry/a2a"
	"github.com/aws300/agentbox/backend/internal/tools/agent"
)

const harnessARN = "arn:aws:bedrock-agentcore:us-west-2:111122223333:harness/Helper-abcdefghij"

// fakeHarness answers "Hel", then waits for release (when set), then "lo".
type fakeHarness struct {
	mu       sync.Mutex
	requests []agent.HarnessRequest
	release  chan struct{}
	err      error
}

func (*fakeHarness) Stop(context.Context, agent.HarnessRequest) (string, error) { return "", nil }

func (f *fakeHarness) Invoke(ctx context.Context, req agent.HarnessRequest, emit func(agent.HarnessEvent)) (string, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	release, err := f.release, f.err
	f.mu.Unlock()

	emit(agent.HarnessEvent{Text: "Hel"})

	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	if err != nil {
		return "", err
	}

	emit(agent.HarnessEvent{Text: "lo"})
	emit(agent.HarnessEvent{StopReason: "end_turn"})

	return "", nil
}

func (f *fakeHarness) calls() []agent.HarnessRequest {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]agent.HarnessRequest(nil), f.requests...)
}

type fixture struct {
	harness *fakeHarness
	authz   *coretest.Authorizer
	store   *coretest.Store
	handler *a2a.Handler
	// replica is a second handler on the same store and agent service, as
	// another replica of agentbox would be.
	replica func(opts ...a2a.Option) *a2a.Handler
}

func newFixture(t *testing.T, opts ...a2a.Option) *fixture {
	t.Helper()

	f := &fixture{harness: &fakeHarness{}, authz: &coretest.Authorizer{}, store: coretest.NewStore()}

	cfg := &config.Config{
		Server: config.Server{PublicURL: "https://agentbox.example.com"},
		Issuers: []config.Issuer{
			{Name: "corp", Issuer: "https://idp.example.com", Discovery: "https://idp.example.com/.well-known/openid-configuration"},
			{Name: "keys", Issuer: "https://keys.example.com", JWKS: "https://keys.example.com/jwks.json"},
		},
		Agents: []config.Agent{{
			Name: "helper", Description: "Helps.", HarnessARN: harnessARN, Audience: "harness-helper",
			Skills: []config.AgentSkill{{ID: "triage", Name: "Triage", Description: "Sorts tickets."}},
		}, {
			Name: "ops", HarnessARN: harnessARN + "2", Audience: "harness-ops",
		}},
	}

	svc := agent.NewService(cfg, f.authz, &coretest.AWS{}, &coretest.Relay{}, f.store, &coretest.Auditor{},
		agent.WithHarness(f.harness))

	f.handler = a2a.NewHandler(svc, cfg, f.store, opts...)
	t.Cleanup(f.handler.Close)

	f.replica = func(opts ...a2a.Option) *a2a.Handler {
		h := a2a.NewHandler(svc, cfg, f.store, opts...)
		t.Cleanup(h.Close)

		return h
	}

	return f
}

type rpcResponse struct {
	ID     json.RawMessage `json:"id"`
	Result map[string]any  `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (f *fixture) rpc(t *testing.T, p *core.Principal, agentName, method string, params any) (*httptest.ResponseRecorder, rpcResponse) {
	t.Helper()

	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "r1", "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if p != nil {
		ctx = coretest.Ctx(p)
	}

	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/a2a/agents/"+agentName, strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)

	var out rpcResponse

	err = json.Unmarshal(rec.Body.Bytes(), &out)
	if err != nil {
		t.Fatalf("response is not JSON-RPC: %s", rec.Body)
	}

	return rec, out
}

func message(text string, extra map[string]any) map[string]any {
	msg := map[string]any{
		"role":      "user",
		"messageId": "m1",
		"parts":     []any{map[string]any{"kind": "text", "text": text}},
	}
	for k, v := range extra {
		msg[k] = v
	}

	return map[string]any{"message": msg}
}

func state(result map[string]any) string {
	st, _ := result["status"].(map[string]any)
	s, _ := st["state"].(string)

	return s
}

func answer(result map[string]any) string {
	arts, _ := result["artifacts"].([]any)
	if len(arts) == 0 {
		return ""
	}

	parts, _ := arts[0].(map[string]any)["parts"].([]any)
	text, _ := parts[0].(map[string]any)["text"].(string)

	return text
}

func TestAgentCardIsPublicMetadataOnly(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	// Even a caller the policy denies sees the same card.
	f.authz.Deny = map[core.Action]bool{core.ActionAgentInvoke: true}

	for _, path := range []string{"/a2a/agents/helper", "/a2a/agents/helper/.well-known/agent-card.json"} {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
		if !a2a.IsCard(req) {
			t.Fatalf("IsCard(%s) = false", path)
		}

		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d", path, rec.Code)
		}

		var card map[string]any

		err := json.Unmarshal(rec.Body.Bytes(), &card)
		if err != nil {
			t.Fatal(err)
		}

		if card["name"] != "helper" || card["description"] != "Helps." || card["protocolVersion"] != "0.3.0" ||
			card["preferredTransport"] != "JSONRPC" || card["url"] != "https://agentbox.example.com/a2a/agents/helper" {
			t.Fatalf("card = %v", card)
		}

		skills, _ := card["skills"].([]any)
		if len(skills) != 1 || skills[0].(map[string]any)["id"] != "triage" {
			t.Fatalf("skills = %v", card["skills"])
		}

		schemes, _ := card["securitySchemes"].(map[string]any)
		corp, _ := schemes["corp"].(map[string]any)

		if corp["openIdConnectUrl"] != "https://idp.example.com/.well-known/openid-configuration" || schemes["keys"] == nil {
			t.Fatalf("securitySchemes = %v", schemes)
		}

		// Nothing of the harness or of the relay hop is on the card.
		raw := rec.Body.String()
		for _, secret := range []string{"arn:", "111122223333", "harness-helper"} {
			if strings.Contains(raw, secret) {
				t.Fatalf("the card reveals %q", secret)
			}
		}
	}

	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/a2a/agents/nope", nil))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown agent card: status = %d", rec.Code)
	}

	post := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/a2a/agents/helper", nil)
	if a2a.IsCard(post) {
		t.Fatal("a POST is not a card request")
	}
}

func TestMessageSendReturnsTheCompletedTask(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	alice := coretest.Principal("alice")

	rec, out := f.rpc(t, alice, "helper", "message/send", message("hi", nil))
	if rec.Code != http.StatusOK || out.Error != nil {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}

	if string(out.ID) != `"r1"` || out.Result["kind"] != "task" || state(out.Result) != "completed" || answer(out.Result) != "Hello" {
		t.Fatalf("result = %v", out.Result)
	}

	taskID, _ := out.Result["id"].(string)
	contextID, _ := out.Result["contextId"].(string)

	// The same context continues the same harness session.
	_, out = f.rpc(t, alice, "helper", "message/send", message("again", map[string]any{"contextId": contextID}))
	if out.Error != nil || out.Result["contextId"] != contextID || out.Result["id"] == taskID {
		t.Fatalf("follow-up = %+v", out)
	}

	// So does a follow-up that names only the task.
	_, out = f.rpc(t, alice, "helper", "message/send", message("more", map[string]any{"taskId": taskID}))
	if out.Error != nil || out.Result["contextId"] != contextID {
		t.Fatalf("follow-up by task = %+v", out)
	}

	calls := f.harness.calls()
	if len(calls) != 3 || calls[1].SessionID != calls[0].SessionID || calls[2].SessionID != calls[0].SessionID {
		t.Fatalf("the conversation did not continue: %+v", calls)
	}

	if strings.Contains(calls[0].SessionID, contextID) {
		t.Fatal("the harness session id is derived from the public context id")
	}

	// The finished task is read back from the store.
	_, out = f.rpc(t, alice, "helper", "tasks/get", map[string]any{"id": taskID})
	if out.Error != nil || state(out.Result) != "completed" || answer(out.Result) != "Hello" {
		t.Fatalf("tasks/get = %+v", out)
	}
}

func TestTasksAndContextsAreIsolatedByOwner(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	alice, bob := coretest.Principal("alice"), coretest.Principal("bob")

	_, out := f.rpc(t, alice, "helper", "message/send", message("hi", nil))
	taskID, _ := out.Result["id"].(string)
	contextID, _ := out.Result["contextId"].(string)
	before := len(f.harness.calls())

	// Another principal, and the same principal on another agent.
	for _, tc := range []struct {
		p     *core.Principal
		agent string
	}{{bob, "helper"}, {alice, "ops"}} {
		rec, got := f.rpc(t, tc.p, tc.agent, "tasks/get", map[string]any{"id": taskID})
		if got.Error == nil || got.Error.Code != -32001 {
			t.Fatalf("tasks/get of a foreign task: status %d, %+v", rec.Code, got)
		}

		rec, got = f.rpc(t, tc.p, tc.agent, "message/send", message("hi", map[string]any{"contextId": contextID}))
		if rec.Code != http.StatusNotFound || got.Error == nil {
			t.Fatalf("foreign contextId: status %d, %+v", rec.Code, got)
		}

		_, got = f.rpc(t, tc.p, tc.agent, "message/send", message("hi", map[string]any{"taskId": taskID}))
		if got.Error == nil || got.Error.Code != -32001 {
			t.Fatalf("foreign taskId: %+v", got)
		}
	}

	_, got := f.rpc(t, alice, "helper", "tasks/get", map[string]any{"id": "../../etc"})
	if got.Error == nil || got.Error.Code != -32001 {
		t.Fatalf("malformed task id: %+v", got)
	}

	if len(f.harness.calls()) != before {
		t.Fatal("a foreign task or context reached the harness")
	}
}

func TestDenyAndMissingPrincipal(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	rec, out := f.rpc(t, nil, "helper", "message/send", message("hi", nil))
	if rec.Code != http.StatusUnauthorized || out.Error == nil {
		t.Fatalf("no principal: status = %d", rec.Code)
	}

	f.authz.Deny = map[core.Action]bool{core.ActionAgentInvoke: true}
	alice := coretest.Principal("alice")

	for _, method := range []string{"message/send", "message/stream"} {
		rec, out = f.rpc(t, alice, "helper", method, message("hi", nil))
		if rec.Code != http.StatusForbidden || out.Error == nil {
			t.Fatalf("%s under deny: status = %d, %+v", method, rec.Code, out)
		}
	}

	rec, _ = f.rpc(t, alice, "helper", "tasks/get", map[string]any{"id": strings.Repeat("0", 32)})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("tasks/get under deny: status = %d", rec.Code)
	}

	if len(f.harness.calls()) != 0 {
		t.Fatal("a denied call reached the harness")
	}

	f.authz.Deny = nil

	rec, _ = f.rpc(t, alice, "nope", "message/send", message("hi", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown agent: status = %d", rec.Code)
	}
}

func TestProtocolErrors(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	alice := coretest.Principal("alice")

	_, out := f.rpc(t, alice, "helper", "tasks/resubscribe", map[string]any{"id": "x"})
	if out.Error == nil || out.Error.Code != -32601 {
		t.Fatalf("unknown method: %+v", out)
	}

	_, out = f.rpc(t, alice, "helper", "message/send", map[string]any{"message": map[string]any{
		"role": "user", "parts": []any{map[string]any{"kind": "file", "file": map[string]any{"uri": "https://x"}}},
	}})
	if out.Error == nil || out.Error.Code != -32602 {
		t.Fatalf("file part: %+v", out)
	}

	_, out = f.rpc(t, alice, "helper", "message/send", message("", nil))
	if out.Error == nil || out.Error.Code != -32602 {
		t.Fatalf("empty message: %+v", out)
	}

	req := httptest.NewRequestWithContext(coretest.Ctx(alice), http.MethodPost, "/a2a/agents/helper", strings.NewReader("{"))
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)

	if !strings.Contains(rec.Body.String(), "-32700") {
		t.Fatalf("parse error: %s", rec.Body)
	}

	if len(f.harness.calls()) != 0 {
		t.Fatal("a malformed request reached the harness")
	}
}

// A run that outlasts the wait of message/send comes back as a working task
// and is finished later, read with tasks/get.
func TestLongRunIsPolledWithTasksGet(t *testing.T) {
	t.Parallel()

	f := newFixture(t, a2a.WithTimeouts(50*time.Millisecond, time.Minute))
	f.harness.release = make(chan struct{})
	alice := coretest.Principal("alice")

	_, out := f.rpc(t, alice, "helper", "message/send", message("hi", nil))
	if out.Error != nil || state(out.Result) != "working" {
		t.Fatalf("message/send = %+v", out)
	}

	taskID, _ := out.Result["id"].(string)

	_, out = f.rpc(t, alice, "helper", "tasks/get", map[string]any{"id": taskID})
	if state(out.Result) != "working" || answer(out.Result) != "Hel" {
		t.Fatalf("tasks/get while working = %+v", out.Result)
	}

	close(f.harness.release)

	deadline := time.Now().Add(5 * time.Second)

	for {
		_, out = f.rpc(t, alice, "helper", "tasks/get", map[string]any{"id": taskID})
		if state(out.Result) == "completed" {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the task did not complete: %+v", out.Result)
		}

		time.Sleep(5 * time.Millisecond)
	}

	if answer(out.Result) != "Hello" {
		t.Fatalf("answer = %q", answer(out.Result))
	}
}

func TestNonBlockingSendAndFailure(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.harness.release = make(chan struct{})
	f.harness.err = context.DeadlineExceeded
	alice := coretest.Principal("alice")

	params := message("hi", nil)
	params["configuration"] = map[string]any{"blocking": false}

	_, out := f.rpc(t, alice, "helper", "message/send", params)
	if out.Error != nil || state(out.Result) != "working" {
		t.Fatalf("non-blocking send = %+v", out)
	}

	taskID, _ := out.Result["id"].(string)

	close(f.harness.release)

	deadline := time.Now().Add(5 * time.Second)

	for state(out.Result) != "failed" {
		if time.Now().After(deadline) {
			t.Fatalf("the task did not fail: %+v", out.Result)
		}

		time.Sleep(5 * time.Millisecond)

		_, out = f.rpc(t, alice, "helper", "tasks/get", map[string]any{"id": taskID})
	}

	raw, _ := json.Marshal(out.Result)
	if strings.Contains(string(raw), "arn:") || !strings.Contains(string(raw), "did not finish in time") {
		t.Fatalf("failed task = %s", raw)
	}
}

func TestMessageStreamSendsEventsAsTheyArrive(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.harness.release = make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(coretest.Ctx(coretest.Principal("alice"))))
	}))
	defer srv.Close()

	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "message/stream", "params": message("hi", nil)})

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/a2a/agents/helper",
		strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q", ct)
	}

	frames := make(chan map[string]any, 16)

	go func() {
		defer close(frames)

		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			data, ok := strings.CutPrefix(sc.Text(), "data: ")
			if !ok {
				continue
			}

			var fr struct {
				ID     json.RawMessage `json:"id"`
				Result map[string]any  `json:"result"`
			}

			if json.Unmarshal([]byte(data), &fr) != nil || string(fr.ID) != "7" {
				t.Errorf("bad frame: %s", data)

				return
			}

			frames <- fr.Result
		}
	}()

	next := func() map[string]any {
		select {
		case fr, ok := <-frames:
			if !ok {
				t.Fatal("the stream ended early")
			}

			return fr
		case <-time.After(5 * time.Second):
			t.Fatal("no frame arrived: the stream is buffered")
		}

		return nil
	}

	task := next()
	if task["kind"] != "task" || state(task) != "working" {
		t.Fatalf("first frame = %v", task)
	}

	// The first piece of text arrives while the harness is still running.
	first := next()
	if first["kind"] != "artifact-update" || first["append"] != false || first["taskId"] != task["id"] {
		t.Fatalf("second frame = %v", first)
	}

	close(f.harness.release)

	var text strings.Builder

	text.WriteString(first["artifact"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string))

	for {
		fr := next()
		if fr["kind"] == "status-update" {
			if fr["final"] != true || state(fr) != "completed" {
				t.Fatalf("final frame = %v", fr)
			}

			break
		}

		if fr["append"] != true {
			t.Fatalf("a later chunk does not append: %v", fr)
		}

		text.WriteString(fr["artifact"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string))
	}

	if text.String() != "Hello" {
		t.Fatalf("streamed text = %q", text.String())
	}

	if _, more := <-frames; more {
		t.Fatal("a frame followed the final status-update")
	}
}

// working starts a task that stays in progress until the harness is released
// and returns its id.
func working(t *testing.T, f *fixture, p *core.Principal) string {
	t.Helper()

	params := message("hi", nil)
	params["configuration"] = map[string]any{"blocking": false}

	_, out := f.rpc(t, p, "helper", "message/send", params)
	if out.Error != nil || state(out.Result) != "working" {
		t.Fatalf("message/send = %+v", out)
	}

	id, _ := out.Result["id"].(string)

	return id
}

func TestTasksCancelEndsARunningTask(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.harness.release = make(chan struct{})
	alice, bob := coretest.Principal("alice"), coretest.Principal("bob")

	taskID := working(t, f, alice)

	// Another principal's task is not found, exactly like one that does not
	// exist, and stays untouched.
	_, other := f.rpc(t, bob, "helper", "tasks/cancel", map[string]any{"id": taskID})
	_, missing := f.rpc(t, alice, "helper", "tasks/cancel", map[string]any{"id": strings.Repeat("0", 32)})

	if other.Error == nil || other.Error.Code != -32001 || missing.Error == nil ||
		*other.Error != *missing.Error {
		t.Fatalf("another principal's task: %+v, a missing task: %+v", other.Error, missing.Error)
	}

	// Nor is it reachable through another agent.
	_, out := f.rpc(t, alice, "ops", "tasks/cancel", map[string]any{"id": taskID})
	if out.Error == nil || out.Error.Code != -32001 {
		t.Fatalf("the task through another agent: %+v", out)
	}

	_, out = f.rpc(t, alice, "helper", "tasks/get", map[string]any{"id": taskID})
	if state(out.Result) != "working" {
		t.Fatalf("after refused cancels the task is %q", state(out.Result))
	}

	// The owner cancels it: the harness call is ended (it was never
	// released) and the task is canceled, with what it had produced.
	_, out = f.rpc(t, alice, "helper", "tasks/cancel", map[string]any{"id": taskID})
	if out.Error != nil || state(out.Result) != "canceled" || out.Result["id"] != taskID {
		t.Fatalf("tasks/cancel = %+v", out)
	}

	raw, _ := json.Marshal(out.Result)
	if strings.Contains(string(raw), "cancelled") || answer(out.Result) != "Hel" {
		t.Fatalf("canceled task = %s", raw)
	}

	// The final state is the stored one, on any replica.
	_, out = f.rpc(t, alice, "helper", "tasks/get", map[string]any{"id": taskID})
	if state(out.Result) != "canceled" {
		t.Fatalf("tasks/get after the cancel = %+v", out.Result)
	}

	// A task in a final state is not cancelable: canceled, and completed.
	_, out = f.rpc(t, alice, "helper", "tasks/cancel", map[string]any{"id": taskID})
	if out.Error == nil || out.Error.Code != -32002 {
		t.Fatalf("a second cancel: %+v", out)
	}

	close(f.harness.release)

	_, out = f.rpc(t, alice, "helper", "message/send", message("again", nil))
	if state(out.Result) != "completed" {
		t.Fatalf("message/send = %+v", out)
	}

	doneID, _ := out.Result["id"].(string)

	_, out = f.rpc(t, alice, "helper", "tasks/cancel", map[string]any{"id": doneID})
	if out.Error == nil || out.Error.Code != -32002 {
		t.Fatalf("cancel of a completed task: %+v", out)
	}

	_, out = f.rpc(t, alice, "helper", "tasks/get", map[string]any{"id": doneID})
	if state(out.Result) != "completed" {
		t.Fatalf("a refused cancel changed the task: %+v", out.Result)
	}
}

func TestTasksCancelNeedsPermissionAndAnID(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.harness.release = make(chan struct{})
	alice := coretest.Principal("alice")
	taskID := working(t, f, alice)

	_, out := f.rpc(t, alice, "helper", "tasks/cancel", map[string]any{})
	if out.Error == nil || out.Error.Code != -32602 {
		t.Fatalf("no id: %+v", out)
	}

	f.authz.Deny = map[core.Action]bool{core.ActionAgentInvoke: true}

	rec, _ := f.rpc(t, alice, "helper", "tasks/cancel", map[string]any{"id": taskID})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("denied cancel: status = %d", rec.Code)
	}

	f.authz.Deny = nil

	_, out = f.rpc(t, alice, "helper", "tasks/get", map[string]any{"id": taskID})
	if state(out.Result) != "working" {
		t.Fatalf("a denied cancel changed the task: %+v", out.Result)
	}
}

func TestTasksCancelEndsAnOpenStream(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.harness.release = make(chan struct{})
	alice := coretest.Principal("alice")

	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "message/stream", "params": message("hi", nil),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(coretest.Ctx(alice)))
	}))
	t.Cleanup(srv.Close)

	resp, err := http.Post(srv.URL+"/a2a/agents/helper", "application/json", strings.NewReader(string(body))) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var (
		taskID string
		last   map[string]any
	)

	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}

		var frame rpcResponse

		err = json.Unmarshal([]byte(line), &frame)
		if err != nil {
			t.Fatal(err)
		}

		last = frame.Result

		if taskID == "" {
			taskID, _ = frame.Result["id"].(string)

			_, out := f.rpc(t, alice, "helper", "tasks/cancel", map[string]any{"id": taskID})
			if out.Error != nil || state(out.Result) != "canceled" {
				t.Fatalf("tasks/cancel = %+v", out)
			}
		}
	}

	if last["kind"] != "status-update" || last["final"] != true || state(last) != "canceled" {
		t.Fatalf("the last frame = %+v", last)
	}
}

// A cancel that arrives at a replica other than the one running the task
// still ends it: through the store.
func TestTasksCancelReachesARunInAnotherReplica(t *testing.T) {
	t.Parallel()

	f := newFixture(t, a2a.WithCancel(10*time.Millisecond, 0))
	f.harness.release = make(chan struct{})
	alice, bob := coretest.Principal("alice"), coretest.Principal("bob")
	other := f.replica(a2a.WithCancel(10*time.Millisecond, 5*time.Second))

	taskID := working(t, f, alice)

	viaOther := func(p *core.Principal, method string) rpcResponse {
		t.Helper()

		main := f.handler
		f.handler = other

		defer func() { f.handler = main }()

		_, out := f.rpc(t, p, "helper", method, map[string]any{"id": taskID})

		return out
	}

	if out := viaOther(bob, "tasks/cancel"); out.Error == nil || out.Error.Code != -32001 {
		t.Fatalf("another principal through the other replica: %+v", out)
	}

	out := viaOther(alice, "tasks/cancel")
	if out.Error != nil || state(out.Result) != "canceled" {
		t.Fatalf("tasks/cancel through the other replica = %+v", out)
	}

	_, out = f.rpc(t, alice, "helper", "tasks/get", map[string]any{"id": taskID})
	if state(out.Result) != "canceled" {
		t.Fatalf("the task in the replica that ran it = %+v", out.Result)
	}

	if out := viaOther(alice, "tasks/cancel"); out.Error == nil || out.Error.Code != -32002 {
		t.Fatalf("a second cancel through the other replica: %+v", out)
	}
}

// When the replica that ran the task is gone, the cancel cannot take effect:
// the answer is the task as it is, not a made-up "canceled".
func TestTasksCancelOfAnUnreachableRunIsHonest(t *testing.T) {
	t.Parallel()

	// The first replica never looks for cancel requests, as a dead one.
	f := newFixture(t, a2a.WithCancel(time.Hour, 0))
	f.harness.release = make(chan struct{})
	alice := coretest.Principal("alice")
	taskID := working(t, f, alice)

	f.handler = f.replica(a2a.WithCancel(5*time.Millisecond, 50*time.Millisecond))

	_, out := f.rpc(t, alice, "helper", "tasks/cancel", map[string]any{"id": taskID})
	if out.Error != nil || state(out.Result) != "working" {
		t.Fatalf("tasks/cancel = %+v", out)
	}
}
